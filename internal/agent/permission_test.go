package agent

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/dispatch"
	"github.com/collies-ai/collie-agent/internal/machine"
)

// A full from collie runs in auto: the state says so, and the log once until it changes.
func TestAFullFromCollieIsLoggedOnceAndKeptInTheState(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	remote := &flakyRemote{bindings: []machine.Binding{{RunnerID: 11, Project: "collies", Codebase: "collie", Purpose: "code", Folder: root, PermissionMode: "full"}}}
	var buf bytes.Buffer
	r := &Runner{Profile: testProfile(t, ""), Log: log.New(&buf, "", 0), Remote: remote, state: &config.State{},
		Settings: &config.Settings{RootFolders: []string{root}}, dispatcher: &dispatch.Dispatcher{}}
	sync := func(wantLogs int, wantMode string, wantLowered bool) {
		t.Helper()
		if err := r.syncBindings(context.Background()); err != nil {
			t.Fatal(err)
		}
		st, err := r.Profile.LoadState()
		if err != nil || len(st.Bindings) != 1 || st.Bindings[0].PermissionMode != wantMode || st.Bindings[0].FullLowered != wantLowered {
			t.Errorf("state = %+v (%v), want %s, lowered %v", st, err, wantMode, wantLowered)
		}
		if n := strings.Count(buf.String(), "binding 11 (collies/collie): poimo asked for permission mode full; it runs in auto"); n != wantLogs {
			t.Errorf("logged %d times, want %d: %s", n, wantLogs, buf.String())
		}
	}
	sync(1, "auto", true)
	sync(1, "auto", true)
	r.Settings = &config.Settings{RootFolders: []string{root}, PermissionMode: "full"}
	sync(1, "full", false)
	r.Settings = &config.Settings{RootFolders: []string{root}}
	sync(2, "auto", true)
}

// A mode changed only in config.json reaches collie in the heartbeat right after the one that applied it: here the
// interval never ends, so only a heartbeat asked for on purpose can carry it.
func TestAModeChangedInTheConfigReachesCollieAtOnce(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	remote := &flakyRemote{bindings: []machine.Binding{{RunnerID: 11, Purpose: "code", Folder: root, PermissionMode: "full"}, {RunnerID: 12, Purpose: "coordinator"}}}
	api := &recordingHeartbeats{}
	next := make(chan *config.Settings, 1)
	current := config.Settings{RootFolders: []string{root}}
	r := &Runner{Profile: testProfile(t, ""), API: api, Remote: remote, state: &config.State{}, Settings: &config.Settings{RootFolders: []string{root}},
		dispatcher: &dispatch.Dispatcher{Sessions: dispatch.Unsupported{}}, beat: make(chan struct{}, 1),
		Sleep: func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }}
	r.ReloadSettings = func() (*config.Settings, error) {
		select {
		case s := <-next:
			current = *s
		default:
		}
		s := current
		return &s, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.heartbeatLoop(ctx, make(chan struct{})) }()
	defer func() { cancel(); <-done }()
	sent := func(n int) string {
		t.Helper()
		waitFor(t, fmt.Sprintf("heartbeat %d", n), func() bool { api.mu.Lock(); defer api.mu.Unlock(); return len(api.sent) >= n })
		api.mu.Lock()
		defer api.mu.Unlock()
		return fmt.Sprint(api.sent[n-1].PermissionModes)
	}
	if got := sent(1); got != "[]" {
		t.Errorf("before the first sync: %s", got)
	}
	if got := sent(2); got != "[{11 auto collie}]" {
		t.Errorf("after the first sync: %s", got)
	}
	next <- &config.Settings{RootFolders: []string{root}, PermissionMode: "full"}
	r.signalBeat() // the interval ends: this heartbeat reads the change and applies it after its answer
	sent(3)
	if got := sent(4); got != "[{11 full machine}]" {
		t.Errorf("after the config changed: %s", got)
	}
}
