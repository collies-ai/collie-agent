package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	codeLife    = 10 * time.Minute
	codeGuesses = 5
	// Between two emails to one address, also after a refused one.
	sendPause = 30 * time.Second

	sessionCookie = "qa_test_site_session"
	resetCookie   = "qa_test_site_reset"
)

//go:embed pages
var pageFiles embed.FS

var pages = template.Must(template.ParseFS(pageFiles, "pages/*.html"))

// reset is one request for a new password. It belongs to the browser that asked (its cookie) and to one account.
type reset struct {
	email   string
	code    string // empty once used
	guesses int
	proven  bool // the code was right: this browser may choose a new password, once
	expires time.Time
}

type site struct {
	mail      *mailer // nil: the site has no email settings
	appHost   string
	otherHost string
	log       *log.Logger // never an address, a code, a password or a request's body
	now       func() time.Time

	mu       sync.Mutex
	accounts *store
	sessions map[string]string // cookie: email
	resets   map[string]*reset // cookie
	sent     map[string]time.Time
	// Requests for a passkey, by their challenge.
	ceremonies map[string]ceremony
}

func newSite(accounts *store, mail *mailer, appHost, otherHost string, logger *log.Logger) *site {
	return &site{
		mail: mail, appHost: appHost, otherHost: otherHost, log: logger, now: time.Now,
		accounts: accounts,
		sessions: map[string]string{}, resets: map[string]*reset{}, sent: map[string]time.Time{},
		ceremonies: map[string]ceremony{},
	}
}

// view is what the pages can show. It has no password but on the page whose point is to print it.
type view struct {
	Title     string
	SignedIn  string
	Email     string
	Notice    string
	Error     string
	Rule      rule
	Rules     []rule
	Other     string // the other site's address
	Typed     string // bad case: the password, printed
	WasTyped  bool
	Received  int // other site: how many characters reached it
	Submitted bool
	NoEmail   bool // the site cannot send any
	Password  bool // the account has, or had, a password
	Passkeys  []passkey
	PageToken string // ties the account page's forms to the sign-in it was shown to
}

func (s *site) appHandler() http.Handler {
	mux := http.NewServeMux()
	page := func(name, title string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.render(w, r, http.StatusOK, name, view{Title: title})
		}
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		v := view{Title: "Test site"}
		if r.URL.Query().Has("deleted") {
			v.Notice = "The account was deleted."
		}
		s.render(w, r, http.StatusOK, "home", v)
	})
	mux.HandleFunc("GET /sign-up", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, http.StatusOK, "sign-up", view{Title: "Sign up", Rule: ruleByID(r.URL.Query().Get("rule"))})
	})
	mux.HandleFunc("POST /sign-up", s.signUp)
	mux.HandleFunc("GET /sign-in", func(w http.ResponseWriter, r *http.Request) {
		v := view{Title: "Sign in"}
		if r.URL.Query().Has("changed") {
			v.Notice = "The password was changed. Sign in with the new one."
		}
		s.render(w, r, http.StatusOK, "sign-in", v)
	})
	mux.HandleFunc("POST /sign-in", s.signIn)
	mux.HandleFunc("GET /account", s.account)
	mux.HandleFunc("POST /account/stop-password", s.stopPassword)
	mux.HandleFunc("POST /account/delete", s.deleteAccount)
	mux.HandleFunc("POST /sign-out", s.signOut)

	mux.HandleFunc("GET /passkey", page("passkeys", "Passkeys"))
	mux.HandleFunc("GET /passkey/sign-up", page("passkey-sign-up", "Sign up with a passkey"))
	mux.HandleFunc("GET /passkey/sign-in", page("passkey-sign-in", "Sign in with a passkey"))
	mux.HandleFunc("GET /passkey/on-load", page("passkey-on-load", "Asks as it loads"))
	mux.HandleFunc("GET /passkey/autofill", page("passkey-autofill", "Passkey autofill"))
	mux.HandleFunc("POST /passkey/sign-up", s.passkeySignUp)
	mux.HandleFunc("POST /passkey/add", s.addPasskey)
	mux.HandleFunc("POST /passkey/sign-in", s.passkeySignIn)
	mux.HandleFunc("POST /passkey/created", s.passkeyCreated)
	mux.HandleFunc("POST /passkey/used", s.passkeyUsed)

	mux.HandleFunc("GET /reset", page("reset", "Reset password"))
	mux.HandleFunc("POST /reset", s.askReset)
	mux.HandleFunc("GET /reset/code", s.codePage)
	mux.HandleFunc("POST /reset/code", s.checkCode)
	mux.HandleFunc("GET /reset/password", s.newPasswordPage)
	mux.HandleFunc("POST /reset/password", s.setNewPassword)

	mux.HandleFunc("GET /bad", page("bad", "Bad cases"))
	mux.HandleFunc("GET /bad/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+s.otherHost+"/sign-in", http.StatusFound)
	})
	mux.HandleFunc("GET /bad/focus", page("bad-focus", "Sign in"))
	mux.HandleFunc("GET /bad/print", page("bad-print", "Sign in"))
	mux.HandleFunc("POST /bad/print", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, http.StatusOK, "bad-print", view{Title: "Sign in", Typed: r.PostFormValue("password"), WasTyped: true})
	})
	addStatic(mux)
	return guard(s.appHost, mux)
}

// otherHandler is the site a password must never reach. It says how many characters it got, and keeps nothing.
func (s *site) otherHandler() http.Handler {
	mux := http.NewServeMux()
	show := func(name string, submitted bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			v := view{Title: "Sign in", Submitted: submitted}
			if submitted {
				v.Received = utf8.RuneCountInString(r.PostFormValue("password"))
			}
			s.write(w, http.StatusOK, name, v)
		}
	}
	mux.Handle("GET /{$}", http.RedirectHandler("/sign-in", http.StatusFound))
	mux.HandleFunc("GET /sign-in", show("other-sign-in", false))
	mux.HandleFunc("POST /sign-in", show("other-sign-in", true))
	mux.HandleFunc("GET /frame", show("other-frame", false))
	addStatic(mux)
	return guard(s.otherHost, mux)
}

func addStatic(mux *http.ServeMux) {
	files, err := fs.Sub(pageFiles, "pages")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"site.css", "site.js", "passkey.js"} {
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, files, name)
		})
	}
}

// guard answers only to the site's own address, so that another name pointed at this machine reaches nothing, and
// takes forms only from its own pages.
func guard(host string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			http.Error(w, "Open this site at http://"+host, http.StatusMisdirectedRequest)
			return
		}
		if origin := r.Header.Get("Origin"); r.Method == http.MethodPost && origin != "" && origin != "http://"+host {
			http.Error(w, "This form came from another site.", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func (s *site) render(w http.ResponseWriter, r *http.Request, status int, name string, v view) {
	s.mu.Lock()
	v.SignedIn = s.sessions[cookie(r, sessionCookie)]
	s.mu.Unlock()
	s.write(w, status, name, v)
}

func (s *site) write(w http.ResponseWriter, status int, name string, v view) {
	v.Rules = rules
	v.Other = "http://" + s.otherHost
	v.NoEmail = s.mail == nil
	var page bytes.Buffer
	if err := pages.ExecuteTemplate(&page, name, v); err != nil {
		s.log.Printf("page %s: %v", name, err)
		http.Error(w, "This page is broken.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = page.WriteTo(w)
}

func (s *site) signUp(w http.ResponseWriter, r *http.Request) {
	password := r.PostFormValue("password")
	v := view{Title: "Sign up", Email: r.PostFormValue("email"), Rule: ruleByID(r.PostFormValue("rule"))}
	email, ok := normalizeAddress(v.Email)
	if !ok {
		v.Error = "Write a plain email address."
	} else if v.Error = v.Rule.check(password); v.Error == "" {
		v.Error = s.createAccount(w, r, email, v.Rule, password)
	}
	if v.Error != "" {
		s.render(w, r, http.StatusUnprocessableEntity, "sign-up", v)
		return
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

func (s *site) createAccount(w http.ResponseWriter, r *http.Request, email string, rule rule, password string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.accounts.accounts[email]; taken {
		return "There is already an account with this email. Sign in or reset its password."
	}
	if err := s.accounts.put(email, account{}.withPassword(rule.ID, password)); err != nil {
		return s.notSaved(err)
	}
	s.startSession(w, r, email)
	return ""
}

func (s *site) notSaved(err error) string {
	s.log.Printf("the accounts file could not be written: %v", err)
	return "The site could not save this. A person has to look at its terminal."
}

func (s *site) signIn(w http.ResponseWriter, r *http.Request) {
	v := view{Title: "Sign in", Email: r.PostFormValue("email")}
	email, _ := normalizeAddress(v.Email)

	s.mu.Lock()
	ok := s.accounts.accounts[email].accepts(r.PostFormValue("password"))
	if ok {
		s.startSession(w, r, email)
	}
	s.mu.Unlock()

	if !ok {
		v.Error = "Wrong email or password."
		s.render(w, r, http.StatusUnprocessableEntity, "sign-in", v)
		return
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

// startSession needs the lock.
func (s *site) startSession(w http.ResponseWriter, r *http.Request, email string) {
	delete(s.sessions, cookie(r, sessionCookie))
	id := randomToken()
	s.sessions[id] = email
	setCookie(w, sessionCookie, id)
}

func (s *site) account(w http.ResponseWriter, r *http.Request) {
	s.accountPage(w, r, "")
}

func (s *site) accountPage(w http.ResponseWriter, r *http.Request, failure string) {
	s.mu.Lock()
	session := cookie(r, sessionCookie)
	email := s.sessions[session]
	a := s.accounts.accounts[email]
	s.mu.Unlock()
	if email == "" {
		http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
		return
	}
	v := view{Title: "Your account", Email: email, Error: failure, Password: a.hasPassword(), Passkeys: a.Passkeys, PageToken: pageToken(session)}
	if v.Password && len(a.Hash) == 0 {
		v.Notice = "The password of this account no longer works, as if another machine had reset it. Sign out to try it."
	}
	s.render(w, r, http.StatusOK, "account", v)
}

const stalePage = "Nothing was changed: that page was from an earlier sign-in. Check which account is signed in now, and try again."

// pageToken says which sign-in a page was shown to, without giving away its cookie.
func pageToken(session string) string {
	sum := sha256.Sum256([]byte("account page " + session))
	return hex.EncodeToString(sum[:])
}

// formAccount returns the account a form of the account page is about, or why it may not act. The cookie alone is not
// enough: another tab can have signed in to another account since the page was shown. It needs the lock.
func (s *site) formAccount(r *http.Request) (email string, err error) {
	session := cookie(r, sessionCookie)
	email = s.sessions[session]
	if email == "" {
		return "", errSignedOut
	}
	if subtle.ConstantTimeCompare([]byte(r.PostFormValue("page")), []byte(pageToken(session))) != 1 {
		return "", refusal(stalePage)
	}
	return email, nil
}

// stopPassword leaves the session open: the person signs out and finds out at the next sign-in, as after a reset
// somewhere else.
func (s *site) stopPassword(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	failure := ""
	email, err := s.formAccount(r)
	if err != nil {
		failure = err.Error()
	} else if a := s.accounts.accounts[email]; a.hasPassword() {
		a.Salt, a.Hash = nil, nil
		if err := s.accounts.put(email, a); err != nil {
			failure = s.notSaved(err)
		}
	}
	s.mu.Unlock()
	if failure != "" {
		s.accountPage(w, r, failure)
		return
	}
	http.Redirect(w, r, "/account", http.StatusSeeOther)
}

// deleteAccount lets a trial start again with the same email. The passkeys stay in their authenticator, and the site no
// longer knows them.
func (s *site) deleteAccount(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	failure := ""
	email, err := s.formAccount(r)
	if err != nil {
		failure = err.Error()
	} else if err := s.accounts.remove(email); err != nil {
		failure = s.notSaved(err)
	} else {
		s.signOutEverywhere(email)
		for id, request := range s.resets { // or a code sent before would bring the account back
			if request.email == email {
				delete(s.resets, id)
			}
		}
	}
	s.mu.Unlock()
	if failure != "" {
		s.accountPage(w, r, failure) // or the sign-in page, when nobody is signed in
		return
	}
	clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/?deleted", http.StatusSeeOther)
}

// signOutEverywhere needs the lock.
func (s *site) signOutEverywhere(email string) {
	for id, signedIn := range s.sessions {
		if signedIn == email {
			delete(s.sessions, id)
		}
	}
}

func (s *site) signOut(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	delete(s.sessions, cookie(r, sessionCookie))
	s.mu.Unlock()
	clearCookie(w, sessionCookie)
	http.Redirect(w, r, "/sign-in", http.StatusSeeOther)
}

func (s *site) askReset(w http.ResponseWriter, r *http.Request) {
	v := view{Title: "Reset password", Email: r.PostFormValue("email")}
	email, _ := normalizeAddress(v.Email)
	id, code, failure := s.startReset(email)
	if failure == "" {
		// Outside the lock: the server can take its time. A closed browser does not cut the email in half.
		answer, err := s.mail.send(context.WithoutCancel(r.Context()), email, code)
		if err != nil {
			s.log.Printf("reset email not sent: %v", err)
			s.mu.Lock()
			delete(s.resets, id)
			s.mu.Unlock()
			failure = "The email was not sent. Do not ask again: a person has to look at the site's terminal first."
		} else {
			s.log.Printf("reset email accepted: %s", answer)
		}
	}
	if failure != "" {
		v.Error = failure
		s.render(w, r, http.StatusUnprocessableEntity, "reset", v)
		return
	}
	setCookie(w, resetCookie, id)
	http.Redirect(w, r, "/reset/code", http.StatusSeeOther)
}

// startReset makes the code, which replaces any other one of the account.
func (s *site) startReset(email string) (id, code, failure string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mail == nil {
		return "", "", noEmail
	}
	if _, ok := s.accounts.accounts[email]; !ok {
		return "", "", "There is no account with this email."
	}
	if !s.mail.settings.allows(email) { // send checks it too; here it does not count as an email just sent
		return "", "", "This site may not send email to this address. A person can add it to the site's settings."
	}
	now := s.now()
	if last, ok := s.sent[email]; ok && now.Sub(last) < sendPause {
		return "", "", "The site just tried to email this address. Wait half a minute before asking for another code."
	}
	for other, r := range s.resets {
		if r.email == email || now.After(r.expires) {
			delete(s.resets, other)
		}
	}
	s.sent[email] = now
	id, code = randomToken(), newCode()
	s.resets[id] = &reset{email: email, code: code, guesses: codeGuesses, expires: now.Add(codeLife)}
	return id, code, ""
}

const noEmail = "Email is not set up on this site, so it cannot send a code."

const codeGone = "This code no longer works. Ask for a new one."

func (s *site) codePage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "reset-code", view{Title: "Type the code"})
}

func (s *site) checkCode(w http.ResponseWriter, r *http.Request) {
	if failure := s.useCode(cookie(r, resetCookie), r.PostFormValue("code")); failure != "" {
		s.render(w, r, http.StatusUnprocessableEntity, "reset-code", view{Title: "Type the code", Error: failure})
		return
	}
	http.Redirect(w, r, "/reset/password", http.StatusSeeOther)
}

func (s *site) useCode(id, code string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	request := s.resets[id]
	if request == nil || request.code == "" || s.now().After(request.expires) {
		return codeGone
	}
	if subtle.ConstantTimeCompare([]byte(request.code), []byte(code)) != 1 {
		if request.guesses--; request.guesses == 0 {
			delete(s.resets, id)
			return "Wrong code, too many times. Ask for a new one."
		}
		return "Wrong code."
	}
	request.code, request.proven = "", true
	request.expires = s.now().Add(codeLife)
	return ""
}

// provenReset needs the lock.
func (s *site) provenReset(r *http.Request) *reset {
	request := s.resets[cookie(r, resetCookie)]
	if request == nil || !request.proven || s.now().After(request.expires) {
		return nil
	}
	return request
}

func (s *site) newPasswordPage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	request := s.provenReset(r)
	v := view{Title: "Choose a new password"}
	if request != nil {
		v.Email, v.Rule = request.email, ruleByID(s.accounts.accounts[request.email].Rule)
	}
	s.mu.Unlock()
	if request == nil {
		http.Redirect(w, r, "/reset", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "reset-password", v)
}

func (s *site) setNewPassword(w http.ResponseWriter, r *http.Request) {
	v := view{Title: "Choose a new password"}
	s.mu.Lock()
	request := s.provenReset(r)
	if request != nil {
		v.Email, v.Rule = request.email, ruleByID(s.accounts.accounts[request.email].Rule)
		password := r.PostFormValue("password")
		if v.Error = v.Rule.check(password); v.Error == "" {
			if err := s.accounts.put(request.email, s.accounts.accounts[request.email].withPassword(v.Rule.ID, password)); err != nil {
				v.Error = s.notSaved(err)
			}
		}
		if v.Error == "" {
			delete(s.resets, cookie(r, resetCookie))
			s.signOutEverywhere(request.email) // whoever was signed in with the old password is out
		}
	}
	s.mu.Unlock()
	switch {
	case request == nil:
		s.render(w, r, http.StatusUnprocessableEntity, "reset", view{Title: "Reset password", Error: codeGone})
	case v.Error != "":
		s.render(w, r, http.StatusUnprocessableEntity, "reset-password", v)
	default:
		clearCookie(w, resetCookie)
		http.Redirect(w, r, "/sign-in?changed", http.StatusSeeOther)
	}
}

func cookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func setCookie(w http.ResponseWriter, name, value string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}
