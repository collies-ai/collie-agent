package clones

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// What a machine can do in a repository.
const (
	Yes     = "yes"
	No      = "no"
	Unknown = "unknown"
)

// Access is what this machine can do in a repository. Reason says why Read or Push is not yes ("" when both are).
type Access struct {
	Read, Push, Reason string
	// SSOLink authorizes the login for the organization (ReasonSSORequired). It is only for the person at this machine.
	SSOLink string
}

// Checker finds out what this machine can do in a repository. It makes the two requests git makes before a fetch and
// before a push, with the credential git would use, and reads GitHub's HTTP status; they change nothing.
type Checker struct {
	// Transport carries the requests to GitHub (nil: http.DefaultTransport).
	Transport http.RoundTripper
	// StepTimeout bounds each command and request, and Timeout a repository's whole check (0: the defaults).
	StepTimeout, Timeout time.Duration
}

const (
	defaultStepTimeout = 20 * time.Second
	defaultTimeout     = time.Minute
)

// credential is a GitHub login, kept in memory only. It prints as "[redacted]", whatever the verb.
type credential struct{ user, password string }

func (credential) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[redacted]")) }

// Check finds out what this machine can do in repo. The error is only for a check that means nothing: the gate stopped
// allowing the repository meanwhile, or ctx ended.
func (c Checker) Check(ctx context.Context, repo Repo) (Access, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	a, err := c.check(checkCtx, repo)
	if ctx.Err() != nil {
		return Access{}, ctx.Err()
	}
	if err != nil {
		if errors.Is(err, errNotAllowed) {
			return Access{}, err
		}
		return Access{Read: Unknown, Push: Unknown, Reason: failure(err)}, nil
	}
	// The gate may have closed during the last step.
	return a, repo.check()
}

func (c Checker) check(ctx context.Context, repo Repo) (Access, error) {
	if err := repo.check(); err != nil {
		return Access{}, err
	}
	if _, err := exec.LookPath("gh"); err != nil {
		return c.withoutLogin(ctx, repo, ReasonNoGh)
	}
	if _, err := exec.LookPath("git"); err != nil {
		return Access{}, err
	}
	cred, err := c.credential(ctx, repo)
	if err != nil {
		return Access{}, err
	}
	if cred == nil {
		return c.withoutLogin(ctx, repo, ReasonNoGhLogin)
	}
	read, err := c.ask(ctx, repo, "git-upload-pack", cred)
	if err != nil {
		return Access{}, err
	}
	switch {
	case read.status == http.StatusNotFound:
		return Access{Read: No, Push: No, Reason: ReasonNoAccess}, nil
	case read.status == http.StatusUnauthorized:
		return c.withoutLogin(ctx, repo, ReasonNoGhLogin)
	case read.sso:
		return ssoRequired(read), nil
	case read.status != http.StatusOK:
		return other, nil
	}
	push, err := c.ask(ctx, repo, "git-receive-pack", cred)
	if err != nil {
		return Access{}, err
	}
	switch {
	case push.status == http.StatusNotFound: // access was lost after the read request
		return Access{Read: No, Push: No, Reason: ReasonNoAccess}, nil
	case push.status == http.StatusUnauthorized:
		return c.withoutLogin(ctx, repo, ReasonNoGhLogin)
	case push.sso:
		return ssoRequired(push), nil
	case push.status == http.StatusForbidden:
		return Access{Read: Yes, Push: No, Reason: ReasonReadOnly}, nil
	case push.status != http.StatusOK:
		return other, nil
	}
	archived, err := c.archived(ctx, repo)
	if err != nil {
		return Access{}, err
	}
	if archived {
		return Access{Read: Yes, Push: No, Reason: ReasonArchived}, nil
	}
	return Access{Read: Yes, Push: Yes}, nil
}

var other = Access{Read: Unknown, Push: Unknown, Reason: ReasonOther}

func ssoRequired(a answer) Access {
	return Access{Read: Unknown, Push: Unknown, Reason: ReasonSSORequired, SSOLink: a.ssoLink}
}

// withoutLogin is the answer when gh gives no login that works: whether the repository can still be read, because it is
// public or over SSH. Whether it can be pushed to stays unknown.
func (c Checker) withoutLogin(ctx context.Context, repo Repo, reason string) (Access, error) {
	read, err := c.ask(ctx, repo, "git-upload-pack", nil)
	if err != nil {
		return Access{}, err
	}
	switch read.status {
	case http.StatusOK:
		return Access{Read: Yes, Push: Unknown, Reason: reason}, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
	default:
		return other, nil
	}
	ssh, err := c.readsOverSSH(ctx, repo)
	if err != nil {
		return Access{}, err
	}
	if ssh {
		return Access{Read: Yes, Push: Unknown, Reason: reason}, nil
	}
	return Access{Read: No, Push: Unknown, Reason: reason}, nil
}

// credential is the login git would use for repo, from gh's credential helper and no other; nil when gh gives none.
func (c Checker) credential(ctx context.Context, repo Repo) (*credential, error) {
	ctx, cancel := c.step(ctx)
	defer cancel()
	// The empty helper drops the ones configured before it, and the empty username a global one of another account. gh
	// goes by name, not by path: a gh wrapper first in PATH is the one sessions use.
	out, err := run(ctx, repo, "protocol=https\nhost=github.com\n\n", nil, "git",
		"-c", "credential.https://github.com.helper=",
		"-c", "credential.https://github.com.helper=!gh auth git-credential",
		"-c", "credential.https://github.com.username=",
		"credential", "fill")
	if stopped(err) {
		return nil, err
	}
	var cred credential
	for _, line := range strings.Split(out, "\n") {
		switch key, value, _ := strings.Cut(line, "="); key {
		case "username":
			cred.user = value
		case "password":
			cred.password = value
		}
	}
	if err != nil || cred.password == "" {
		return nil, nil
	}
	return &cred, nil
}

// answer is GitHub's answer to git's first request.
type answer struct {
	status  int
	sso     bool // a 403 that asks to authorize the login for the organization's SSO
	ssoLink string
}

// ask makes the request git makes before it uses service (git-upload-pack to fetch, git-receive-pack to push), with cred
// or, when nil, with no login.
func (c Checker) ask(ctx context.Context, repo Repo, service string, cred *credential) (answer, error) {
	if err := repo.check(); err != nil {
		return answer{}, err
	}
	ctx, cancel := c.step(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repo.httpsURL()+"/info/refs?service="+service, nil)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("User-Agent", "git/2.0 (poimo-agent)")
	if cred != nil {
		req.SetBasicAuth(cred.user, cred.password)
	}
	client := http.Client{
		Transport: c.Transport,
		// No redirect is followed: it could take the login to another host, or to a repository the gate did not allow.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return answer{}, err
	}
	resp.Body.Close()
	a := answer{status: resp.StatusCode}
	if sso := resp.Header.Get("X-GitHub-SSO"); sso != "" && resp.StatusCode == http.StatusForbidden {
		a.sso, a.ssoLink = true, ssoLink(sso)
	}
	return a, nil
}

// ssoLink is the link in GitHub's X-GitHub-SSO header ("required; url=https://github.com/orgs/..."), "" for anything
// that is not a github.com page.
func ssoLink(header string) string {
	_, link, _ := strings.Cut(header, "url=")
	link = strings.TrimSpace(link)
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return ""
	}
	return u.String()
}

// archived tells whether GitHub says the repository is archived; false when that cannot be known. The permissions in the
// same answer are not read: for a GitHub App they say no to everything on a repository it can push to.
func (c Checker) archived(ctx context.Context, repo Repo) (bool, error) {
	ctx, cancel := c.step(ctx)
	defer cancel()
	out, err := run(ctx, repo, "", nil, "gh", "api", "--hostname", "github.com", "repos/"+repo.FullName())
	if errors.Is(err, errNotAllowed) {
		return false, err
	}
	var r struct {
		Archived bool `json:"archived"`
	}
	if err != nil || json.Unmarshal([]byte(out), &r) != nil {
		return false, nil
	}
	return r.Archived, nil
}

// readsOverSSH tells whether git can read the repository with the person's SSH key. An unknown host or a key that needs a
// passphrase is a no: nothing is asked and no host is accepted.
func (c Checker) readsOverSSH(ctx context.Context, repo Repo) (bool, error) {
	ctx, cancel := c.step(ctx)
	defer cancel()
	u := repo.sshURL()
	// The rule for the whole URL wins over a global one that turns SSH into HTTPS.
	_, err := run(ctx, repo, "", []string{"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=10"}, "git",
		"-c", "url."+u+".insteadOf="+u, "ls-remote", "--", u, "HEAD")
	if stopped(err) {
		return false, err
	}
	return err == nil, nil
}

func (c Checker) step(ctx context.Context) (context.Context, context.CancelFunc) {
	d := c.StepTimeout
	if d <= 0 {
		d = defaultStepTimeout
	}
	return context.WithTimeout(ctx, d)
}

// stopped tells whether a command gave no answer because it was not let finish, rather than because it failed.
func stopped(err error) bool {
	return errors.Is(err, errNotAllowed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// failure is the reason for a step that got no answer.
func failure(err error) string {
	var netErr net.Error
	var urlErr *url.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return ReasonTimeout
	case errors.As(err, &urlErr):
		return ReasonNetwork
	}
	return ReasonOther
}
