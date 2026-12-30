// Package bindings turns collie's bindings into the ones this machine actually serves. The machine has the last word:
// pinned bindings in the local config override collie's, and a folder outside the allowed folders (inside a root folder,
// or exactly a discovered repo) is always refused.
package bindings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// Binding is a binding as this machine serves it. Refused is non-empty when the machine will not serve it.
type Binding struct {
	machine.Binding
	// Pinned says the local config changed this binding.
	Pinned bool
	// AgentPins are the agents the local config allows for each purpose it pins (config.PinnedBinding.Agents), the
	// preferred one first; that one is also in Agents. A purpose with no pin allows any agent collie names.
	AgentPins map[string][]string
	// collieAgents is Agents as collie sent it, before pins.
	collieAgents map[string]string
	// PermissionFrom says where PermissionMode comes from: FromCollie, FromMachine (the config's permission_mode, which
	// overrides collie) or FromPin (the binding's pin, which overrides both).
	PermissionFrom string
	// FullLowered says collie asked for full and nothing in the local config sets the mode, so it runs in auto.
	FullLowered bool
	// Managed says it works in poimo-agent's own clone: collie left it the folder and no pin sets one.
	Managed bool
	// Refused is why the machine refuses it (folder outside the root folders, missing, disabled locally...).
	Refused string
}

// Where a binding's permission mode comes from (PermissionFrom, also in the heartbeat's permission_modes).
const (
	FromCollie  = "collie"
	FromMachine = "machine"
	FromPin     = "pin"
)

// The permission modes (config.PermissionModes).
const (
	modeAuto = "auto"
	modeFull = "full"
	modePlan = "plan"
)

// collieMode is the mode a value sent by collie gives: plan, or auto for anything else. collie may ask for work but
// never lift the machine's permission checks: only config.json turns full on.
func collieMode(sent string) string {
	if sent == modePlan {
		return modePlan
	}
	return modeAuto
}

// SavedMode is the mode a session resumes in, from the mode and origin in its record: full only when this machine's
// config set it. A record with no origin (an older poimo-agent's) counts as collie's.
func SavedMode(mode, from string) string {
	if mode == modeFull && (from == FromMachine || from == FromPin) {
		return modeFull
	}
	return collieMode(mode)
}

// Usable reports whether dispatches for this binding may be accepted.
func (b Binding) Usable() bool { return b.Refused == "" }

// Allowed is where a binding's folder may be: inside one of the Roots (the root folders), or exactly one of the Exact
// folders (repos discovered from Claude Code or Codex, never their children). Exact folders are the symlink-free paths
// discovery found: one that resolves anywhere else is ignored.
//
// Own are the folders of poimo-agent's own clones, exactly. Only a managed use may be in one, and it gets it from Managed:
// the folder, or why there is none. Store is where those clones are: a folder collie or a pin names is never in one, not
// even when a root folder contains them.
type Allowed struct {
	Roots   []string
	Exact   []string
	Own     []string
	Store   string
	Managed func(b machine.Binding) (folder, refused string)
}

func (a Allowed) empty() bool { return len(a.Roots) == 0 && len(a.Exact) == 0 }

// CoordinatorPurpose is the purpose of a binding that runs the project's coordinator (collie's goal #160): a
// project-level binding with no codebase and no folder, whose sessions plan goals over collie's MCP and touch no repo.
const CoordinatorPurpose = "coordinator"

// LoopPurpose is the purpose of a dispatch that runs one run of a collie loop (collie's goal #182), and of a binding
// that runs the project's loops targeted at this machine. Like the coordinator, its sessions only use collie's MCP:
// no codebase, no folder, no repo. A loop targeted at a codebase is dispatched to that codebase's code bindings
// instead, and still runs without a repo.
const LoopPurpose = "loop"

// QAPurpose is the purpose of a binding and a dispatch that verify a change in the running app with a browser (collie's
// goal #544): for one codebase or the whole project (no codebase), with no folder either way. Its sessions get
// collie's MCP, a browser and a tool that uploads their screenshots; no repo, no shell.
const QAPurpose = "qa-browser"

// RepolessPurpose reports whether bindings of this purpose have no folder: the coordinator and loops, which are
// project-level (collie's Runner::REPOLESS_PURPOSES), and QA with a browser. Their sessions run outside any repo. A
// loop that targets a codebase comes through that codebase's code binding instead and runs in a checkout
// (RepolessDispatch). What tools such a session gets is another question: PoimoToolsOnly.
func RepolessPurpose(purpose string) bool {
	return purpose == CoordinatorPurpose || purpose == LoopPurpose || purpose == QAPurpose
}

// CodebaseWorkspace is the loop_workspace of a loop dispatch whose loop targets a codebase: its session runs in a
// checkout of the binding's folder, like a build. Any other value, or none, is a repoless loop.
const CodebaseWorkspace = "codebase"

// RepolessDispatch reports whether a dispatch's session runs outside any repo: a coordinator, QA with a browser, or a
// loop whose loop_workspace is not "codebase" (a loop that targets a machine, or one from a collie that does not send
// it).
func RepolessDispatch(purpose, loopWorkspace string) bool {
	return purpose == QAPurpose || PoimoToolsOnly(purpose, loopWorkspace)
}

// PoimoToolsOnly reports whether a dispatch's session gets collie's MCP and nothing else: a coordinator or a repoless
// loop. QA has no repo either, but needs its browser.
func PoimoToolsOnly(purpose, loopWorkspace string) bool {
	return purpose == CoordinatorPurpose || (purpose == LoopPurpose && loopWorkspace != CodebaseWorkspace)
}

// CodebaseLoop reports whether a dispatch is a loop run in a checkout of its codebase (loop_workspace "codebase").
func CodebaseLoop(purpose, loopWorkspace string) bool {
	return purpose == LoopPurpose && loopWorkspace == CodebaseWorkspace
}

// IsRepoless reports whether the binding has no folder: a coordinator, loop or QA binding.
func IsRepoless(b machine.Binding) bool { return RepolessPurpose(b.Purpose) }

// Resolve applies the local settings to collie's bindings: collie's permission mode can only be auto or plan
// (collieMode), the machine's overrides it, pinned fields override both, and every folder is checked against the allowed folders. Pins that match no binding from
// collie are ignored: without a runner_id from collie there is nothing to dispatch.
func Resolve(server []machine.Binding, s *config.Settings, allowed Allowed) []Binding {
	if s == nil {
		s = &config.Settings{}
	}
	out := make([]Binding, 0, len(server))
	for _, sb := range server {
		b := Binding{Binding: sb, PermissionFrom: FromCollie, FullLowered: sb.PermissionMode == modeFull}
		b.PermissionMode = collieMode(sb.PermissionMode)
		b.Agents = copyMap(sb.Agents)
		b.collieAgents = copyMap(sb.Agents)
		b.AgentOrder = copyLists(sb.AgentOrder)
		if s.PermissionMode != "" {
			b.setLocalMode(s.PermissionMode, FromMachine)
		}
		b.Managed = sb.FolderSource == machine.FolderManaged
		if pin := findPin(s.Bindings, sb); pin != nil {
			b.Pinned = true
			b.Managed = b.Managed && pin.Folder == ""
			apply(&b, pin)
			if pin.Disabled {
				b.Refused = "disabled in the local config"
			}
		}
		switch {
		case b.Refused != "":
		case IsRepoless(b.Binding):
			// A coordinator, loop or QA binding has no folder. Its sessions run in a scratch dir of their own, so there is
			// no folder to check, and one that collie or a pin names is ignored.
			b.Folder = ""
			if b.Purpose == QAPurpose {
				// Its sessions always run in the one mode that refuses whatever they were not given.
				b.PermissionMode, b.PermissionFrom, b.FullLowered = "auto", FromCollie, false
			}
		case b.Managed:
			b.Folder, b.Refused = "", "this poimo-agent keeps no clones of its own"
			if allowed.Managed != nil {
				b.Folder, b.Refused = allowed.Managed(sb)
			}
		default:
			if folder, err := Within(b.Folder, allowed); err != nil {
				b.Refused = err.Error()
			} else {
				b.Folder = folder
			}
		}
		if b.MaxConcurrency <= 0 {
			b.MaxConcurrency = 1
		}
		out = append(out, b)
	}
	return out
}

// setLocalMode sets the mode the local config gives the binding, whatever collie asked for.
func (b *Binding) setLocalMode(mode, from string) {
	b.PermissionMode, b.PermissionFrom, b.FullLowered = mode, from, false
}

func findPin(pins []config.PinnedBinding, sb machine.Binding) *config.PinnedBinding {
	// A pin by runner_id wins over one by project + codebase (narrowed by purpose and environment when the pin names
	// them: a pin with an environment matches only the binding of that environment).
	for i := range pins {
		if pins[i].RunnerID != 0 && pins[i].RunnerID == sb.RunnerID {
			return &pins[i]
		}
	}
	for i := range pins {
		p := &pins[i]
		if p.RunnerID != 0 || p.Project == "" || p.Codebase == "" {
			continue
		}
		if p.Project == sb.Project && p.Codebase == sb.Codebase && (p.Purpose == "" || p.Purpose == sb.Purpose) &&
			(p.Environment == "" || p.Environment == sb.Environment) {
			return p
		}
	}
	return nil
}

func apply(b *Binding, p *config.PinnedBinding) {
	if p.Folder != "" {
		if abs, err := config.ExpandPath(p.Folder); err == nil {
			b.Folder = abs
		} else {
			b.Folder = p.Folder
		}
	}
	for purpose, pin := range p.Agents {
		if pin == nil {
			continue
		}
		// An empty pin is an explicit override: no agent for that purpose, so the dispatcher declines it (named or not).
		if b.Agents == nil {
			b.Agents = map[string]string{}
		}
		if b.AgentPins == nil {
			b.AgentPins = map[string][]string{}
		}
		b.Agents[purpose] = pin.Primary()
		b.AgentPins[purpose] = slices.Clone([]string(pin))
	}
	if p.PermissionMode != "" {
		b.setLocalMode(p.PermissionMode, FromPin)
	}
	if p.MaxConcurrency > 0 {
		b.MaxConcurrency = p.MaxConcurrency
	}
}

// ErrNoRoots means no folder can be allowed: no root folders are configured and no repo was discovered.
var ErrNoRoots = errors.New("no root folders configured (poimo-agent roots add <folder>) and no discovered repos")

// Within returns folder resolved (absolute, symlinks followed) when it is an existing directory inside one of the
// root folders or exactly one of the exact folders, and an error otherwise. Symlinks are resolved on both sides, so a
// link inside a root cannot point the agent outside it.
func Within(folder string, allowed Allowed) (string, error) {
	if allowed.empty() {
		return "", ErrNoRoots
	}
	real, err := resolveFolder(folder)
	if err != nil {
		return "", err
	}
	if !inside(real, resolveAll(allowed.Roots)) && !slices.Contains(canonical(allowed.Exact), real) {
		return "", outside(folder, len(allowed.Exact) > 0)
	}
	if inOneOf(real, append(slices.Clone(allowed.Own), allowed.Store)) {
		return "", errInClone(folder)
	}
	return real, nil
}

func errInClone(folder string) error {
	return fmt.Errorf("folder %q is in poimo-agent's own clones, which only a use that leaves it the folder works in", folder)
}

// inOneOf reports whether real is one of the folders or below one. It compares the folders themselves and not their
// names: on a disk that ignores case, one folder has many. "" is no folder.
func inOneOf(real string, folders []string) bool {
	var infos []os.FileInfo
	for _, f := range folders {
		if f == "" {
			continue
		}
		if info, err := os.Stat(f); err == nil {
			infos = append(infos, info)
		}
	}
	for dir := real; len(infos) > 0; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && slices.ContainsFunc(infos, func(f os.FileInfo) bool { return os.SameFile(f, info) }) {
			return true
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return false
}

// canonical keeps the exact folders that still resolve to themselves. Discovery hands over symlink-free paths, so one
// that now resolves elsewhere (replaced by a symlink) was never authorized where it points and does not count.
func canonical(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		if r, err := evalSymlinks(p); err == nil && r == p {
			out = append(out, p)
		}
	}
	return out
}

// outside is the refusal of a folder that is not allowed.
func outside(folder string, withExact bool) error {
	if withExact {
		return fmt.Errorf("folder %q is outside the root folders and is not a discovered repo", folder)
	}
	return fmt.Errorf("folder %q is outside the root folders", folder)
}

// resolveAll resolves the symlinks of every path, leaving out those that do not resolve.
func resolveAll(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if r, err := evalSymlinks(filepath.Clean(p)); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// evalSymlinks is filepath.EvalSymlinks; tests replace it to redirect a path between two checks.
var evalSymlinks = filepath.EvalSymlinks

// resolveFolder checks folder is an absolute path to an existing directory and returns it with symlinks resolved.
func resolveFolder(folder string) (string, error) {
	if strings.TrimSpace(folder) == "" {
		return "", errors.New("the binding has no folder")
	}
	if !filepath.IsAbs(folder) {
		return "", fmt.Errorf("folder %q is not an absolute path", folder)
	}
	real, err := evalSymlinks(filepath.Clean(folder))
	if err != nil {
		return "", fmt.Errorf("folder %q does not exist on this machine", folder)
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() {
		return "", fmt.Errorf("folder %q is not a directory", folder)
	}
	return real, nil
}

// Inside reports whether path is folder or below it, following the symlinks of both where they resolve.
func Inside(path, folder string) bool {
	real := func(p string) string {
		p = filepath.Clean(p)
		if r, err := evalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	return filepath.IsAbs(path) && inside(real(path), []string{real(folder)})
}

// inside reports whether the resolved path real is one of the resolved roots or below one. It resolves nothing.
func inside(real string, resolvedRoots []string) bool {
	for _, r := range resolvedRoots {
		rel, err := filepath.Rel(r, real)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func copyMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// AgentKey is the purpose whose agent (and agents pin) a dispatch of this purpose uses: its own, or code for research
// and loops when the binding names no agent for them (collie offers those to code bindings).
func (b Binding) AgentKey(purpose string) string {
	if purpose == "" {
		purpose = "code"
	}
	if b.Agents[purpose] != "" || (purpose != "research" && purpose != LoopPurpose) {
		return purpose
	}
	return "code"
}

// AgentFor is the binding's agent for a dispatch of this purpose ("" when it has none): the pinned one when the local
// config pins it.
func (b Binding) AgentFor(purpose string) string { return b.Agents[b.AgentKey(purpose)] }

// PinnedAgents is the agents the local pin allows for a dispatch of this purpose, the preferred one first; ok is false
// when no pin applies (any agent collie names is allowed).
func (b Binding) PinnedAgents(purpose string) (agents []string, ok bool) {
	agents, ok = b.AgentPins[b.AgentKey(purpose)]
	return agents, ok
}

// AllowedAgents is what the heartbeat tells collie about the local pins: one entry per binding × purpose whose pin
// narrows the agents collie configured (agent_order, else agents), with the agents this machine will run. On a code
// binding, research and loops that fall back to code follow the code pin. A refused binding takes no work, so it has no entry. Never nil.
func AllowedAgents(bs []Binding) []machine.AllowedAgents {
	out := []machine.AllowedAgents{}
	for _, b := range bs {
		if len(b.AgentPins) == 0 || !b.Usable() {
			continue
		}
		purposes := make([]string, 0, len(b.AgentPins)+2)
		for p := range b.AgentPins {
			purposes = append(purposes, p)
		}
		if _, ok := b.AgentPins["code"]; ok && (b.Purpose == "" || b.Purpose == "code") {
			for _, p := range []string{"research", LoopPurpose} {
				if _, own := b.AgentPins[p]; !own && b.AgentKey(p) == "code" {
					purposes = append(purposes, p)
				}
			}
		}
		slices.Sort(purposes)
		for _, p := range purposes {
			pin, _ := b.PinnedAgents(p)
			if narrows(pin, b.configured(p)) {
				out = append(out, machine.AllowedAgents{RunnerID: b.RunnerID, Purpose: p, Agents: slices.Clone(pin)})
			}
		}
	}
	return out
}

// PermissionModes is what the heartbeat tells collie about the modes: one entry per binding this machine serves, with
// the mode a new session of it runs in and where that comes from. Coordinator, loop and QA bindings have none: their
// sessions do not use the binding's mode. Never nil.
func PermissionModes(bs []Binding) []machine.PermissionMode {
	out := []machine.PermissionMode{}
	for _, b := range bs {
		if b.Usable() && !IsRepoless(b.Binding) {
			out = append(out, machine.PermissionMode{RunnerID: b.RunnerID, Mode: b.PermissionMode, From: b.PermissionFrom})
		}
	}
	return out
}

// configured is the agents collie configured for a dispatch of this purpose, before any pin: its agent_order, else its
// agents entry, following the same fallback to code as AgentKey.
func (b Binding) configured(purpose string) []string {
	key := purpose
	if b.collieAgents[purpose] == "" && len(b.AgentOrder[purpose]) == 0 && (purpose == "research" || purpose == LoopPurpose) {
		key = "code"
	}
	if order := b.AgentOrder[key]; len(order) > 0 {
		return order
	}
	if a := b.collieAgents[key]; a != "" {
		return []string{a}
	}
	return nil
}

// narrows says whether a pin leaves out an agent collie configured.
func narrows(pin, configured []string) bool {
	for _, a := range configured {
		if !slices.Contains(pin, a) {
			return true
		}
	}
	return false
}

func copyLists(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// Root is an allowed folder (a root folder or an exact one) and where it resolved (symlinks followed) when the
// bindings were synced.
type Root struct {
	Path     string
	Resolved string
}

// Pinned is Allowed resolved at sync time.
type Pinned struct {
	Roots []Root
	Exact []Root
	Own   []Root
	// Store is Allowed.Store, and denied the folders no folder may be in, whatever the others say (see For).
	Store  string
	denied []string
}

// For is the folders b may be in: a managed use only in poimo-agent's own clones, any other never in one.
func (p Pinned) For(b Binding) Pinned {
	if b.Managed {
		return Pinned{Own: p.Own}
	}
	denied := []string{p.Store}
	for _, r := range p.Own {
		denied = append(denied, r.Resolved)
	}
	return Pinned{Roots: p.Roots, Exact: p.Exact, denied: denied}
}

// PinRoots resolves the allowed folders now. Roots that do not resolve are left out, and so are exact folders that no
// longer resolve to themselves.
func PinRoots(allowed Allowed) Pinned {
	return Pinned{Roots: pin(allowed.Roots), Exact: pinExact(allowed.Exact), Own: pinExact(allowed.Own), Store: allowed.Store}
}

func pinExact(paths []string) []Root {
	out := make([]Root, 0, len(paths))
	for _, p := range canonical(paths) {
		out = append(out, Root{Path: p, Resolved: p})
	}
	return out
}

func pin(paths []string) []Root {
	out := make([]Root, 0, len(paths))
	for _, r := range paths {
		if res, err := evalSymlinks(filepath.Clean(r)); err == nil {
			out = append(out, Root{Path: r, Resolved: res})
		}
	}
	return out
}

// stillPinned returns the resolved targets of the folders that still resolve where they did when pinned; redirected
// says some no longer do.
func stillPinned(roots []Root) (still []string, redirected bool) {
	for _, r := range roots {
		res, err := evalSymlinks(filepath.Clean(r.Path))
		if err != nil || res != r.Resolved {
			redirected = true
			continue
		}
		still = append(still, r.Resolved)
	}
	return still, redirected
}

// WithinPinned is Within against folders pinned at sync time: a folder (or an ancestor of it) that now resolves
// somewhere else was redirected and no longer counts, so a swap of the folder itself cannot move the boundary.
func WithinPinned(folder string, pinned Pinned) (string, error) {
	roots, rootsMoved := stillPinned(pinned.Roots)
	exact, exactMoved := stillPinned(slices.Concat(pinned.Exact, pinned.Own))
	if len(roots) == 0 && len(exact) == 0 {
		if exactMoved {
			return "", errors.New("the root folders or the discovered repos changed since the bindings were synced")
		}
		if rootsMoved {
			return "", errors.New("the root folders changed since the bindings were synced")
		}
		return "", ErrNoRoots
	}
	real, err := resolveFolder(folder)
	if err != nil {
		return "", err
	}
	// Compare against the targets pinned at sync, never against the folders resolved again: a redirect after the
	// check above cannot move the boundary.
	if !inside(real, roots) && !slices.Contains(exact, real) {
		return "", outside(folder, len(pinned.Exact) > 0)
	}
	if inOneOf(real, pinned.denied) {
		return "", errInClone(folder)
	}
	return real, nil
}
