// Command qa-test-site is a small site to try sign-in with real QA sessions: sign-up with odd password rules, sign-in,
// reset by email, pages that try to get hold of a password, and passkeys. It is a test tool, not part of poimo-agent:
// it is not in .goreleaser.yaml and no release carries it. See README.md in this folder.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const usage = `Usage:
  go run ./cmd/qa-test-site [-settings FILE] [-data FILE]
                                                        start the site; without settings it sends no email
  go run ./cmd/qa-test-site send-test -settings FILE -to ADDRESS
                                                        send one test email and print the server's answer
`

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "qa-test-site:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	sendTest := len(args) > 0 && args[0] == "send-test"
	if sendTest {
		args = args[1:]
	}
	flags := flag.NewFlagSet("qa-test-site", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), usage)
		flags.PrintDefaults()
	}
	settingsPath := flags.String("settings", "", "the email settings file, readable only by you (required by send-test)")
	var to, dataPath string
	var port, otherPort int
	if sendTest {
		flags.StringVar(&to, "to", "", "the address to send to, one of the settings file's recipients (required)")
	} else {
		flags.StringVar(&dataPath, "data", "", "the file the accounts are kept in (default ~/.qa-test-site/accounts.json)")
		flags.IntVar(&port, "port", 4747, "the app's port on localhost")
		flags.IntVar(&otherPort, "other-port", 4748, "the other site's port on localhost")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	var mail *mailer
	if *settingsPath != "" {
		settings, err := readSettings(*settingsPath)
		if err != nil {
			return err
		}
		mail = newMailer(settings)
	}

	if sendTest {
		if mail == nil {
			return errors.New("-settings is required: README.md in cmd/qa-test-site says how to make the file")
		}
		if to == "" {
			return errors.New("-to is required")
		}
		answer, err := mail.send(context.Background(), to, newCode())
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Accepted. The server answered:", answer)
		return nil
	}

	if dataPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dataPath = filepath.Join(home, ".qa-test-site", "accounts.json")
	}
	// The ports first: a second copy of the site stops here, before it opens the accounts of the first one.
	appListener, err := listenLocal(port)
	if err != nil {
		return err
	}
	defer appListener.Close()
	otherListener, err := listenLocal(otherPort)
	if err != nil {
		return err
	}
	defer otherListener.Close()
	accounts, err := openStore(dataPath)
	if err != nil {
		return err
	}

	appHost, otherHost := localHost(appListener), localHost(otherListener)
	site := newSite(accounts, mail, appHost, otherHost, log.New(out, "", log.LstdFlags))
	fmt.Fprintf(out, "The test site:  http://%s\nThe other site: http://%s\nAccounts:       %s\n", appHost, otherHost, dataPath)

	if mail == nil {
		fmt.Fprintln(out, "Email:          not set up, so no password can be reset")
	}

	failed := make(chan error, 2)
	go func() { failed <- serve(appListener, site.appHandler()) }()
	go func() { failed <- serve(otherListener, site.otherHandler()) }()
	return <-failed
}

// listenLocal listens on the loopback address only: no other computer can reach the site.
func listenLocal(port int) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
}

func localHost(l net.Listener) string {
	return fmt.Sprintf("localhost:%d", l.Addr().(*net.TCPAddr).Port)
}

func serve(l net.Listener, h http.Handler) error {
	server := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	return server.Serve(l)
}
