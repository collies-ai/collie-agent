package session

import (
	"context"
	"encoding/json"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// refusedCLIs are the CLIs whose run ends on a command nobody could approve, with the flags that resume a conversation
// and set the permission mode. Their stand-ins refuse `bin/setup --api_key=REDACTME-made-up-value` (FAKE_GROK or
// FAKE_AGY, refused or refusedalways). FAKE_REFUSAL is the error Grok gives, FAKE_REFUSAL_FD where the
// refusal is written (stdout, or 2 for stderr), FAKE_AFTER what comes after it, and FAKE_HANG_RUN the run that stays there instead of ending.
var refusedCLIs = []struct{ agent, env, flag, mode string }{
	{"grok", "FAKE_GROK", "-r", "--permission-mode"},
	{"agy", "FAKE_AGY", "--conversation", "--mode"},
}

// refusedEnv is the CLI's test environment, in a repo that has the refused command's program. Its log lines are kept.
func refusedEnv(t *testing.T, agent string) (*Manager, *fakeAPI, string, string, *keptLog) {
	t.Helper()
	var (
		m         *Manager
		api       *fakeAPI
		repo, out string
	)
	if agent == "grok" {
		m, api, repo, out = grokEnv(t)
	} else {
		m, api, repo, out, _ = agyEnv(t)
	}
	if err := os.MkdirAll(filepath.Join(repo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "bin", "setup"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "bin/setup")
	gitRun(t, repo, "commit", "-q", "-m", "add bin/setup")
	gitRun(t, repo, "push", "-q", "origin", "main")
	log := &keptLog{}
	m.Log = log.logger()
	return m, api, repo, out, log
}

// keptLog is the machine's log, with a func called on each line.
type keptLog struct {
	mu    sync.Mutex
	lines []string
	on    func(line string)
}

func (l *keptLog) logger() *stdlog.Logger { return stdlog.New(l, "", 0) }

func (l *keptLog) Write(b []byte) (int, error) {
	line := string(b)
	l.mu.Lock()
	l.lines = append(l.lines, line)
	on := l.on
	l.mu.Unlock()
	if on != nil {
		on(line)
	}
	return len(b), nil
}

func (l *keptLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "")
}

func runsOf(t *testing.T, out string) []string {
	t.Helper()
	return strings.Fields(read(t, filepath.Join(out, "ids")))
}

// A refused command ends the CLI's turn: the same conversation goes on, in the same session, and can finish its work.
func TestARefusedCommandDoesNotEndTheSession(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, _ := refusedEnv(t, c.agent)
			t.Setenv(c.env, "refused")
			run(t, m, session(7, c.agent, repo, "auto"))
			ids := runsOf(t, out)
			args := strings.Split(read(t, filepath.Join(out, "session.args")), "\n")
			if len(ids) != 2 || ids[0] != ids[1] || argAfter(args, c.flag) != ids[0] {
				t.Errorf("the conversation was not resumed once: ids %v, %s %q", ids, c.flag, argAfter(args, c.flag))
			}
			if argAfter(args, c.mode) != "auto" {
				t.Errorf("the permission mode changed: %q", argAfter(args, c.mode))
			}
			if len(api.started) != 1 || len(api.resumed) != 0 || len(api.finished) != 1 || api.finished[0] != 0 || api.reasons[0] != "" {
				t.Errorf("started %d times, resumed %d, finished %v, reasons %q", len(api.started), len(api.resumed), api.finished, api.reasons)
			}
			noTokenOnDisk(t, m.Dir)
		})
	}
}

// Two resumes at most; then the reason names the command's program, and none of its arguments.
func TestASessionThatKeepsBeingRefusedNamesTheCommand(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, log := refusedEnv(t, c.agent)
			t.Setenv(c.env, "refusedalways")
			run(t, m, session(7, c.agent, repo, "auto"))
			if ids := runsOf(t, out); len(ids) != 3 {
				t.Errorf("%d runs, want 3", len(ids))
			}
			if len(api.finished) != 1 || api.finished[0] == 0 || !strings.Contains(api.reasons[0], "bin/setup") {
				t.Errorf("finished %v, reasons %q", api.finished, api.reasons)
			}
			for _, arg := range []string{"api_key", "REDACTME"} {
				if strings.Contains(api.reasons[0], arg) || strings.Contains(log.text(), arg) {
					t.Errorf("the reason or the log has an argument of the command (%s): %q\n%s", arg, api.reasons, log.text())
				}
			}
		})
	}
}

// A review goes on at the PR's head too, and only what its last run wrote is its verdict.
func TestARefusedReviewGoesOn(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, _ := refusedEnv(t, c.agent)
			var s dispatch.Session
			if c.agent == "grok" {
				s = grokReview(t, repo, "auto")
			} else {
				s = agyReview(t, repo, "auto")
			}
			t.Setenv(c.env, "refused")
			t.Setenv("FAKE_REVIEW", validReview)
			run(t, m, s)
			args := strings.Split(read(t, filepath.Join(out, "session.args")), "\n")
			if ids := runsOf(t, out); len(ids) != 2 || ids[0] != ids[1] || argAfter(args, c.mode) != "auto" {
				t.Errorf("runs %v, mode %q", ids, argAfter(args, c.mode))
			}
			if got := read(t, filepath.Join(out, "head")); got != "pr two" {
				t.Errorf("resumed at %q", got)
			}
			if len(api.finished) != 1 || api.finished[0] != 0 || api.reasons[0] != "" || string(api.reviews[0]) != validReview {
				t.Errorf("finished %v, reasons %q, reviews %s", api.finished, api.reasons, api.reviews)
			}
		})
	}
}

// The verdict a refused run left is not sent as the verdict of the run after it.
func TestARefusedReviewsOldVerdictIsNotSent(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, log := refusedEnv(t, c.agent)
			var s dispatch.Session
			if c.agent == "grok" {
				s = grokReview(t, repo, "auto")
			} else {
				s = agyReview(t, repo, "auto")
			}
			t.Setenv(c.env, "refused")
			t.Setenv("FAKE_REVIEW", validReview)
			log.on = func(line string) {
				if strings.Contains(line, "resuming its conversation") {
					_ = os.Setenv("FAKE_REVIEW", "") // the next run writes none
				}
			}
			run(t, m, s)
			if ids := runsOf(t, out); len(ids) != 2 {
				t.Fatalf("runs %v", ids)
			}
			if api.reviews[0] != nil || !strings.Contains(api.reasons[0], "without a verdict") {
				t.Errorf("review %s, reason %q", api.reviews[0], api.reasons[0])
			}
		})
	}
}

// What the agent did after a refusal says the refusal did not end its run: it neither resumes nor fails the session.
func TestARefusalTheAgentWentOnAfterChangesNothing(t *testing.T) {
	for _, c := range refusedCLIs {
		for _, after := range []string{"tool", "text"} {
			t.Run(c.agent+" "+after, func(t *testing.T) {
				m, api, repo, out, _ := refusedEnv(t, c.agent)
				t.Setenv(c.env, "refusedalways")
				t.Setenv("FAKE_AFTER", after)
				run(t, m, session(7, c.agent, repo, "auto"))
				if ids := runsOf(t, out); len(ids) != 1 || api.finished[0] != 0 || api.reasons[0] != "" {
					t.Errorf("runs %v, finished %v, reasons %q", ids, api.finished, api.reasons)
				}
			})
		}
	}
	t.Run("grok text and no result", func(t *testing.T) {
		m, api, repo, out, _ := refusedEnv(t, "grok")
		t.Setenv("FAKE_GROK", "refusedalways")
		t.Setenv("FAKE_AFTER", "textnoresult")
		run(t, m, session(7, "grok", repo, "auto"))
		if ids := runsOf(t, out); len(ids) != 1 || api.reasons[0] != "Grok ended without a result (exit code 0)" {
			t.Errorf("runs %v, reasons %q", ids, api.reasons)
		}
	})
	t.Run("agy late update of an earlier step", func(t *testing.T) { // that is not going on
		m, api, repo, out, _ := refusedEnv(t, "agy")
		t.Setenv("FAKE_AGY", "refused")
		t.Setenv("FAKE_AFTER", "late")
		run(t, m, session(7, "agy", repo, "auto"))
		if ids := runsOf(t, out); len(ids) != 2 || api.finished[0] != 0 {
			t.Errorf("runs %v, finished %v, reasons %q", ids, api.finished, api.reasons)
		}
	})
}

// Every other ending wins over the refusal that came with it.
func TestARefusalNeverHidesAnotherEnding(t *testing.T) {
	type ending struct {
		name, agent, after string
		hang               bool // the run stays after the refusal, for act to end it
		env                map[string]string
		act                func(m *Manager, api *fakeAPI, cancel func())
		reason             string // in the finished event's reason
		failure            string // the finished event's failure kind
		suspended          bool
	}
	stop := func(m *Manager, _ *fakeAPI, _ func()) { m.Stop(7, "its task was cancelled") }
	shutdown := func(_ *Manager, _ *fakeAPI, cancel func()) { cancel() }
	dead := func(_ *Manager, api *fakeAPI, _ func()) {
		api.mu.Lock()
		defer api.mu.Unlock()
		api.renewErr = machine.ErrGone
	}
	cases := []ending{
		{name: "crash", agent: "grok", after: "crash", reason: "exit code 3"},
		{name: "crash", agent: "agy", after: "crash", reason: "code 3"},
		{name: "background wait", agent: "grok", after: "wait", reason: "exit stopped 2 background tasks"},
		{name: "login", agent: "grok", after: "login", failure: "auth"},
		{name: "login", agent: "agy", after: "login", failure: "auth"},
		{name: "usage limit", agent: "agy", after: "limit", failure: "usage_limit"},
		{name: "foreign server", agent: "agy", env: map[string]string{"FAKE_SERVERS": "poimo_agent other"}, reason: "other"},
	}
	for _, c := range refusedCLIs {
		cases = append(cases,
			ending{name: "stop", agent: c.agent, hang: true, act: stop, reason: "stopped by poimo"},
			ending{name: "dead token", agent: c.agent, hang: true, act: dead},
			ending{name: "shutdown", agent: c.agent, hang: true, act: shutdown, suspended: true})
	}
	for _, c := range cases {
		t.Run(c.agent+" "+c.name, func(t *testing.T) {
			m, api, repo, out, _ := refusedEnv(t, c.agent)
			t.Setenv("FAKE_"+strings.ToUpper(c.agent), "refusedalways")
			t.Setenv("FAKE_AFTER", c.after)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if c.hang {
				t.Setenv("FAKE_HANG_RUN", "1")
			}
			s := session(7, c.agent, repo, "auto")
			if c.name == "dead token" { // renewed every now and then from the start
				m.RenewBefore, m.RetryWait = 2*time.Hour, 20*time.Millisecond
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			if err := m.Start(ctx, s, func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			if c.act != nil {
				waitUntil(t, "the refusal", func() bool { return exists(filepath.Join(out, "refused")) })
				c.act(m, api, cancel)
			}
			if !finishesWithin(done, 20*time.Second) {
				t.Fatal("the session did not end")
			}
			if ids := runsOf(t, out); len(ids) != 1 {
				t.Errorf("%d runs, want 1", len(ids))
			}
			finished, reasons, _, suspended := finishedEvents(api)
			if c.suspended {
				if len(finished) != 0 || len(suspended) != 1 {
					t.Errorf("finished %v, suspended %v", finished, suspended)
				}
				return
			}
			if len(finished) != 1 || !strings.Contains(reasons[0], c.reason) {
				t.Errorf("finished %v, reasons %q, want %q", finished, reasons, c.reason)
			}
			if f := api.failures[0]; (c.failure == "") != (f == nil) || (f != nil && f.Kind != c.failure) {
				t.Errorf("failure %+v, want %q", f, c.failure)
			}
		})
	}
}

// A session poimo has nothing left for is not resumed.
func TestARefusedSessionPoimoIsDoneWithIsNotResumed(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, _ := refusedEnv(t, c.agent)
			t.Setenv(c.env, "refusedalways")
			t.Setenv("FAKE_SLEEP", "1")
			done := make(chan struct{})
			if err := m.Start(context.Background(), session(7, c.agent, repo, "auto"), func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the turn", func() bool { return exists(filepath.Join(out, "turn")) })
			m.MarkDone(7)
			<-done
			if ids := runsOf(t, out); len(ids) != 1 || len(api.finished) != 1 {
				t.Errorf("runs %v, finished %v", ids, api.finished)
			}
		})
	}
}

// The count of resumes outlives poimo-agent: a restart during a resumed run, or between two runs, gives none back.
func TestARestartKeepsTheCountOfRefusalResumes(t *testing.T) {
	for _, c := range refusedCLIs {
		for _, when := range []string{"during", "between"} {
			t.Run(c.agent+" "+when, func(t *testing.T) {
				m, api, repo, out, log := refusedEnv(t, c.agent)
				t.Setenv(c.env, "refusedalways")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				want := 4 // refused, resumed (1) and cut; restarted and refused, resumed (2)
				if when == "during" {
					t.Setenv("FAKE_HANG_RUN", "2")
				} else {
					want = 3 // refused, cut before its resume (1); restarted and refused, resumed (2)
					log.on = func(line string) {
						if strings.Contains(line, "resuming its conversation") {
							cancel()
						}
					}
				}
				done := make(chan struct{})
				if err := m.Start(ctx, session(7, c.agent, repo, "auto"), func() { close(done) }); err != nil {
					t.Fatal(err)
				}
				if when == "during" {
					waitUntil(t, "the second run", func() bool {
						b, _ := os.ReadFile(filepath.Join(out, "ids"))
						return len(strings.Fields(string(b))) == 2
					})
					cancel()
				}
				if !finishesWithin(done, 20*time.Second) {
					t.Fatal("the session did not end")
				}
				finished, _, _, suspended := finishedEvents(api)
				if len(finished) != 0 || len(suspended) != 1 {
					t.Fatalf("finished %v, suspended %v", finished, suspended)
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(read(t, filepath.Join(m.Dir, "7", "session.json"))), &rec); err != nil || rec["refusal_resumes"] != 1.0 {
					t.Errorf("refusal_resumes %v (%v)", rec["refusal_resumes"], err)
				}
				t.Setenv("FAKE_HANG_RUN", "")
				restart(t, m, api)
				if ids := runsOf(t, out); len(ids) != want {
					t.Errorf("%d runs, want %d", len(ids), want)
				}
				if len(api.resumed) != 1 || len(api.resumeFailed) != 0 || len(api.finished) != 1 || !strings.Contains(api.reasons[0], "bin/setup") {
					t.Errorf("resumed %d, failed %q, finished %v, reasons %q", len(api.resumed), api.resumeFailed, api.finished, api.reasons)
				}
			})
		}
	}
}

// A run that goes on needs no call to poimo of its own: the session already reached it.
func TestARefusedSessionThatReachedPoimoOnceIsFine(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, log := refusedEnv(t, c.agent)
			t.Setenv(c.env, "refused")
			log.on = func(line string) {
				if strings.Contains(line, "resuming its conversation") {
					_ = os.Setenv(c.env, "nomcp")
				}
			}
			run(t, m, session(7, c.agent, repo, "auto"))
			if ids := runsOf(t, out); len(ids) != 2 || api.finished[0] != 0 || api.reasons[0] != "" {
				t.Errorf("runs %v, finished %v, reasons %q", ids, api.finished, api.reasons)
			}
		})
	}
}

// poimo-agent stops between a refused run and the next one, before it dropped the refused run's verdict: after the
// restart that verdict is still not sent, and the agent still hears that its command was refused.
func TestARestartAfterARefusalDropsTheOldVerdict(t *testing.T) {
	for _, c := range refusedCLIs {
		t.Run(c.agent, func(t *testing.T) {
			m, api, repo, out, log := refusedEnv(t, c.agent)
			var s dispatch.Session
			if c.agent == "grok" {
				s = grokReview(t, repo, "auto")
			} else {
				s = agyReview(t, repo, "auto")
			}
			t.Setenv(c.env, "refused")
			t.Setenv("FAKE_REVIEW", validReview)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			log.on = func(line string) {
				if strings.Contains(line, "resuming its conversation") {
					cancel()
				}
			}
			done := make(chan struct{})
			if err := m.Start(ctx, s, func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			if !finishesWithin(done, 20*time.Second) {
				t.Fatal("the session did not end")
			}
			if len(api.suspended) != 1 {
				t.Fatalf("not suspended: finished %v, reasons %q", api.finished, api.reasons)
			}
			// Killed before it got to remove it, not only shut down.
			if err := os.WriteFile(filepath.Join(m.Dir, "7", ReviewFile), []byte(validReview), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_REVIEW", "") // the next run writes none
			restart(t, m, api)
			if ids := runsOf(t, out); len(ids) != 2 {
				t.Fatalf("runs %v", ids)
			}
			if len(api.finished) != 1 || api.reviews[0] != nil || !strings.Contains(api.reasons[0], "without a verdict") {
				t.Errorf("finished %v, reviews %s, reasons %q", api.finished, api.reviews, api.reasons)
			}
			prompt := filepath.Join(out, "session.args")
			if c.agent == "grok" {
				prompt = filepath.Join(out, "session.prompt")
			}
			if got := read(t, prompt); !strings.Contains(got, "poimo-agent restarted") || !strings.Contains(got, "was refused and did not run") {
				t.Errorf("resumed with %q", got)
			}
		})
	}
}

// The CLI's events come on stdout: a line that looks like one on stderr, where anything may write, is not a refusal.
func TestARefusalOnStderrIsNotOne(t *testing.T) {
	for agent, want := range map[string]string{"grok": "Grok ended without a result (exit code 0)", "agy": "Antigravity ended without a result (exit code 0)"} {
		t.Run(agent, func(t *testing.T) {
			m, api, repo, out, _ := refusedEnv(t, agent)
			t.Setenv("FAKE_"+strings.ToUpper(agent), "refusedalways")
			t.Setenv("FAKE_REFUSAL_FD", "2")
			run(t, m, session(7, agent, repo, "auto"))
			if ids := runsOf(t, out); len(ids) != 1 || api.reasons[0] != want {
				t.Errorf("runs %v, reasons %q", ids, api.reasons)
			}
		})
	}
}
