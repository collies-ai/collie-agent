// Package session runs accepted dispatches: one git worktree and one agent process per session, under the agent's
// own CLI, with collie's MCP scoped to the session's token. It reports the session's lifecycle to collie, renews
// its token while the agent works and removes the worktree afterwards.
package session

import (
	_ "embed"
	"strconv"
	"strings"

	"github.com/collies-ai/collie-agent/internal/bindings"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// The fixed prompts, copied word for word from collie's Runner::WORKER_PROMPT, QA_PROMPT, REVIEWER_PROMPT, OPS_PROMPT,
// COORDINATOR_PROMPT, LOOP_PROMPT_REPOLESS and LOOP_PROMPT_CODEBASE (poimo-ai/poimo, app/models/runner.rb, with
// McpTools::RunnerRules::ASK_RULE interpolated into WORKER_PROMPT). The prompt lives on the machine: collie only ever
// sends a job reference. Keep them in sync with collie when they change: collie's CI compares these files with its
// Runner constants (on push and nightly) and opens an issue in collie when they differ. collie is private and this
// repo is public, so that check lives there, not here.
var (
	//go:embed prompts/worker.txt
	workerPrompt string
	//go:embed prompts/qa.txt
	qaPrompt string
	//go:embed prompts/reviewer.txt
	reviewerPrompt string
	// opsPrompt runs an ops task (purpose ops, job reference "collie ops #N"): an action on one environment of the
	// codebase, in the binding's folder, that never commits or pushes.
	//go:embed prompts/ops.txt
	opsPrompt string
	//go:embed prompts/coordinator.txt
	coordinatorPrompt string
	//go:embed prompts/loop_repoless.txt
	loopRepolessPrompt string
	//go:embed prompts/loop_codebase.txt
	loopCodebasePrompt string
	// resumePrompt is what a session resumed after a restart is told: continue, once collie confirms the work is
	// still its own.
	// prHeadPrompt tells a reviewer its worktree is already at the PR's head (poimo-agent's own, not collie's).
	//go:embed prompts/reviewer_pr_head.txt
	prHeadPrompt string
	//go:embed prompts/resume.txt
	resumePrompt string
	// refusedPrompt is what a session is told when it goes on after a run that ended on a refused command.
	//go:embed prompts/refused.txt
	refusedPrompt string
	// reviewSchema is the shape of a review agent's final answer, for agents that take one (codex --output-schema).
	//go:embed prompts/review.schema.json
	reviewSchema []byte
)

// OpsPurpose is the purpose of a binding and a dispatch that run ops tasks: actions on one environment of a codebase
// (Dispatch.Environment), never a code change. Its sessions keep the binding's folder and a worktree, for the repo's
// ops scripts, and run only on the binding's ops agent: an ops dispatch never falls back to the code agent.
const OpsPurpose = "ops"

// reviewerPurpose is the purpose of a dispatch that reviews a pull request.
const reviewerPurpose = "reviewer"

// PromptFor returns the fixed prompt for a purpose (code and research share the worker prompt, which handles
// "work_goal" and "research"; a loop's prompt goes by its loop_workspace, as collie's Runner.loop_prompt
// does: absent or unknown is repoless), followed by the job reference in the <routine-fire-payload> block the
// prompt waits for.
func PromptFor(purpose, loopWorkspace, payload string) string {
	return promptWithNote(purpose, loopWorkspace, payload, "")
}

// prHeadNote is what a reviewer whose worktree starts at the PR's head is told: which PR, commit and branch.
func prHeadNote(pr machine.PullRequest, commit, branch string) string {
	return strings.NewReplacer("{repo}", pr.Repo, "{number}", strconv.Itoa(pr.Number), "{sha}", commit, "{branch}", branch).
		Replace(prHeadPrompt)
}

// promptWithNote is PromptFor with note, when not empty, as a paragraph between the prompt and the payload.
func promptWithNote(purpose, loopWorkspace, payload, note string) string {
	var p string
	switch purpose {
	case bindings.QAPurpose:
		p = qaPrompt
	case "reviewer":
		p = reviewerPrompt
	case OpsPurpose:
		p = opsPrompt
	case bindings.CoordinatorPurpose:
		p = coordinatorPrompt
	case bindings.LoopPurpose:
		p = loopRepolessPrompt
		if bindings.CodebaseLoop(purpose, loopWorkspace) {
			p = loopCodebasePrompt
		}
	default:
		p = workerPrompt
	}
	p = strings.TrimRight(p, "\n")
	if note = strings.TrimSpace(note); note != "" {
		p += "\n" + note
	}
	return p + "\n\n<routine-fire-payload>\n" + payload + "\n</routine-fire-payload>\n"
}
