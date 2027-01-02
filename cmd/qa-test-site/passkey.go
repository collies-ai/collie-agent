package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"time"
)

// The server side of passkeys (https://www.w3.org/TR/webauthn-3/), as strict as an app can be. It takes the one kind of
// key every authenticator makes, ES256, and asks for no attestation.

const (
	// The browser sends it as the domain the passkey belongs to. It has no port: the other site has the same one.
	rpID = "localhost"

	// How long the browser waits for an answer, except for autofill, which waits for as long as the page is open.
	promptWait = time.Minute
	// How long an answer is good for: autofill answers when the person gets to it.
	challengeLife = 10 * time.Minute

	browserCookie = "qa_test_site_browser"

	flagUserPresent = 1 << 0
	flagNewPasskey  = 1 << 6
)

// passkey is what the site keeps of one: nothing in it signs in.
type passkey struct {
	ID      []byte    `json:"id"`
	Key     []byte    `json:"public_key"` // the P-256 point, uncompressed
	Counter uint32    `json:"counter"`    // the last one it sent
	Created time.Time `json:"created"`
}

// ceremony is one request for a passkey. The browser signs its challenge, which works once.
type ceremony struct {
	kind    string // "webauthn.create" or "webauthn.get", as the browser writes it
	browser string // the cookie of the browser that asked
	email   string // empty: a sign-in that does not say whose
	handle  []byte // create only: the account's user handle
	signUp  bool   // create only: the account does not exist yet
	expires time.Time
}

// b64url is how WebAuthn's JSON writes bytes.
type b64url []byte

func (b b64url) MarshalText() ([]byte, error) {
	return []byte(base64.RawURLEncoding.EncodeToString(b)), nil
}

func (b *b64url) UnmarshalText(text []byte) (err error) {
	*b, err = base64.RawURLEncoding.DecodeString(string(text))
	return err
}

type credentialRef struct {
	Type string `json:"type"`
	ID   b64url `json:"id"`
}

func credentialRefs(passkeys []passkey) []credentialRef {
	refs := []credentialRef{}
	for _, p := range passkeys {
		refs = append(refs, credentialRef{Type: "public-key", ID: p.ID})
	}
	return refs
}

// credential is what the browser's PublicKeyCredential.toJSON returns, as far as the site reads it.
type credential struct {
	ID       b64url `json:"rawId"`
	Response struct {
		ClientData        b64url `json:"clientDataJSON"`
		AuthenticatorData b64url `json:"authenticatorData"`
		Signature         b64url `json:"signature"`  // get only
		UserHandle        b64url `json:"userHandle"` // get only, and optional
	} `json:"response"`
}

// refusal is a reason the page shows.
type refusal string

func (r refusal) Error() string { return string(r) }

// answerPasskey writes what the page's script reads: the result, or {"error": text}.
func (s *site) answerPasskey(w http.ResponseWriter, result any, err error) {
	status := http.StatusOK
	if err != nil {
		status = http.StatusUnprocessableEntity
		result = map[string]string{"error": err.Error()}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(result)
}

// startCeremony needs the lock. It returns the challenge.
func (s *site) startCeremony(w http.ResponseWriter, r *http.Request, c ceremony) b64url {
	c.browser = cookie(r, browserCookie)
	if c.browser == "" {
		c.browser = randomToken()
		setCookie(w, browserCookie, c.browser)
	}
	now := s.now()
	for challenge, old := range s.ceremonies {
		if now.After(old.expires) {
			delete(s.ceremonies, challenge)
		}
	}
	c.expires = now.Add(challengeLife)
	challenge := randomBytes(32)
	s.ceremonies[string(challenge)] = c
	return challenge
}

// passkeySignUp starts a sign-up with an email and a passkey. Nothing is saved until the passkey is there.
func (s *site) passkeySignUp(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	email, ok := normalizeAddress(r.PostFormValue("email"))
	if !ok {
		s.answerPasskey(w, nil, refusal("Write a plain email address."))
		return
	}
	if _, taken := s.accounts.accounts[email]; taken {
		s.answerPasskey(w, nil, errTaken)
		return
	}
	s.askForNewPasskey(w, r, ceremony{email: email, handle: randomBytes(16), signUp: true}, nil)
}

// addPasskey starts a new passkey for the account that is signed in.
func (s *site) addPasskey(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	email := s.sessions[cookie(r, sessionCookie)]
	if email == "" {
		s.answerPasskey(w, nil, errSignedOut)
		return
	}
	a := s.accounts.accounts[email]
	if len(a.UserHandle) == 0 { // before the browser gets it, so that two requests use the same one
		a.UserHandle = randomBytes(16)
		if err := s.accounts.put(email, a); err != nil {
			s.answerPasskey(w, nil, refusal(s.notSaved(err)))
			return
		}
	}
	s.askForNewPasskey(w, r, ceremony{email: email, handle: a.UserHandle}, a.Passkeys)
}

// askForNewPasskey needs the lock.
func (s *site) askForNewPasskey(w http.ResponseWriter, r *http.Request, c ceremony, existing []passkey) {
	c.kind = "webauthn.create"
	s.answerPasskey(w, map[string]any{
		"challenge":          s.startCeremony(w, r, c),
		"rp":                 map[string]string{"id": rpID, "name": "QA test site"},
		"user":               map[string]any{"id": b64url(c.handle), "name": c.email, "displayName": c.email},
		"pubKeyCredParams":   []map[string]any{{"type": "public-key", "alg": -7}},
		"excludeCredentials": credentialRefs(existing),
		// Kept in the authenticator, so that it can sign in without an email.
		"authenticatorSelection": map[string]any{"residentKey": "required", "requireResidentKey": true, "userVerification": "preferred"},
		"attestation":            "none",
		"timeout":                promptWait.Milliseconds(),
	}, nil)
}

// passkeySignIn starts a sign-in. Without an email, the browser offers any passkey it has for the site.
func (s *site) passkeySignIn(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := ceremony{kind: "webauthn.get"}
	allowed := []credentialRef{}
	if typed := r.PostFormValue("email"); typed != "" {
		email, _ := normalizeAddress(typed)
		a, found := s.accounts.accounts[email]
		if !found {
			s.answerPasskey(w, nil, refusal("There is no account with this email."))
			return
		}
		if len(a.Passkeys) == 0 {
			s.answerPasskey(w, nil, refusal("This account has no passkey. Sign in with its password and add one."))
			return
		}
		c.email, allowed = email, credentialRefs(a.Passkeys)
	}
	s.answerPasskey(w, map[string]any{
		"challenge":        s.startCeremony(w, r, c),
		"rpId":             rpID,
		"allowCredentials": allowed,
		"userVerification": "preferred",
		"timeout":          promptWait.Milliseconds(),
	}, nil)
}

var (
	errTaken     = refusal("There is already an account with this email. Sign in and add a passkey there, or delete the account.")
	errSignedOut = refusal("You are not signed in any more. Sign in and try again.")
)

// passkeyCreated finishes a sign-up or a new passkey of an account.
func (s *site) passkeyCreated(w http.ResponseWriter, r *http.Request) {
	s.finishPasskey(w, r, "webauthn.create", s.saveNewPasskey)
}

// passkeyUsed finishes a sign-in.
func (s *site) passkeyUsed(w http.ResponseWriter, r *http.Request) {
	s.finishPasskey(w, r, "webauthn.get", s.checkPasskey)
}

// finishPasskey checks what both kinds of answer share and lets finish, which returns whose account it is, do the rest.
// All of it is under the lock: two answers with one counter cannot both pass.
func (s *site) finishPasskey(w http.ResponseWriter, r *http.Request, kind string, finish func(*http.Request, ceremony, credential, authenticatorData) (string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	email, err := func() (string, error) {
		var answer credential
		if err := json.NewDecoder(r.Body).Decode(&answer); err != nil {
			return "", refusal("The site could not read the browser's answer.")
		}
		c, err := s.takeCeremony(r, kind, answer.Response.ClientData)
		if err != nil {
			return "", err
		}
		data, err := readAuthenticatorData(answer.Response.AuthenticatorData)
		if err != nil {
			return "", err
		}
		return finish(r, c, answer, data)
	}()
	if err == nil {
		s.startSession(w, r, email)
	}
	s.answerPasskey(w, map[string]string{"email": email}, err)
}

// takeCeremony finds the request an answer is for, and uses it up whatever comes next.
func (s *site) takeCeremony(r *http.Request, kind string, clientData []byte) (ceremony, error) {
	var client struct {
		Type        string `json:"type"`
		Challenge   b64url `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}
	if err := json.Unmarshal(clientData, &client); err != nil {
		return ceremony{}, refusal("The site could not read the browser's answer.")
	}
	c, known := s.ceremonies[string(client.Challenge)]
	delete(s.ceremonies, string(client.Challenge))
	switch {
	case !known || s.now().After(c.expires) || c.browser != cookie(r, browserCookie):
		return c, refusal("This challenge was already used, is too old or is not from this site. Load the page again.")
	case client.Type != kind || c.kind != kind:
		return c, refusal("This answer is for another kind of request.")
	case client.Origin != "http://"+s.appHost || client.CrossOrigin:
		return c, refusal("This passkey was used on another site.")
	}
	return c, nil
}

// authenticatorData is the part the authenticator wrote, which its signature covers.
type authenticatorData struct {
	flags   byte
	counter uint32
	rest    []byte
}

func readAuthenticatorData(raw []byte) (authenticatorData, error) {
	if len(raw) < 37 {
		return authenticatorData{}, refusal("The authenticator's answer is too short.")
	}
	data := authenticatorData{flags: raw[32], counter: binary.BigEndian.Uint32(raw[33:37]), rest: raw[37:]}
	if hash := sha256.Sum256([]byte(rpID)); !bytes.Equal(raw[:32], hash[:]) {
		return data, refusal("This passkey belongs to another site.")
	}
	if data.flags&flagUserPresent == 0 {
		return data, refusal("The authenticator did not check that a person is present.")
	}
	return data, nil
}

// newPasskey reads the id and the public key of a passkey just made: after the model's 16 bytes come the id's length,
// the id and the key. The key is CBOR in the one form CTAP2 allows, so its bytes are always in the same place.
func (data authenticatorData) newPasskey() (passkey, error) {
	bad := refusal("The authenticator's answer has no passkey this site can use: it takes only ES256.")
	if data.flags&flagNewPasskey == 0 || len(data.rest) < 18 {
		return passkey{}, bad
	}
	size, rest := int(binary.BigEndian.Uint16(data.rest[16:18])), data.rest[18:]
	if size == 0 || size > 1023 || len(rest) < size {
		return passkey{}, bad
	}
	id, key := rest[:size], rest[size:]
	point := []byte{4} // uncompressed
	for _, prefix := range []string{
		"\xa5\x01\x02\x03\x26\x20\x01\x21\x58\x20", // elliptic curve key, ES256, P-256, and x has 32 bytes
		"\x22\x58\x20", // y has 32 bytes
	} {
		after, ok := bytes.CutPrefix(key, []byte(prefix))
		if !ok || len(after) < 32 {
			return passkey{}, bad
		}
		point, key = append(point, after[:32]...), after[32:]
	}
	if _, err := publicKey(point); err != nil {
		return passkey{}, bad
	}
	return passkey{ID: bytes.Clone(id), Key: point, Counter: data.counter}, nil
}

func publicKey(point []byte) (*ecdsa.PublicKey, error) {
	if len(point) != 65 {
		return nil, errors.New("not a P-256 point")
	}
	key := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(point[1:33]),
		Y:     new(big.Int).SetBytes(point[33:]),
	}
	_, err := key.ECDH() // fails when the point is not on the curve
	return key, err
}

// saveNewPasskey needs the lock.
func (s *site) saveNewPasskey(r *http.Request, c ceremony, answer credential, data authenticatorData) (string, error) {
	p, err := data.newPasskey()
	if err != nil {
		return "", err
	}
	if !bytes.Equal(p.ID, answer.ID) {
		return "", refusal("The browser and the authenticator name different passkeys.")
	}
	if email, _ := s.findPasskey(p.ID); email != "" {
		return "", refusal("This passkey is already registered.")
	}
	a, found := s.accounts.accounts[c.email]
	if c.signUp {
		if found {
			return "", errTaken
		}
		a.UserHandle = c.handle
	} else if s.sessions[cookie(r, sessionCookie)] != c.email || !bytes.Equal(a.UserHandle, c.handle) {
		return "", errSignedOut // or the account was deleted, and made again, meanwhile
	}
	p.Created = s.now().UTC().Truncate(time.Second)
	a.Passkeys = append(slices.Clone(a.Passkeys), p)
	if err := s.accounts.put(c.email, a); err != nil {
		return "", refusal(s.notSaved(err))
	}
	return c.email, nil
}

// checkPasskey needs the lock.
func (s *site) checkPasskey(_ *http.Request, c ceremony, answer credential, data authenticatorData) (string, error) {
	email, i := s.findPasskey(answer.ID)
	if email == "" {
		return "", refusal("This site does not know this passkey. Its account may have been deleted.")
	}
	a := s.accounts.accounts[email]
	handle := answer.Response.UserHandle
	if c.email != "" && c.email != email || len(handle) > 0 && !bytes.Equal(handle, a.UserHandle) {
		return "", refusal("This passkey belongs to another account.")
	}
	if c.email == "" && len(handle) == 0 {
		return "", refusal("The passkey did not say whose it is.")
	}
	p := a.Passkeys[i]
	key, err := publicKey(p.Key)
	if err != nil {
		return "", refusal("The accounts file has a broken passkey for this account.")
	}
	clientHash := sha256.Sum256(answer.Response.ClientData)
	signed := sha256.Sum256(slices.Concat(answer.Response.AuthenticatorData, clientHash[:]))
	if !ecdsa.VerifyASN1(key, signed[:], answer.Response.Signature) {
		return "", refusal("The passkey's signature is wrong.")
	}
	// Stricter than the standard, which lets a passkey that never counts send 0 each time.
	if data.counter <= p.Counter {
		return "", refusal(fmt.Sprintf("The passkey's counter did not go up: it sent %d, and the last one was %d. It may be a copy.", data.counter, p.Counter))
	}
	a.Passkeys = slices.Clone(a.Passkeys)
	a.Passkeys[i].Counter = data.counter
	if err := s.accounts.put(email, a); err != nil {
		return "", refusal(s.notSaved(err))
	}
	return email, nil
}

// findPasskey needs the lock. The email is empty when no account has the passkey.
func (s *site) findPasskey(id []byte) (email string, index int) {
	for email, a := range s.accounts.accounts {
		if i := slices.IndexFunc(a.Passkeys, func(p passkey) bool { return bytes.Equal(p.ID, id) }); i >= 0 {
			return email, i
		}
	}
	return "", -1
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) // never fails since Go 1.24
	return b
}
