package session

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Captured from the 2.1.358 terminal, but for the rule above it and the path.
const trustScreen358 = "\x1b[2G\x1b[38;5;220m\x1b[1mTrust\x1b[8Gthis\x1b[13Grepository?\x1b[22m\x1b[39m\r\r\n\r\r\n" +
	"\x1b[2G\x1b[1m/home/me/Projects/oss/poimo-gate\x1b[22m\r\r\n\r\r\n" +
	"\x1b[2GFiles\x1b[8Ghere\x1b[13Gcan\x1b[17Grun\x1b[21Gcode\x1b[26Gwithout\x1b[34Gasking.\x1b[42G\x1b]8;id=tq3bj3;https://code.claude.com/docs/en/permissions#project-allow-rules-and-workspace-trust\x07\x1b[38;5;248mLearn more: https://code.claude.com/docs/en/permissions\x1b[39m\x1b]8;;\x07\r\r\n\r\r\n" +
	"\x1b[2G\x1b[38;5;153m❯\x1b[4GNo,\x1b[8Gexit\x1b[39m\r\r\n" +
	"\x1b[4GYes,\x1b[9GI\x1b[11Gtrust\x1b[17Gthis\x1b[22Grepository\r\r\n\r\r\n" +
	"\x1b[2G\x1b[38;5;248menter\x1b[8Gto\x1b[11Gconfirm\x1b[19G·\x1b[21Gesc\x1b[25Gto\x1b[28Gcancel\x1b[39m\r\r\n\x1b[1C\x1b[4A\x1b[>0q\x1b[?u\x1b]7501;?\x07\x1b[c"

const trustScreen358Text = `Trust this repository?
/…/Projects/oss/poimo-gate
Files here can run code without asking. Learn more: https://code.claude.com/docs/en/permissions
❯ No, exit
  Yes, I trust this repository
enter to confirm · esc to cancel`

// answerTo is what the adapter's answers type for a screen, read as execute reads it.
func answerTo(t *testing.T, screen string) []string {
	t.Helper()
	cmd, err := Claude{}.Command(Launch{SessionDir: t.TempDir(), TokenEnv: TokenEnv, Purpose: "code"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ans := range cmd.Answers {
		var dialog []string
		for _, raw := range strings.FieldsFunc(screen, func(r rune) bool { return r == '\r' || r == '\n' }) {
			line := stripEscapes(raw)
			if dialog == nil && !ans.Match.MatchString(line) {
				continue
			}
			dialog = append(dialog, line)
			if keys, done := ans.respond(dialog); done {
				return keys
			}
		}
	}
	return nil
}

func TestTheTrustQuestionOf2_1_358IsAnsweredYes(t *testing.T) {
	for name, screen := range map[string]string{"text": trustScreen358Text, "terminal bytes": trustScreen358} {
		if got := answerTo(t, screen); strings.Join(got, "|") != keyDown+"|"+keyEnter {
			t.Errorf("%s: typed %q, want down, enter", name, got)
		}
	}
}

// The other trust questions of 2.1.358 cover more than the repo, or another folder: a person answers them.
func TestTheOtherTrustQuestionsOf2_1_358AreNotAnswered(t *testing.T) {
	for _, question := range []string{
		"Trust this repository and your home folder?",
		"Trust this folder?",
		"Trust every worktree listed in this folder?",
		"Do not trust this repository?",
	} {
		if got := answerTo(t, strings.Replace(trustScreen358Text, "Trust this repository?", question, 1)); got != nil {
			t.Errorf("%s: typed %q, want nothing", question, got)
		}
	}
	for _, option := range []string{"Yes, I trust this repository and your home folder", "Yes, I trust every repository"} {
		if got := answerTo(t, strings.Replace(trustScreen358Text, "Yes, I trust this repository", option, 1)); got != nil {
			t.Errorf("%s: typed %q, want nothing", option, got)
		}
	}
}

func TestStripEscapesKeepsTheSpacesColumnMovesDraw(t *testing.T) {
	for in, want := range map[string]string{
		"\x1b[2G\x1b[1mTrust\x1b[8Gthis\x1b[13Grepository?":  "Trust this repository?",
		"\x1b[2G/a/My\x1b[8GDisen\u0303o\x1b[16Gweb/r":       "/a/My Disen\u0303o  web/r", // a combining accent takes no column
		"\x1b[2G/\u65e5\u672c\x1b[8G\u8a9e/r\x1b[13Gx":       "/\u65e5\u672c \u8a9e/r x",  // these take two
		"\x1b[2G\x1b]8;;https://x.test/\x07Learn\x1b[8Gmore": "Learn more",                // a link's address takes none
		"\x1b[3Cone\x1b[2Ctwo\x1b[13Gthree":                  "one  two three",            // both kinds of move
		"first\x1b[1Gagain":                                  "first again",               // a move back never joins two words
	} {
		if got := strings.TrimSpace(stripEscapes(in)); got != want {
			t.Errorf("stripEscapes(%q) = %q, want %q", in, got, want)
		}
	}
}

// drawn is a line as Claude Code 2.1.358 draws it: the words placed with absolute column moves, from column col.
func drawn(col int, line string) string {
	var b strings.Builder
	for i, word := range strings.Split(line, " ") {
		if i > 0 {
			col++
		}
		if word != "" {
			fmt.Fprintf(&b, "\x1b[%dG%s", col, word)
		}
		col += utf8.RuneCountInString(word)
	}
	return b.String() + "\r\r\n"
}

// screen358 is the trust screen of 2.1.358 with these path lines.
func screen358(question string, path ...string) string {
	s := drawn(2, question) + "\r\r\n"
	for _, p := range path {
		s += drawn(2, p)
	}
	return s + "\r\r\n" + drawn(2, "Files here can run code without asking.") + "\r\r\n" +
		drawn(2, "❯ No, exit") + drawn(4, "Yes, I trust this repository") + "\r\r\n" + drawn(2, "enter to confirm · esc to cancel")
}

const newQuestion = "Trust this repository?"

// How long a session waits before it is ended as idle: long when its question should be answered, as a slow machine takes
// a while, and short when nothing should be typed.
const (
	patient = 10 * time.Second
	brief   = 700 * time.Millisecond
)

// answered runs a session of repo whose Claude Code shows screen and says whether it was answered Yes. One that gets
// no key is ended as idle, and then the first thing it reads is that ending's /exit.
func answered(t *testing.T, m *Manager, id int64, repo, out, screen string, idle time.Duration) bool {
	t.Helper()
	logs := &syncBuffer{}
	m.Log = log.New(logs, "", 0)
	t.Setenv("FAKE_TRUST", "screen")
	t.Setenv("FAKE_TRUST_SCREEN", screen)
	m.IdleTimeout, m.IdlePoll = idle, 20*time.Millisecond
	_ = os.Remove(filepath.Join(out, "claude", "trusted"))
	run(t, m, session(id, "claude", repo, "auto"))
	switch got := read(t, filepath.Join(out, "claude", "trusted")); got {
	case "trusted":
		return true
	case "refused: /exit":
		return false
	default:
		t.Fatalf("the trust question got %q; log:\n%s", got, logs.String())
		return false
	}
}

func TestTheNewTrustQuestionIsAnsweredForTheBoundRepo(t *testing.T) {
	m, _, repo, out := env(t)
	link := filepath.Join(filepath.Dir(repo), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	half := len(repo) / 2
	for name, c := range map[string]struct {
		id   int64
		path []string
	}{
		"the repo":             {201, []string{repo}},
		"wrapped":              {202, []string{"│ " + repo[:half], "│ " + repo[half:]}},
		"through another link": {203, []string{link}},
	} {
		if !answered(t, m, c.id, repo, out, screen358(newQuestion, c.path...), patient) {
			t.Errorf("%s: the question was not answered", name)
		}
	}
}

// The space a path has right where the screen wraps is not drawn.
func TestAPathThatWrapsAtASpaceIsRead(t *testing.T) {
	m, _, repo, out := env(t)
	spaced := filepath.Join(filepath.Dir(repo), "my repo")
	if err := os.Rename(repo, spaced); err != nil {
		t.Fatal(err)
	}
	if !answered(t, m, 204, spaced, out, screen358(newQuestion, "│ "+strings.TrimSuffix(spaced, " repo"), "│ repo"), patient) {
		t.Error("the question was not answered")
	}
}

func TestNoKeyIsTypedForAnotherFolder(t *testing.T) {
	m, _, repo, out := env(t)
	other := filepath.Join(filepath.Dir(repo), "other")
	inside := filepath.Join(repo, "inside")
	for _, d := range []string{other, inside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		id     int64
		screen string
	}{
		"another folder":             {211, screen358(newQuestion, other)},
		"a folder in it, wrapped":    {212, screen358(newQuestion, "│ "+repo, "│ /inside")},
		"its parent":                 {213, screen358(newQuestion, filepath.Dir(repo))},
		"a folder that is not there": {214, screen358(newQuestion, repo+"-gone")},
		"a shortened path":           {215, screen358(newQuestion, "/…/"+filepath.Base(repo))},
		"no path":                    {216, screen358(newQuestion)},
		"the home folder too":        {217, screen358("Trust this repository and your home folder?", repo)},
		"older, another folder": {218, " Do you trust the files in this folder?\r\n\r\n " + other + "\r\n\r\n" +
			" ❯ 1. No, exit\r\n   2. Yes, proceed\r\n\r\n Enter to confirm · Esc to exit\r\n"},
		"2.1.50, another folder above": {219, " Accessing workspace:\r\n\r\n " + other + "\r\n\r\n" +
			" Quick safety check: Is this a project you created or one you trust?\r\n\r\n ❯ No, exit\r\n   Yes, I trust this folder\r\n\r\n Enter to confirm · Esc to cancel\r\n"},
	} {
		if answered(t, m, c.id, repo, out, c.screen, brief) {
			t.Errorf("%s: the question was answered", name)
		}
	}
}

// Each trust question is answered with its own Yes, whole: a label that says more trusts more.
func TestAYesThatIsNotTheQuestionsOwnIsNotChosen(t *testing.T) {
	m, _, repo, out := env(t)
	const files, project = "Do you trust the files in this folder?", "Is this a project you created or one you trust?"
	id := int64(260)
	for _, c := range []struct{ question, yes string }{
		{newQuestion, "Yes, I trust this folder and your home folder"},
		{newQuestion, "Yes, I trust this folder"},
		{newQuestion, "Yes, proceed"},
		{newQuestion, "Yes, proceed and trust your home folder"},
		{files, "Yes, proceed and trust your home folder"},
		{files, "Yes, I trust this repository"},
		{project, "Yes, I trust this folder and your home folder"},
		{project, "Yes, proceed"},
	} {
		id++
		screen := strings.Replace(screen358(c.question, repo), drawn(4, "Yes, I trust this repository"), drawn(4, c.yes), 1)
		if answered(t, m, id, repo, out, screen, brief) {
			t.Errorf("%s was answered with %q", c.question, c.yes)
		}
	}
}

// The folder is the one the dialog itself names: a path printed near it says nothing about it.
func TestThePathIsReadFromTheDialogItself(t *testing.T) {
	m, _, repo, out := env(t)
	other := filepath.Join(filepath.Dir(repo), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	files := func(above, path string) string {
		return " " + above + "\r\n Do you trust the files in this folder?\r\n\r\n " + path + "\r\n\r\n" +
			" ❯ 1. No, exit\r\n   2. Yes, proceed\r\n\r\n Enter to confirm · Esc to exit\r\n"
	}
	project := func(above, path, below string) string {
		return " " + above + "\r\n Accessing workspace:\r\n\r\n " + path + "\r\n\r\n" +
			" Quick safety check: Is this a project you created or one you trust?\r\n\r\n " + below + "\r\n\r\n" +
			" ❯ No, exit\r\n   Yes, I trust this folder\r\n\r\n Enter to confirm · Esc to cancel\r\n"
	}
	for name, c := range map[string]struct {
		id     int64
		screen string
		want   bool
	}{
		"files: the repo above, another folder in it":   {281, files(repo, other), false},
		"files: another folder above, the repo in it":   {282, files(other, repo), true},
		"files: two folders in it":                      {283, files("", repo+"\r\n "+other), false},
		"files: the repo and one that is not there":     {284, files("", repo+"\r\n "+other+"-gone"), false},
		"project: the repo above, another folder in it": {285, project(repo, other, "Security guide"), false},
		"project: another folder above, the repo in it": {286, project(other, repo, "Security guide"), true},
		"project: another folder below the question":    {287, project("", repo, other), false},
		"new: another folder below the path":            {288, screen358(newQuestion, repo, "", other), false},
	} {
		idle := brief
		if c.want {
			idle = patient
		}
		if got := answered(t, m, c.id, repo, out, c.screen, idle); got != c.want {
			t.Errorf("%s: answered %v, want %v", name, got, c.want)
		}
	}
}

// Older releases show the folder they started in: the session's worktree.
func TestTheOlderTrustQuestionsAreAnsweredForTheWorktree(t *testing.T) {
	m, _, repo, out := env(t)
	for name, c := range map[string]struct {
		id     int64
		screen string
	}{
		"1.0.60, framed": {221, "│ Do you trust the files in this folder?   │\r\n│   │\r\n│ " + WorktreePath(repo, 221) + "   │\r\n│   │\r\n" +
			"│ ❯ 1. No, exit   │\r\n│   2. Yes, proceed   │\r\n╰──╯\r\n   Enter to confirm · Esc to exit\r\n"},
		"2.1.50, above the question": {222, " Accessing workspace:\r\n\r\n " + WorktreePath(repo, 222) + "\r\n\r\n" +
			" Quick safety check: Is this a project you created or one you trust?\r\n\r\n ❯ No, exit\r\n   Yes, I trust this folder\r\n\r\n Enter to confirm · Esc to cancel\r\n"},
	} {
		if !answered(t, m, c.id, repo, out, c.screen, patient) {
			t.Errorf("%s: the question was not answered", name)
		}
	}
}

// Trust is kept for the main checkout: a bound folder that is a linked worktree of one outside the allowed folders
// must not have it trusted, whatever the wording.
func TestNoKeyIsTypedWhenTheMainCheckoutIsNotAllowed(t *testing.T) {
	m, _, repo, out := env(t)
	linked := filepath.Join(filepath.Dir(repo), "allowed", "linked")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "linked", linked)
	older := " Is this a project you created or one you trust?\r\n\r\n ❯ No, exit\r\n   Yes, I trust this folder\r\n\r\n Enter to confirm · Esc to cancel\r\n"

	allowFolders(m, filepath.Dir(linked))
	if answered(t, m, 231, linked, out, screen358(newQuestion, repo), brief) {
		t.Error("a checkout outside the allowed folders was trusted")
	}
	if answered(t, m, 232, linked, out, older, brief) {
		t.Error("a checkout outside the allowed folders was trusted on the older question")
	}
	allowFolders(m, filepath.Dir(repo))
	if !answered(t, m, 233, linked, out, screen358(newQuestion, repo), patient) {
		t.Error("the main checkout is allowed, and the question was not answered")
	}
	if answered(t, m, 234, linked, out, screen358(newQuestion, linked), brief) {
		t.Error("answered for a path that is not the main checkout")
	}
}

// A resumed session asks again, and right after a start the allowed folders are not known yet.
func TestAResumedSessionAnswersTrustOnceTheFoldersAreKnown(t *testing.T) {
	m, api, repo, out := env(t)
	t.Setenv("FAKE_TRUST", "screen")
	t.Setenv("FAKE_TRUST_SCREEN", screen358(newQuestion, repo))
	trusted := filepath.Join(out, "claude", "trusted")
	suspend(t, m, session(241, "claude", repo, "auto"), func() bool { _, err := os.Stat(trusted); return err == nil })
	_ = os.Remove(trusted)

	next := &Manager{API: api, Dir: m.Dir, MaxConcurrency: 2, KillGrace: m.KillGrace, RetryWait: m.RetryWait, AnswerSettle: m.AnswerSettle, AnswerKeyGap: m.AnswerKeyGap}
	known := time.Now().Add(600 * time.Millisecond)
	allowIf(next, func(string) error {
		if time.Now().Before(known) {
			return errors.New("not known yet")
		}
		return nil
	})
	next.Resume(context.Background(), &adopter{}, func(int64, string, string) {})
	waitUntil(t, "the trust question to be answered", func() bool { _, err := os.Stat(trusted); return err == nil })
	if got := read(t, trusted); got != "trusted" {
		t.Errorf("the trust question got %q", got)
	}
	if time.Now().Before(known) {
		t.Error("answered before the allowed folders were known")
	}
	next.Wait()
}
