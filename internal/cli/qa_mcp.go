package cli

import (
	"flag"
	"fmt"
	"io"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/collies-ai/collie-agent/internal/session"
)

// qaMCP runs an MCP server of a QA session on stdio. The session starts it; it is not in the usage.
func (a *App) qaMCP(args []string) int {
	fs := flag.NewFlagSet(session.QAMCPCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		b       session.QABrowserServer
		u       session.QAUploadServer
		account session.QAProfileAccount
	)
	fs.StringVar(&b.Node, "node", "", "")
	fs.StringVar(&b.Server, "server", "", "")
	fs.StringVar(&b.Executable, "executable", "", "")
	fs.StringVar(&b.Dir, "dir", "", "")
	fs.StringVar(&b.Files, "files", "", "")
	fs.StringVar(&account.Profile.Dir, "account-dir", "", "")
	fs.StringVar(&account.Profile.Name, "account-profile", config.DefaultProfile, "")
	fs.StringVar(&account.Project, "project", "", "")
	fs.StringVar(&account.Codebase, "codebase", "", "")
	fs.StringVar(&u.Origin, "origin", "", "")
	fs.StringVar(&u.Alias, "alias", "", "")
	if len(args) == 0 || fs.Parse(args[1:]) != nil || fs.NArg() > 0 || b.Dir == "" {
		fmt.Fprintln(a.Stderr, "poimo-agent: this command is run by a QA session")
		return exitUsage
	}
	var err error
	switch args[0] {
	case "browser":
		if b.Files == "" {
			return exitUsage
		}
		if account.Profile.Dir != "" {
			b.Values = &account
		}
		err = b.Serve(a.ctx(), a.Stdin, a.Stdout, a.Stderr)
	case "upload":
		u.Dir = b.Dir
		err = u.Serve(a.ctx(), a.Stdin, a.Stdout)
	default:
		return exitUsage
	}
	if err != nil && a.ctx().Err() == nil {
		return a.fail(err)
	}
	return exitOK
}
