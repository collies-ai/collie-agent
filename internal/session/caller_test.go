package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/collies-ai/collie-agent/internal/machine"
)

// askEnv makes this test binary a program that asks the service at the socket it names for trial-a's password, and writes
// what it gets in the file of askOutEnv. askHowEnv: "" at once, "orphan" once its parent ended, "exec" becoming another
// program before the answer.
const askEnv, askOutEnv, askHowEnv = "POIMO_TEST_ASK", "POIMO_TEST_ASK_OUT", "POIMO_TEST_ASK_HOW"

func askAsAProgram() {
	out := os.Getenv(askOutEnv)
	if os.Getenv(askHowEnv) == "orphan" {
		for parent := os.Getppid(); os.Getppid() == parent; {
			time.Sleep(10 * time.Millisecond)
		}
	}
	conn, err := net.Dial("unix", os.Getenv(askEnv))
	if err != nil {
		_ = os.WriteFile(out, []byte("no socket"), 0o600)
		return
	}
	_ = json.NewEncoder(conn).Encode(QARequest{Op: qaFill, Name: "TRIAL_A_PASSWORD", Origin: app, Room: -1})
	if os.Getenv(askHowEnv) == "exec" {
		raw, _ := conn.(*net.UnixConn).SyscallConn()
		_ = raw.Control(func(fd uintptr) {
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETFD, 0)
			_ = syscall.SetNonblock(int(fd), false)
			_ = syscall.Exec("/bin/sh", []string{"sh", "-c", fmt.Sprintf(`cat <&%d > "$0.part"; mv "$0.part" "$0"`, fd), out}, os.Environ())
		})
		return
	}
	var said json.RawMessage
	if err := json.NewDecoder(conn).Decode(&said); err != nil {
		said = []byte("no answer")
	}
	_ = os.WriteFile(out+".part", said, 0o600)
	_ = os.Rename(out+".part", out)
}

// Only poimo-agent's own program, under the session's process, gets a password. The rest of check 1.
func TestOnlyAProgramOfTheSessionIsAnswered(t *testing.T) {
	const password = "saved-for-a"
	p := fileStore(t)
	save(t, p, "trial-a", "a@qa.test", app, password)
	self, _ := os.Executable()
	other := filepath.Join(t.TempDir(), "poimo-agent")
	if b, err := os.ReadFile(self); err != nil || os.WriteFile(other, b, 0o755) != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		// session is the script of its process, with $P the program that asks. outside runs it next to the session.
		session, how, program string
		outside, stale        bool
		want                  string
	}{
		{name: "a child", session: `"$P"; :`, want: password},
		{name: "a great-grandchild", session: `sh -c 'sh -c "\"$P\"; :"; :'; :`, want: password},
		{name: "the same program outside", session: "sleep 5", outside: true, want: errCaller.Error()},
		{name: "another program in it", session: `"$P"; :`, program: other, want: errCaller.Error()},
		{name: "its parent ended", session: `sh -c '"$P" & sleep 0.3'; sleep 5`, how: "orphan", want: errCaller.Error()},
		{name: "it became another program", session: `"$P"; :`, how: "exec", want: errCaller.Error()},
		{name: "a session of another time", session: `"$P"; :`, stale: true, want: errCaller.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newQATest(t, p)
			s.q.api = slowAccounts{s.poimo}
			s.q.program = self
			socket, err := s.q.listen(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.q.close()
			if fi, err := os.Stat(filepath.Dir(socket)); err != nil || fi.Mode().Perm()&0o077 != 0 && filepath.Base(filepath.Dir(socket)) != "001" {
				t.Errorf("the socket's folder: %v, %v", fi, err)
			}
			program := c.program
			if program == "" {
				program = self
			}
			out := filepath.Join(t.TempDir(), "out")
			env := append(os.Environ(), "P="+program, askEnv+"="+socket, askOutEnv+"="+out, askHowEnv+"="+c.how)
			session := exec.Command("/bin/sh", "-c", c.session)
			session.Env = env
			session.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := session.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = syscall.Kill(-session.Process.Pid, syscall.SIGKILL); _ = session.Wait() }()
			if c.stale {
				s.q.process = process{pid: session.Process.Pid, started: 1}
				close(s.q.ready)
			} else {
				s.q.began(session.Process.Pid)
			}
			if c.outside {
				ask := exec.Command(program)
				ask.Env = env
				_ = ask.Run()
			}
			var got string
			waitUntil(t, "the answer", func() bool { b, _ := os.ReadFile(out); got = string(b); return got != "" })
			if !strings.Contains(got, c.want) || c.want != password && strings.Contains(got, password) {
				t.Errorf("it got %s, want %q", got, c.want)
			}
		})
	}
}

// slowAccounts gives a caller the time to change before it is answered.
type slowAccounts struct{ accountsAPI }

func (s slowAccounts) TestAccounts(ctx context.Context, id int64) ([]machine.TestAccount, error) {
	time.Sleep(500 * time.Millisecond)
	return s.accountsAPI.TestAccounts(ctx, id)
}

func TestTheSocketsFolderIsPrivateAndGoesAway(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("x", socketPathMax))
	s := newQATest(t, fileStore(t))
	s.q.program = os.Args[0]
	socket, err := s.q.listen(long)
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Dir(socket)
	if fi, err := os.Stat(folder); err != nil || fi.Mode().Perm() != 0o700 || len(socket) > socketPathMax {
		t.Errorf("%s: %v", socket, err)
	}
	s.q.close()
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Error("it was left")
	}
	if p, err := processOf(os.Getpid()); err != nil || p.parent != os.Getppid() || p.started == 0 {
		t.Errorf("this process: %+v, %v (%s)", p, err, strconv.Itoa(os.Getppid()))
	}
}
