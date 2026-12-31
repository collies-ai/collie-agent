package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const (
	testToken = "tok-4f1c-secret"
	testTo    = "trial-a@poimo.example"
	testFrom  = "qa-reset@sender.example"
	// The name in net/http/httptest's certificate, which the local servers use.
	testHost = "example.com"
)

func testSettings(way string) settings {
	return settings{
		SendWith: way, SMTPHost: testHost, SMTPUser: cloudflareSMTPUser, Token: testToken,
		AccountID: strings.Repeat("ab", 16), Sender: testFrom, Recipients: []string{testTo},
	}
}

func testCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return server.TLS.Certificates[0], roots
}

// smtpServer speaks TLS from the first byte, as Cloudflare's does on 465, and keeps what clients say.
type smtpServer struct {
	addr  string
	roots *x509.CertPool

	mu       sync.Mutex
	commands []string
	messages []string
	replies  map[string]string // by command, instead of the usual answer; "." is the answer to the message
}

func startSMTP(t *testing.T) *smtpServer {
	t.Helper()
	certificate, roots := testCertificate(t)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &smtpServer{addr: l.Addr().String(), roots: roots, replies: map[string]string{}}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.talk(conn)
		}
	}()
	return s
}

func (s *smtpServer) talk(conn net.Conn) {
	defer conn.Close()
	text := textproto.NewConn(conn)
	if text.PrintfLine("220 ready") != nil {
		return
	}
	usual := map[string]string{
		"EHLO": "250-hello\r\n250 AUTH PLAIN LOGIN", "AUTH": "235 2.7.0 ok", "MAIL": "250 2.1.0 Ok", "RCPT": "250 2.1.5 Ok",
		"DATA": "354 go on", ".": "250 2.0.0 Ok <assigned@sender.example>", "QUIT": "221 bye",
	}
	answer := func(command string) string {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r, ok := s.replies[command]; ok {
			return r
		}
		return usual[command]
	}
	for {
		line, err := text.ReadLine()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.commands = append(s.commands, line)
		s.mu.Unlock()
		command, _, _ := strings.Cut(line, " ")
		reply := answer(command)
		_ = text.PrintfLine("%s", reply)
		if command == "DATA" && strings.HasPrefix(reply, "354") {
			body, err := io.ReadAll(text.DotReader()) // with \n line ends
			if err != nil {
				return
			}
			s.mu.Lock()
			s.messages = append(s.messages, string(body))
			s.mu.Unlock()
			_ = text.PrintfLine("%s", answer("."))
		}
	}
}

func (s *smtpServer) seen() (commands, messages []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...), append([]string(nil), s.messages...)
}

func (s *smtpServer) mailer() *mailer {
	m := newMailer(testSettings(viaSMTP))
	m.smtpAddr, m.roots = s.addr, s.roots
	return m
}

// checkMessage compares the whole email, with the date and the id, which change, put aside.
func checkMessage(t *testing.T, message, code string) (id string) {
	t.Helper()
	message = strings.ReplaceAll(message, "\r\n", "\n")
	date := regexp.MustCompile(`(?m)^Date: \w{3}, \d{2} \w{3} \d{4} \d{2}:\d{2}:\d{2} [+-]\d{4}$`)
	ids := regexp.MustCompile(`(?m)^Message-ID: <([a-z0-9]+)@sender\.example>$`)
	match := ids.FindStringSubmatch(message)
	if match == nil {
		t.Fatalf("no Message-ID in:\n%s", message)
	}
	message = ids.ReplaceAllString(date.ReplaceAllString(message, "Date: D"), "Message-ID: I")
	want := `From: qa-reset@sender.example
To: trial-a@poimo.example
Subject: QA password reset
Date: D
Message-ID: I
MIME-Version: 1.0
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: 7bit

Your password reset code is ` + code + `.

It works once and expires soon. Type it in the page that asked for it.
If you did not ask for it, ignore this email.
`
	if message != want {
		t.Errorf("message:\n%s\nwant:\n%s", message, want)
	}
	_, text, _ := strings.Cut(message, "\n\n")
	if numbers := regexp.MustCompile(`\d+`).FindAllString(text, -1); len(numbers) != 1 || numbers[0] != code {
		t.Errorf("numbers in the text: %v, want only the code", numbers)
	}
	return match[1]
}

func TestSMTPSend(t *testing.T) {
	server := startSMTP(t)
	m := server.mailer()
	for _, code := range []string{"012345", "678901"} {
		answer, err := m.send(context.Background(), " Trial-A@poimo.example ", code)
		if err != nil {
			t.Fatal(err)
		}
		if answer != "250 2.0.0 Ok <assigned@sender.example>" {
			t.Errorf("answer = %q", answer)
		}
	}
	commands, messages := server.seen()
	login := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00api_token\x00"+testToken))
	want := []string{"EHLO localhost", login, "MAIL FROM:<" + testFrom + ">", "RCPT TO:<" + testTo + ">", "DATA", "QUIT"}
	if got := strings.Join(commands, "\n"); got != strings.Join(append(want, want...), "\n") {
		t.Errorf("commands:\n%s", got)
	}
	if len(messages) != 2 {
		t.Fatalf("%d messages", len(messages))
	}
	if checkMessage(t, messages[0], "012345") == checkMessage(t, messages[1], "678901") {
		t.Error("two emails with the same Message-ID")
	}
}

func TestSMTPRefusals(t *testing.T) {
	for name, c := range map[string]struct{ command, reply, want string }{
		"sign-in":       {"AUTH", "535 5.7.8 Authentication failed", "refused the sign-in: 535"},
		"sender":        {"MAIL", "550 5.7.1 Sender denied", "refused the sender: 550"},
		"recipient":     {"RCPT", "550 5.7.1 denied " + testTo, "refused the recipient: 550"},
		"message":       {".", "554 5.7.1 rejected 246810 " + testToken, "refused the message: 554"},
		"no Message-ID": {".", "250 2.0.0 Ok", "suppression list"},
	} {
		t.Run(name, func(t *testing.T) {
			server := startSMTP(t)
			server.replies[c.command] = c.reply
			_, err := server.mailer().send(context.Background(), testTo, "246810")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			for _, secret := range []string{testToken, testTo, testFrom, "246810"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%q is in the error: %v", secret, err)
				}
			}
			commands, _ := server.seen()
			if n := strings.Count(strings.Join(commands, "\n"), "EHLO"); n != 1 {
				t.Errorf("%d attempts, want 1", n)
			}
		})
	}
}

// The token must not leave the machine unless the server proves who it is, over TLS.
func TestSMTPTokenNeedsTrustedTLS(t *testing.T) {
	t.Run("untrusted certificate", func(t *testing.T) {
		server := startSMTP(t)
		m := server.mailer()
		m.roots = x509.NewCertPool()
		_, err := m.send(context.Background(), testTo, "246810")
		if err == nil || !strings.Contains(err.Error(), "secure connection") {
			t.Errorf("err = %v", err)
		}
		if commands, _ := server.seen(); len(commands) > 0 {
			t.Errorf("the server was told %q", commands)
		}
	})
	t.Run("certificate of another host", func(t *testing.T) {
		server := startSMTP(t)
		m := server.mailer()
		m.settings.SMTPHost = "smtp.sender.example"
		if _, err := m.send(context.Background(), testTo, "246810"); err == nil {
			t.Error("sent")
		}
		if commands, _ := server.seen(); len(commands) > 0 {
			t.Errorf("the server was told %q", commands)
		}
	})
	t.Run("no TLS", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		got := make(chan string, 1)
		go func() {
			conn, err := l.Accept()
			if err != nil {
				got <- ""
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, "220 ready\r\n250-hello\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
			all, _ := io.ReadAll(bufio.NewReader(conn))
			got <- string(all)
		}()
		m := newMailer(testSettings(viaSMTP))
		m.smtpAddr = l.Addr().String()
		if _, err := m.send(context.Background(), testTo, "246810"); err == nil {
			t.Error("sent")
		}
		said := <-got
		encoded := base64.StdEncoding.EncodeToString([]byte("\x00api_token\x00" + testToken))
		if strings.Contains(said, testToken) || strings.Contains(said, encoded) || strings.Contains(said, "EHLO") {
			t.Errorf("the server was told %q", said)
		}
	})
}

func TestHTTPSSend(t *testing.T) {
	const listed = `{"success":true,"errors":[],"result":{"message_id":"<x@sender.example>","delivered":[%d],"queued":[%q],"permanent_bounces":[%b],"suppressed_recipients":[%s]}}`
	result := func(list string) string {
		out := listed
		for mark, name := range map[string]string{"%d": "delivered", "%q": "queued", "%b": "bounced", "%s": "suppressed"} {
			value := ""
			if name == list {
				value = `"Trial-A@poimo.example"`
			}
			out = strings.Replace(out, mark, value, 1)
		}
		return out
	}
	for name, c := range map[string]struct {
		status       int
		body         string
		answer, fail string
	}{
		"delivered":       {200, result("delivered"), "HTTP 200, delivered, message <x@sender.example>", ""},
		"queued":          {200, result("queued"), "HTTP 200, queued, message <x@sender.example>", ""},
		"in no list":      {200, result(""), "HTTP 200, accepted without saying", ""},
		"bounced":         {200, result("bounced"), "", "refused the email for good"},
		"dropped":         {200, result("suppressed"), "", "suppression list"},
		"suppressed":      {400, `{"success":false,"errors":[{"code":10205,"message":"recipient_suppressed"}]}`, "", "suppression list"},
		"refused":         {403, `{"success":false,"errors":[{"code":10102,"message":"forbidden ` + testToken + `"}]}`, "", "HTTP 403, 10102 forbidden [token]"},
		"refused in 200":  {200, `{"success":false,"errors":[{"code":10202,"message":"invalid"}]}`, "", "10202 invalid"},
		"no reason":       {502, `<html>`, "", "HTTP 502 with no reason"},
		"unreadable":      {200, `<html>`, "", "cannot be read"},
		"redirect is not": {307, ``, "", "HTTP 307"},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if got := r.Method + " " + r.URL.Path; got != "POST /accounts/"+strings.Repeat("ab", 16)+"/email/sending/send_raw" {
					t.Errorf("request = %s", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
					t.Errorf("Authorization = %q", got)
				}
				var body struct {
					From       string   `json:"from"`
					Recipients []string `json:"recipients"`
					Message    string   `json:"mime_message"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.From != testFrom || len(body.Recipients) != 1 || body.Recipients[0] != testTo {
					t.Errorf("from %q to %q", body.From, body.Recipients)
				}
				checkMessage(t, body.Message, "246810")
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer server.Close()
			m := newMailer(testSettings(viaHTTPS))
			m.apiURL = server.URL
			m.roots = x509.NewCertPool()
			m.roots.AddCert(server.Certificate())

			answer, err := m.send(context.Background(), testTo, "246810")
			if c.fail == "" && (err != nil || !strings.HasPrefix(answer, c.answer)) {
				t.Errorf("answer = %q, %v", answer, err)
			}
			if c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
				t.Errorf("err = %v, want %q", err, c.fail)
			}
			if err != nil && strings.Contains(err.Error(), testToken) {
				t.Errorf("the token is in the error: %v", err)
			}
			if requests != 1 {
				t.Errorf("%d requests, want 1", requests)
			}
		})
	}
}

func TestHTTPSTokenNeedsTrustedTLS(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the server got the request")
	}))
	server.Config.ErrorLog = quiet()
	server.StartTLS()
	defer server.Close()
	m := newMailer(testSettings(viaHTTPS))
	m.apiURL = server.URL
	m.roots = x509.NewCertPool()
	if _, err := m.send(context.Background(), testTo, "246810"); err == nil {
		t.Error("sent")
	}
}

// An address that is not listed is refused before anything is connected to: the first connection the listener gets is
// the one the test makes afterwards.
func TestUnlistedAddressOpensNoConnection(t *testing.T) {
	for _, way := range []string{viaSMTP, viaHTTPS} {
		t.Run(way, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			m := newMailer(testSettings(way))
			m.smtpAddr, m.apiURL = l.Addr().String(), "https://"+l.Addr().String()
			for _, to := range []string{
				"other@poimo.example", "", "trial-a@poimo.example.org", "x+" + testTo,
				testTo + ", other@poimo.example", testTo + "\r\nBcc: other@poimo.example", "<" + testTo + ">",
			} {
				if _, err := m.send(context.Background(), to, "246810"); err != errNotAllowed {
					t.Errorf("send to %q: %v", to, err)
				}
			}
			mine, err := net.Dial("tcp", l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer mine.Close()
			first, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if first.RemoteAddr().String() != mine.LocalAddr().String() {
				t.Error("something was connected to")
			}
		})
	}
}
