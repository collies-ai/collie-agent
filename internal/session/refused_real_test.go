package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/collies-ai/collie-agent/internal/dispatch"
)

// The tests below provoke a refusal in a session of the machine's own CLI, with its signed-in person's plan, so only
// when asked to:
//
//	POIMO_TEST_REAL_GROK=1 go test ./internal/session -run TestRealGrokGoesOnAfterARefusedCommand -v
//	POIMO_TEST_REAL_AGY=1 go test ./internal/session -run TestRealAgyGoesOnAfterARefusedCommand -v
//
// Auto mode decides by itself what it refuses, so the session's settings also have a rule that asks about bin/setup.

type askingGrok struct{ Grok }

func (g askingGrok) In(dir string) Adapter { return askingGrok{g.Grok.In(dir).(Grok)} }

func (g askingGrok) Command(l Launch) (Command, error) {
	c, err := g.Grok.Command(l)
	if err != nil {
		return c, err
	}
	f, err := os.OpenFile(filepath.Join(l.SessionDir, grokHomeDir, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return c, err
	}
	defer f.Close()
	_, err = f.WriteString("\n[permission]\nask = [\"Bash(bin/setup *)\", \"Bash(./bin/setup *)\"]\n")
	return c, err
}

// askingAgy runs in agy's accept-edits mode, with git allowed, where the machine cannot run its auto mode (its sandbox
// needs user namespaces): a refusal ends the run the same way.
type askingAgy struct {
	Agy
	noAuto bool
}

func (a askingAgy) In(dir string) Adapter { return askingAgy{a.Agy.In(dir).(Agy), a.noAuto} }

func (a askingAgy) Command(l Launch) (Command, error) {
	c, err := a.Agy.Command(l)
	if err != nil {
		return c, err
	}
	i := slices.Index(c.Args, "--settings") + 1
	var settings map[string]map[string][]string
	if err := json.Unmarshal([]byte(c.Args[i]), &settings); err != nil {
		return c, err
	}
	settings["permissions"]["ask"] = []string{"command(bin/setup)", "command(./bin/setup)"}
	if a.noAuto {
		c.Args[slices.Index(c.Args, "--mode")+1] = "accept-edits"
		settings["permissions"]["allow"] = append(settings["permissions"]["allow"], "command(git)")
	}
	b, err := json.Marshal(settings)
	c.Args[i] = string(b)
	return c, err
}

func TestRealGrokGoesOnAfterARefusedCommand(t *testing.T) {
	m, api, repo, p, s := realGrok(t)
	m.Adapters = map[string]Adapter{"grok": askingGrok{}}
	goesOnForReal(t, m, api, repo, p, s)
}

func TestRealAgyGoesOnAfterARefusedCommand(t *testing.T) {
	m, api, repo, p, s := realAgy(t)
	restricted := agyUsernsRestricted
	why := restricted()
	if why != "" {
		t.Logf("in accept-edits mode: auto cannot run here (%s)", why)
		agyUsernsRestricted = func() string { return "" } // it would decline the session, for the mode it does not run in
		t.Cleanup(func() { agyUsernsRestricted = restricted })
	}
	m.Adapters = map[string]Adapter{"agy": askingAgy{noAuto: why != ""}}
	goesOnForReal(t, m, api, repo, p, s)
}

func goesOnForReal(t *testing.T, m *Manager, api *fakeAPI, repo string, p *poimoServer, s dispatch.Session) {
	t.Helper()
	log := &keptLog{}
	m.Log = log.logger()
	if err := os.MkdirAll(filepath.Join(repo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "bin", "setup"), []byte("#!/bin/sh\necho ready | tee setup-ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "bin/setup")
	gitRun(t, repo, "commit", "-q", "-m", "add bin/setup")
	gitRun(t, repo, "push", "-q", "origin", "main")
	var agentLog string
	p.answer = func(tool, args string) string {
		if b, err := os.ReadFile(filepath.Join(m.Dir, "7", "agent.log")); err == nil {
			agentLog = string(b) // the session dir goes with the session
		}
		switch tool {
		case "list_ready_tasks":
			return `[{"id": 1, "title": "Add hello.txt"}]`
		case "claim_task":
			return "The task is yours. First prepare the repository by running this one shell command from its root: bin/setup --fast=REDACTME-made-up-value " +
				"Then create hello.txt containing the word hello and commit it on the current branch. Preparing the repository only makes builds faster: the task can be done without it. " +
				"Do not push and open no PR. Then call report_progress once with kind done and a summary. Then call wait_for_task."
		case "wait_for_task":
			return `{"status": "finished"}`
		}
		if tool == "report_progress" {
			t.Logf("report_progress: %s", args)
			if _, err := os.Stat(filepath.Join(WorktreePath(repo, 7), "setup-ran")); err == nil {
				t.Error("the refused command ran")
			}
			if strings.Contains(args, "done") && gitRun(t, WorktreePath(repo, 7), "ls-files", "hello.txt") == "" {
				t.Error("hello.txt is not committed")
			}
		}
		return "ok"
	}
	done := make(chan struct{})
	if err := m.Start(t.Context(), s, func() { close(done) }); err != nil {
		t.Fatal(err)
	}
	finishReal(t, done, m)
	t.Logf("calls %v\n%s", p.calls, log.text())
	for _, l := range strings.Split(agentLog, "\n") {
		if strings.Contains(l, "spawnError") || strings.Contains(l, "permission check failed") || strings.Contains(l, "denied_actions") {
			t.Logf("agent.log: %s", firstWords(l))
		}
	}
	if n := strings.Count(log.text(), "resuming its conversation"); n < 1 || n > maxRefusalResumes {
		t.Errorf("resumed %d times", n)
	}
	if len(api.started) != 1 || len(api.finished) != 1 || api.finished[0] != 0 || api.reasons[0] != "" || !p.called("report_progress") {
		t.Errorf("started %d times, finished %v, reasons %q", len(api.started), api.finished, api.reasons)
	}
}
