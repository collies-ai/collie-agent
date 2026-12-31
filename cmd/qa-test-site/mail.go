package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/smtp"
	"net/textproto"
	"slices"
	"strings"
	"time"
)

const (
	mailTimeout = 30 * time.Second
	// The only port Cloudflare takes SMTP on. It is TLS from the first byte: there is no STARTTLS.
	smtpPort = "465"
	// The recipient, or the sender, is on the Cloudflare account's suppression list.
	codeSuppressed = 10205
)

// errNotAllowed: the address is not in the settings file's list. Nothing was connected to.
var errNotAllowed = errors.New("this address is not in the settings file's recipients, so nothing was sent")

// mailer sends the reset email through the Cloudflare Email Service, the way the settings say. It sends once: it never
// retries and never tries the other way, because a refused email counts against the sender that poimo.ai uses too.
type mailer struct {
	settings settings
	// Tests point these at a local server.
	smtpAddr string
	apiURL   string
	roots    *x509.CertPool // nil: the system's
}

func newMailer(s settings) *mailer {
	return &mailer{
		settings: s,
		smtpAddr: net.JoinHostPort(s.SMTPHost, smtpPort),
		apiURL:   "https://api.cloudflare.com/client/v4",
	}
}

// send emails the code and returns what the server answered. Neither the answer nor the error has the token, the code
// or an address in it.
func (m *mailer) send(ctx context.Context, to, code string) (string, error) {
	to, ok := normalizeAddress(to)
	if !ok || !m.settings.allows(to) {
		return "", errNotAllowed
	}
	ctx, cancel := context.WithTimeout(ctx, mailTimeout)
	defer cancel()

	message := resetMessage(m.settings.Sender, to, code, time.Now())
	deliver := m.sendSMTP
	if m.settings.SendWith == viaHTTPS {
		deliver = m.sendHTTPS
	}
	answer, err := deliver(ctx, to, message)
	if err != nil {
		return "", errors.New(m.clean(err.Error(), to, code))
	}
	return m.clean(answer, to, code), nil
}

// resetMessage is the whole email. poimo reads the code as the only number in the subject and text, so neither may
// have another one, and there is no link.
func resetMessage(from, to, code string, now time.Time) []byte {
	domain := from[strings.LastIndex(from, "@")+1:]
	return []byte(strings.Join([]string{
		"From: " + from,
		"To: " + to,
		"Subject: QA password reset",
		"Date: " + now.Format("Mon, 02 Jan 2006 15:04:05 -0700"),
		"Message-ID: <" + randomToken() + "@" + domain + ">",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: 7bit",
		"",
		"Your password reset code is " + code + ".",
		"",
		"It works once and expires soon. Type it in the page that asked for it.",
		"If you did not ask for it, ignore this email.",
		"",
	}, "\r\n"))
}

func (m *mailer) sendSMTP(ctx context.Context, to string, message []byte) (string, error) {
	// TLS before anything else, with the certificate checked: without it the token never leaves this machine.
	dialer := tls.Dialer{Config: &tls.Config{
		ServerName: m.settings.SMTPHost,
		RootCAs:    m.roots,
		MinVersion: tls.VersionTLS12,
	}}
	conn, err := dialer.DialContext(ctx, "tcp", m.smtpAddr)
	if err != nil {
		return "", fmt.Errorf("could not open a secure connection to the SMTP server: %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return "", err
		}
	}
	client, err := smtp.NewClient(conn, m.settings.SMTPHost)
	if err != nil {
		return "", fmt.Errorf("the SMTP server did not greet: %w", err)
	}
	if err := client.Auth(smtp.PlainAuth("", m.settings.SMTPUser, m.settings.Token, m.settings.SMTPHost)); err != nil {
		return "", fmt.Errorf("the SMTP server refused the sign-in: %w", err)
	}
	if err := client.Mail(m.settings.Sender); err != nil {
		return "", fmt.Errorf("the SMTP server refused the sender: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return "", fmt.Errorf("the SMTP server refused the recipient: %w", err)
	}
	answer, err := smtpData(client.Text, message)
	if err != nil {
		return "", err
	}
	_ = client.Quit() // the email is already accepted
	// Cloudflare answers 250 with no Message-ID when it dropped the only recipient because it is suppressed.
	if !strings.Contains(answer, "<") {
		return "", fmt.Errorf("the SMTP server answered %q without a Message-ID: "+
			"nothing was sent, the recipient is probably on the suppression list", answer)
	}
	return answer, nil
}

// smtpData is smtp.Client.Data, which throws away the answer to the message: the one that has the Message-ID.
func smtpData(text *textproto.Conn, message []byte) (string, error) {
	id, err := text.Cmd("DATA")
	if err != nil {
		return "", err
	}
	text.StartResponse(id)
	_, _, err = text.ReadResponse(354)
	text.EndResponse(id)
	if err != nil {
		return "", fmt.Errorf("the SMTP server refused the message: %w", err)
	}
	w := text.DotWriter()
	if _, err := w.Write(message); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	code, answer, err := text.ReadResponse(250)
	var refused *textproto.Error
	if errors.As(err, &refused) {
		return "", fmt.Errorf("the SMTP server refused the message: %w", err)
	}
	if err != nil {
		return "", fmt.Errorf("the SMTP server's answer did not arrive, so the email may have been sent: %w", err)
	}
	return fmt.Sprintf("%d %s", code, answer), nil
}

// sendHTTPS is the API poimo itself sends with (app/mailers/cloudflare_email_delivery.rb in its repo).
func (m *mailer) sendHTTPS(ctx context.Context, to string, message []byte) (string, error) {
	body, err := json.Marshal(map[string]any{
		"from":         m.settings.Sender,
		"recipients":   []string{to},
		"mime_message": string(message),
	})
	if err != nil {
		return "", err
	}
	url := m.apiURL + "/accounts/" + m.settings.AccountID + "/email/sending/send_raw"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+m.settings.Token)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:             http.ProxyFromEnvironment,
			TLSClientConfig:   &tls.Config{RootCAs: m.roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true, // a new connection each time: net/http only repeats a request on a reused one
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("Cloudflare's API did not answer: %w", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("Cloudflare's answer did not arrive whole, so the email may have been sent: %w", err)
	}
	return readAPIAnswer(response.StatusCode, raw, to)
}

func readAPIAnswer(status int, raw []byte, to string) (string, error) {
	var answer struct {
		Success *bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result struct {
			MessageID  string   `json:"message_id"`
			Delivered  []string `json:"delivered"`
			Queued     []string `json:"queued"`
			Bounced    []string `json:"permanent_bounces"`
			Suppressed []string `json:"suppressed_recipients"`
		} `json:"result"`
	}
	parseErr := json.Unmarshal(raw, &answer)
	if status/100 != 2 || (answer.Success != nil && !*answer.Success) {
		if len(answer.Errors) == 0 {
			return "", fmt.Errorf("Cloudflare refused the email: HTTP %d with no reason", status)
		}
		var reasons []string
		suppressed := true
		for _, e := range answer.Errors {
			reasons = append(reasons, fmt.Sprintf("%d %s", e.Code, e.Message))
			suppressed = suppressed && e.Code == codeSuppressed
		}
		hint := ""
		if suppressed {
			hint = " (the recipient or the sender is on the suppression list)"
		}
		return "", fmt.Errorf("Cloudflare refused the email: HTTP %d, %s%s", status, strings.Join(reasons, "; "), hint)
	}
	if parseErr != nil {
		return "", fmt.Errorf("HTTP %d with an answer that cannot be read, so the email may have been sent", status)
	}
	// An accepted request can still list the recipient as not sent to.
	lists := func(addresses []string) bool {
		return slices.ContainsFunc(addresses, func(a string) bool { return strings.EqualFold(a, to) })
	}
	switch id := answer.Result.MessageID; {
	case lists(answer.Result.Suppressed):
		return "", fmt.Errorf("HTTP %d, but nothing was sent: the recipient is on the suppression list", status)
	case lists(answer.Result.Bounced):
		return "", fmt.Errorf("HTTP %d, but the recipient's server refused the email for good (message %s)", status, id)
	case lists(answer.Result.Delivered):
		return fmt.Sprintf("HTTP %d, delivered, message %s", status, id), nil
	case lists(answer.Result.Queued):
		return fmt.Sprintf("HTTP %d, queued, message %s", status, id), nil
	default:
		return fmt.Sprintf("HTTP %d, accepted without saying what happened to the recipient, message %s", status, id), nil
	}
}

// clean makes a server's words fit to print: one line, not too long, and without what must not be printed in case the
// server repeats it.
func (m *mailer) clean(text, to, code string) string {
	plain := base64.StdEncoding.EncodeToString([]byte("\x00" + m.settings.SMTPUser + "\x00" + m.settings.Token))
	text = strings.NewReplacer(
		plain, "[token]",
		m.settings.Token, "[token]",
		to, "[recipient]",
		m.settings.Sender, "[sender]",
		code, "[code]",
	).Replace(text)
	text = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, text)
	if runes := []rune(text); len(runes) > 500 {
		text = string(runes[:500]) + "..."
	}
	return text
}

// newCode is six random digits.
func newCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%06d", n)
}

func randomToken() string { return strings.ToLower(rand.Text()) }
