package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path"
	"slices"
	"time"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/godbus/dbus/v5"
)

const nativeName = SecretService

func openNative(profileID string, _ config.Profile) backend {
	return secretService{address: busAddress(), profile: profileID}
}

// busAddress is the bus of the person's session: the one the environment names, or the one systemd has for the user, which
// a service and an ssh session share. dbus.ConnectSessionBus could start a bus of its own, with nothing on it.
func busAddress() string {
	if address := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); address != "" && address != "autolaunch:" {
		return address
	}
	socket := fmt.Sprintf("/run/user/%d/bus", os.Getuid())
	if _, err := os.Stat(socket); err != nil {
		return ""
	}
	return "unix:path=" + socket
}

// secretService is the Secret Service of a Linux desktop, as gnome-keyring has it. A dialog opens only when
// Prompt.Prompt is called, and nothing here calls it.
type secretService struct{ address, profile string }

const (
	secretsName    = "org.freedesktop.secrets"
	secretsPath    = "/org/freedesktop/secrets"
	secretsService = "org.freedesktop.Secret.Service."
	secretsItem    = "org.freedesktop.Secret.Item."
	noPath         = dbus.ObjectPath("/")
	// secretsLimit bounds each call.
	secretsLimit = 3 * time.Second
)

var (
	errServiceLocked = problem{ErrLocked, "The keyring is locked, so saved passwords cannot be read. Unlock it and try again. Nothing was changed."}
	errServiceNew    = problem{ErrUnavailable, "The keyring was never set up on this machine: it has no default collection."}
	errServiceGone   = problem{ErrUnavailable, "Passwords are kept in the Secret Service, which is not running."}
)

// session is a connection with the service, unlocked, and the key that hides the values on the bus.
type session struct {
	ctx    context.Context
	conn   *dbus.Conn
	path   dbus.ObjectPath
	key    []byte
	inside dbus.ObjectPath // the default collection
}

func (s *session) call(path dbus.ObjectPath, method string, args ...any) *dbus.Call {
	ctx, cancel := context.WithTimeout(s.ctx, secretsLimit)
	defer cancel()
	return s.conn.Object(secretsName, path).CallWithContext(ctx, method, 0, args...)
}

// serviceProblem is never ErrNotFound: an object that is not there can be the collection or the session too. See lost.
func serviceProblem(err error) error {
	var e dbus.Error
	if !errors.As(err, &e) {
		var p *dbus.Error
		if !errors.As(err, &p) {
			return problem{ErrUnavailable, "The Secret Service did not answer."}
		}
		e = *p
	}
	switch e.Name {
	case "org.freedesktop.Secret.Error.IsLocked":
		return errServiceLocked
	case "org.freedesktop.Secret.Error.NoSuchObject", "org.freedesktop.DBus.Error.UnknownObject":
		return problem{ErrUnavailable, "The Secret Service lost its keyring or what poimo-agent asked it for. Try again."}
	case "org.freedesktop.DBus.Error.AccessDenied":
		return problem{ErrDenied, "The Secret Service does not let poimo-agent read the saved passwords."}
	case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner":
		return errServiceGone
	}
	return problem{ErrUnavailable, "The Secret Service answered an error poimo-agent does not know (" + e.Name + ")."} // its message could have anything
}

// connect opens the bus and looks at the service. The default collection is looked at first: when the keyring is locked, a
// search can find nothing at all, as if there were no password.
func (q secretService) connect(ctx context.Context) (s *session, err error) {
	if q.address == "" {
		return nil, errNoService
	}
	dialing, cancel := context.WithTimeout(ctx, secretsLimit)
	defer cancel()
	type dialed struct {
		conn *dbus.Conn
		err  error
	}
	got := make(chan dialed, 1)
	go func() { conn, err := dbus.Connect(q.address); got <- dialed{conn, err} }()
	var conn *dbus.Conn
	select {
	case d := <-got:
		if conn = d.conn; d.err != nil {
			return nil, problem{ErrUnavailable, "The session's message bus (D-Bus), which the Secret Service is on, does not answer."}
		}
	case <-dialing.Done():
		go func() {
			if d := <-got; d.err == nil {
				d.conn.Close()
			}
		}()
		return nil, problem{ErrUnavailable, "The session's message bus (D-Bus), which the Secret Service is on, does not answer."}
	}
	s = &session{ctx: ctx, conn: conn}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()
	var owned bool
	if err := s.bus("NameHasOwner", secretsName).Store(&owned); err != nil {
		return nil, serviceProblem(err)
	}
	if !owned {
		var names []string
		if err := s.bus("ListActivatableNames").Store(&names); err != nil {
			return nil, serviceProblem(err)
		}
		if !slices.Contains(names, secretsName) {
			return nil, errNoService
		}
	}
	if err := s.call(secretsPath, secretsService+"ReadAlias", "default").Store(&s.inside); err != nil {
		return nil, serviceProblem(err)
	}
	if s.inside == noPath {
		return nil, errServiceNew
	}
	return s, s.unlocked()
}

func (s *session) bus(method string, args ...any) *dbus.Call {
	ctx, cancel := context.WithTimeout(s.ctx, secretsLimit)
	defer cancel()
	return s.conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus."+method, 0, args...)
}

func (s *session) unlocked() error {
	var locked dbus.Variant
	if err := s.call(s.inside, "org.freedesktop.DBus.Properties.Get", "org.freedesktop.Secret.Collection", "Locked").Store(&locked); err != nil {
		return serviceProblem(err)
	}
	if is, ok := locked.Value().(bool); !ok || is {
		return errServiceLocked
	}
	return nil
}

// The group of dh-ietf1024-sha256-aes128-cbc-pkcs7: the second one of RFC 2409. It keeps a value from whoever only listens
// on the bus.
var dhPrime, _ = new(big.Int).SetString("FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7EDEE386BFB5A899FA5AE9F24117C4B1FE649286651ECE65381FFFFFFFFFFFFFFFF", 16)

// open agrees on a key with the service.
func (s *session) open() error {
	private, err := rand.Int(rand.Reader, dhPrime)
	if err != nil {
		return err
	}
	public := new(big.Int).Exp(big.NewInt(2), private, dhPrime)
	var output dbus.Variant
	if err := s.call(secretsPath, secretsService+"OpenSession", "dh-ietf1024-sha256-aes128-cbc-pkcs7", dbus.MakeVariant(public.Bytes())).Store(&output, &s.path); err != nil {
		return serviceProblem(err)
	}
	theirs, ok := output.Value().([]byte)
	other := new(big.Int).SetBytes(theirs)
	if !ok || other.Cmp(big.NewInt(1)) <= 0 || other.Cmp(new(big.Int).Sub(dhPrime, big.NewInt(1))) >= 0 {
		return problem{ErrUnavailable, "The Secret Service does not encrypt what it sends, so it was not used."}
	}
	shared := new(big.Int).Exp(other, private, dhPrime).FillBytes(make([]byte, 128))
	s.key, err = hkdf.Key(sha256.New, shared, nil, "", 16)
	return err
}

// secret is a value as the service sends and takes it.
type secret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

func (s *session) hide(value []byte) (secret, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return secret{}, err
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return secret{}, err
	}
	padding := aes.BlockSize - len(value)%aes.BlockSize
	padded := append(slices.Clone(value), slices.Repeat([]byte{byte(padding)}, padding)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(padded, padded)
	return secret{s.path, iv, padded, "application/json"}, nil
}

func (s *session) show(v secret) ([]byte, error) {
	bad := problem{ErrUnavailable, "The Secret Service sent a value poimo-agent cannot read."}
	block, err := aes.NewCipher(s.key)
	if err != nil || len(v.Parameters) != aes.BlockSize || len(v.Value) == 0 || len(v.Value)%aes.BlockSize != 0 {
		return nil, bad
	}
	value := slices.Clone(v.Value)
	cipher.NewCBCDecrypter(block, v.Parameters).CryptBlocks(value, value)
	padding := int(value[len(value)-1])
	if padding == 0 || padding > aes.BlockSize {
		return nil, bad
	}
	return value[:len(value)-padding], nil
}

func (q secretService) attributes(id string) map[string]string {
	return map[string]string{"application": "poimo-agent", "profile": q.profile, "id": id}
}

// item finds an item. ErrNotFound: the keyring was unlocked before the search and after it.
func (q secretService) item(s *session, id string) (dbus.ObjectPath, error) {
	var open, locked []dbus.ObjectPath
	if err := s.call(secretsPath, secretsService+"SearchItems", q.attributes(id)).Store(&open, &locked); err != nil {
		return "", serviceProblem(err)
	}
	if len(open) > 0 {
		return open[0], nil
	}
	if len(locked) > 0 {
		return "", errServiceLocked
	}
	if err := s.unlocked(); err != nil {
		return "", err
	}
	return "", ErrNotFound
}

// lost is the error of a call on an item that was found. ErrNotFound: another search, in a keyring that is there and
// unlocked, no longer has it.
func (q secretService) lost(s *session, id string, err error) error {
	if _, again := q.item(s, id); errors.Is(again, ErrNotFound) {
		return again
	}
	return serviceProblem(err)
}

func (q secretService) check(ctx context.Context) error {
	s, err := q.connect(ctx)
	if err == nil {
		s.conn.Close()
	}
	return err
}

func (q secretService) read(ctx context.Context, id string) ([]byte, error) {
	s, err := q.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer s.conn.Close()
	item, err := q.item(s, id)
	if err != nil {
		return nil, err
	}
	if err := s.open(); err != nil {
		return nil, err
	}
	var v secret
	if err := s.call(item, secretsItem+"GetSecret", s.path).Store(&v); err != nil {
		return nil, q.lost(s, id, err)
	}
	return s.show(v)
}

func (q secretService) write(ctx context.Context, id, label string, value []byte) error {
	s, err := q.connect(ctx)
	if err != nil {
		return err
	}
	defer s.conn.Close()
	// Where it is already, if the person chose another default collection since.
	collection := s.inside
	switch item, err := q.item(s, id); {
	case err == nil:
		collection = dbus.ObjectPath(path.Dir(string(item)))
	case !errors.Is(err, ErrNotFound):
		return err
	}
	if err := s.open(); err != nil {
		return err
	}
	v, err := s.hide(value)
	if err != nil {
		return err
	}
	properties := map[string]dbus.Variant{
		secretsItem + "Label":      dbus.MakeVariant(label),
		secretsItem + "Attributes": dbus.MakeVariant(q.attributes(id)),
	}
	var item, prompt dbus.ObjectPath
	// With replace, the item of the same attributes gets the new value in one step.
	if err := s.call(collection, "org.freedesktop.Secret.Collection.CreateItem", properties, v, true).Store(&item, &prompt); err != nil {
		return serviceProblem(err)
	}
	if item == noPath {
		return errServiceLocked // it would ask the person
	}
	return nil
}

func (q secretService) remove(ctx context.Context, id string) error {
	s, err := q.connect(ctx)
	if err != nil {
		return err
	}
	defer s.conn.Close()
	item, err := q.item(s, id)
	if err != nil {
		return err
	}
	var prompt dbus.ObjectPath
	if err := s.call(item, secretsItem+"Delete").Store(&prompt); err != nil {
		return q.lost(s, id, err)
	}
	if prompt != noPath {
		return errServiceLocked
	}
	return nil
}
