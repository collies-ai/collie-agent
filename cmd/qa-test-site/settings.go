package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	viaSMTP  = "smtp"
	viaHTTPS = "https"

	// https://developers.cloudflare.com/email-service/api/send-emails/smtp/
	cloudflareSMTPHost = "smtp.mx.cloudflare.net"
	cloudflareSMTPUser = "api_token"
)

// settings is the file a person writes on the QA machine. It holds a token that can send as poimo.ai, so nothing here
// is ever printed.
type settings struct {
	SendWith   string   `json:"send_with"`  // "smtp" or "https"; the site never switches by itself
	SMTPHost   string   `json:"smtp_host"`  // smtp only; Cloudflare's by default
	SMTPUser   string   `json:"smtp_user"`  // smtp only; Cloudflare's by default
	AccountID  string   `json:"account_id"` // https only
	Token      string   `json:"token"`
	Sender     string   `json:"sender"`
	Recipients []string `json:"recipients"` // the only addresses the site may send to
}

var (
	accountIDFormat = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hostFormat      = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
	tokenFormat     = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

func readSettings(path string) (settings, error) {
	var s settings
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	info, err := f.Stat() // of the open file, so that it cannot be swapped in between
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() {
		return s, fmt.Errorf("%s is not a file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return s, fmt.Errorf("others can read %s, and it holds a token: run chmod 600 on it", path)
	}
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return s, fmt.Errorf("%s is not valid settings: %w", path, err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return s, fmt.Errorf("%s has something after the settings", path)
	}
	if err := s.check(); err != nil {
		return s, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *settings) check() error {
	switch s.SendWith {
	case viaSMTP:
		if s.SMTPHost == "" {
			s.SMTPHost = cloudflareSMTPHost
		}
		if s.SMTPUser == "" {
			s.SMTPUser = cloudflareSMTPUser
		}
		if !hostFormat.MatchString(s.SMTPHost) {
			return errors.New("smtp_host must be a host name, without a port (it is always 465)")
		}
	case viaHTTPS:
		if !accountIDFormat.MatchString(s.AccountID) {
			return errors.New("account_id must be the Cloudflare account's id, 32 characters")
		}
	default:
		return errors.New(`send_with must be "smtp" or "https"`)
	}
	if !tokenFormat.MatchString(s.Token) {
		return errors.New("token is missing or has a space in it")
	}
	sender, ok := normalizeAddress(s.Sender)
	if !ok {
		return errors.New("sender must be one plain email address")
	}
	s.Sender = sender
	if len(s.Recipients) == 0 {
		return errors.New("recipients is empty: list the exact addresses the site may send to")
	}
	for i, r := range s.Recipients {
		if s.Recipients[i], ok = normalizeAddress(r); !ok {
			return fmt.Errorf("recipients: entry %d is not a plain email address", i+1)
		}
	}
	return nil
}

func (s *settings) allows(address string) bool {
	return slices.Contains(s.Recipients, address)
}

var addressFormat = regexp.MustCompile(`^[a-z0-9._%+-]+@[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// normalizeAddress returns the address in the one form the site keeps and compares, and whether it is a plain one: no
// display name, no quotes, nothing that could add a header or a second recipient.
func normalizeAddress(address string) (string, bool) {
	address = strings.ToLower(strings.TrimSpace(address))
	if len(address) > 254 || !addressFormat.MatchString(address) {
		return "", false
	}
	if _, err := mail.ParseAddress(address); err != nil {
		return "", false
	}
	return address, true
}
