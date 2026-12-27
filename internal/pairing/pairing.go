// Package pairing pairs a machine with collie through the OAuth 2.0 device authorization grant (RFC 8628):
// poimo-agent asks for a device code, the person approves the user code in the browser, and poimo-agent polls the
// token endpoint until it gets the machine's id and token.
package pairing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
)

// ClientID is the OAuth client collie knows poimo-agent as.
const ClientID = "collie-agent"

// DeviceCodeGrant is the RFC 8628 grant type.
const DeviceCodeGrant = "urn:ietf:params:oauth:grant-type:device_code"

// slowDownStep is how much RFC 8628 §3.5 says to add to the interval on every slow_down.
const slowDownStep = 5 * time.Second

// maxInterval caps the backoff after timeouts and server errors.
const maxInterval = 60 * time.Second

// defaultInterval is used when the server does not send one (RFC 8628 §3.2).
const defaultInterval = 5 * time.Second

// cancelGrace is how long a token request in flight may still take after Poll is cancelled.
const cancelGrace = 3 * time.Second

// unexpectedResponse is the code decodeError gives an answer that is not an OAuth error (a proxy's page, say).
const unexpectedResponse = "unexpected_response"

var (
	// ErrStillWaiting means Client.StopAt came before the person answered. The request is still valid.
	ErrStillWaiting = errors.New("still waiting for the approval")
	// ErrDenied means the person denied the device on collie.
	ErrDenied = errors.New("the pairing was denied in collie")
	// ErrExpired means the device code expired before anyone approved it.
	ErrExpired = errors.New("the code expired before it was approved: run `poimo-agent pair` again")
)

// Machine describes this machine to collie when it asks for a device code.
type Machine struct {
	Name     string
	OS       string
	Hostname string
}

// deviceAuthorization is collie's answer to the device authorization request.
type deviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// Result is a successful pairing.
type Result struct {
	MachineID    string
	MachineToken string
}

// Client runs the device flow against one collie server.
type Client struct {
	Server string // e.g. https://collies.sh, no trailing slash
	HTTP   *http.Client
	// Sleep waits d or until ctx is done. Tests replace it so they do not wait for real.
	Sleep func(ctx context.Context, d time.Duration) error
	// Now is the clock; tests replace it together with Sleep.
	Now func() time.Time
	// StopAt, when set, is when Poll stops waiting with ErrStillWaiting. It never cuts off a request in flight.
	StopAt time.Time
	// OnSchedule, when set, is called with the request every time Poll sets when the next poll is, to save it.
	OnSchedule func(r *config.PendingPairing)
}

// NewClient returns a Client with real time and a 30-second HTTP timeout.
func NewClient(server string) *Client {
	return &Client{Server: server, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// oauthError is the RFC 6749 §5.2 error body.
type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *oauthError) Error() string {
	if e.Description != "" {
		return e.Code + ": " + e.Description
	}
	return e.Code
}

// Authorize asks collie for a device code (RFC 8628 §3.1) and returns the request to show the person and Poll.
func (c *Client) Authorize(ctx context.Context, m Machine) (*config.PendingPairing, error) {
	form := url.Values{"client_id": {ClientID}, "name": {m.Name}, "os": {m.OS}, "hostname": {m.Hostname}}
	status, body, err := c.postForm(ctx, "/oauth/device_authorization", form)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("collie refused the pairing request (HTTP %d): %w", status, decodeError(body))
	}
	var da deviceAuthorization
	if err := json.Unmarshal(body, &da); err != nil {
		return nil, fmt.Errorf("unexpected answer from collie: %w", err)
	}
	if da.DeviceCode == "" || da.UserCode == "" || da.VerificationURI == "" {
		return nil, errors.New("unexpected answer from collie: missing device_code, user_code or verification_uri")
	}
	if err := ValidateVerificationURI(da.VerificationURI); err != nil {
		return nil, err
	}
	if da.VerificationURIComplete != "" {
		if err := ValidateVerificationURI(da.VerificationURIComplete); err != nil {
			return nil, err
		}
	}
	r := &config.PendingPairing{
		Server: c.Server, Name: m.Name, DeviceCode: da.DeviceCode, UserCode: da.UserCode,
		VerificationURI: da.VerificationURI, VerificationURIComplete: da.VerificationURIComplete, IntervalSeconds: da.Interval,
	}
	if r.IntervalSeconds <= 0 {
		r.IntervalSeconds = int(defaultInterval / time.Second)
	}
	now := c.now().UTC()
	r.NextPollAt = now.Add(time.Duration(r.IntervalSeconds) * time.Second)
	if da.ExpiresIn > 0 {
		r.ExpiresAt = now.Add(time.Duration(da.ExpiresIn) * time.Second)
	}
	return r, nil
}

// Poll waits for the person to approve the request (RFC 8628 §3.4–3.5). It polls when the request says the next poll is
// due, adds 5 seconds to the interval on every slow_down, and gives up when the code expires. Network errors and 5xx
// are retried until then. It keeps r's schedule up to date, so another Poll can go on with the same request.
func (c *Client) Poll(ctx context.Context, r *config.PendingPairing) (*Result, error) {
	interval := time.Duration(r.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = defaultInterval
	}
	form := url.Values{"grant_type": {DeviceCodeGrant}, "device_code": {r.DeviceCode}, "client_id": {ClientID}}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := c.now()
		// Never longer than the interval, in case the clock moved since the request was saved.
		wait := max(0, min(r.NextPollAt.Sub(now), interval))
		if !r.ExpiresAt.IsZero() && !now.Add(wait).Before(r.ExpiresAt) {
			return nil, ErrExpired
		}
		if wait > 0 {
			// A poll that is due is always made, so short waits repeated one after another still get the answer.
			stop := !c.StopAt.IsZero() && now.Add(wait).After(c.StopAt)
			if stop {
				wait = max(0, c.StopAt.Sub(now))
			}
			if err := c.sleep(ctx, wait); err != nil {
				return nil, err
			}
			if stop {
				return nil, ErrStillWaiting
			}
		}
		status, body, err := c.poll(ctx, form)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil || status >= 500:
			// A timeout or a network error: RFC 8628 §3.5 says to poll less often before retrying.
			interval = backOff(interval)
		case status == http.StatusOK:
			return parseToken(body)
		default:
			oe := decodeError(body)
			switch oe.Code {
			case "authorization_pending":
			case "slow_down":
				interval += slowDownStep
			case "access_denied":
				return nil, ErrDenied
			case "expired_token":
				return nil, ErrExpired
			default:
				return nil, fmt.Errorf("pairing failed (HTTP %d): %w", status, oe)
			}
		}
		r.IntervalSeconds = int(interval / time.Second)
		r.NextPollAt = c.now().Add(interval).UTC()
		if c.OnSchedule != nil {
			c.OnSchedule(r)
		}
	}
}

// poll makes one token request. The answer to the first one after the approval carries the machine's token and is given
// only once, so a request in flight when ctx is cancelled gets a moment to finish.
func (c *Client) poll(ctx context.Context, form url.Values) (int, []byte, error) {
	reqCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(cancelGrace, cancel) })()
	return c.postForm(reqCtx, "/oauth/token", form)
}

// Over reports whether err, from Poll, ends the request: it was denied, it expired or collie does not know it (any
// more). After any other error the same request can still be approved and polled.
func Over(err error) bool {
	var oe *oauthError
	return errors.Is(err, ErrDenied) || errors.Is(err, ErrExpired) || (errors.As(err, &oe) && oe.Code != unexpectedResponse)
}

// backOff doubles the interval after a failed request, up to maxInterval. It never lowers the interval in force:
// one the server set above the cap, or slow_down increases past it, stay as they are.
func backOff(d time.Duration) time.Duration {
	if d >= maxInterval {
		return d
	}
	return min(d*2, maxInterval)
}

// ValidateVerificationURI checks a URL collie sent for the person to open: an absolute https URL (http only on a
// loopback host, for development), so a broken or hostile server cannot make the OS opener run a local file, an
// option or a custom scheme.
func ValidateVerificationURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return fmt.Errorf("collie sent an invalid verification URL %q", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return nil
		}
	}
	return fmt.Errorf("collie sent a verification URL that is not https: %q", raw)
}

func parseToken(body []byte) (*Result, error) {
	var raw struct {
		MachineID    json.RawMessage `json:"machine_id"`
		MachineToken string          `json:"machine_token"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("unexpected answer from collie: %w", err)
	}
	// collie sends the id as a number; accept a string too.
	id := strings.Trim(string(raw.MachineID), `"`)
	if id == "null" {
		id = ""
	}
	if id == "" || raw.MachineToken == "" {
		return nil, errors.New("unexpected answer from collie: missing machine_id or machine_token")
	}
	return &Result{MachineID: id, MachineToken: raw.MachineToken}, nil
}

func (c *Client) postForm(ctx context.Context, path string, form url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Server+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

func decodeError(body []byte) *oauthError {
	var oe oauthError
	if err := json.Unmarshal(body, &oe); err != nil || oe.Code == "" {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return &oauthError{Code: unexpectedResponse, Description: snippet}
	}
	return &oe
}
