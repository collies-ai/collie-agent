package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/collies-ai/collie-agent/internal/config"
	"github.com/ebitengine/purego"
)

const nativeName = Keychain

func openNative(profileID string, _ config.Profile) backend {
	home, _ := os.UserHomeDir()
	return keychain{path: filepath.Join(home, "Library", "Keychains", "login.keychain-db"), profile: profileID}
}

// keychain is the person's login keychain. Always that file, whatever keychain is the default one now: in another one the
// passwords would seem to be gone. An item's access list has the program that made it, by its signature, so a build with
// another signature cannot read it; a signed release reads the ones of the release before it.
//
// These functions are the ones for a keychain in a file, deprecated and still what a program with no app bundle has. They
// are called without cgo.
type keychain struct{ path, profile string }

const keychainService = "poimo-agent"

// What the functions answer: a locked keychain and an item of another build
// answer the same code, so the keychain's own status is read before each call.
const (
	secOK                           = 0
	secNoSuchKeychain               = -25294
	secAuthFailed                   = -25293
	secItemNotFound                 = -25300
	secInteractionNotAllowed        = -25308
	secInteractionRequired          = -25315
	keychainUnlocked                = 1 // a bit of the status
	keychainLabel            uint32 = 'l'<<24 | 'a'<<16 | 'b'<<8 | 'l'
)

type attribute struct {
	tag    uint32
	length uint32
	data   unsafe.Pointer
}

type attributes struct {
	count uint32
	list  *attribute
}

var security struct {
	open        func(path string, keychain *uintptr) int32
	status      func(keychain uintptr, status *uint32) int32
	interaction func(allowed bool) int32
	find        func(keychain uintptr, serviceLen uint32, service string, accountLen uint32, account string, length *uint32, data *unsafe.Pointer, item *uintptr) int32
	add         func(keychain uintptr, serviceLen uint32, service string, accountLen uint32, account string, length uint32, data unsafe.Pointer, item *uintptr) int32
	modify      func(item uintptr, attributes *attributes, length uint32, data unsafe.Pointer) int32
	del         func(item uintptr) int32
	free        func(attributes *attributes, data unsafe.Pointer) int32
	release     func(ref uintptr)
}

// loadSecurity finds the functions and turns off every dialog for this process.
var loadSecurity = sync.OnceValue(func() (err error) {
	defer func() {
		if recover() != nil { // RegisterLibFunc does when a function is gone
			err = problem{ErrUnavailable, "This macOS no longer has the keychain functions poimo-agent uses."}
		}
	}()
	lib, err := purego.Dlopen("/System/Library/Frameworks/Security.framework/Security", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return problem{ErrUnavailable, "The keychain functions of macOS could not be loaded."}
	}
	core, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return problem{ErrUnavailable, "The keychain functions of macOS could not be loaded."}
	}
	for name, f := range map[string]any{
		"SecKeychainOpen": &security.open, "SecKeychainGetStatus": &security.status, "SecKeychainSetUserInteractionAllowed": &security.interaction,
		"SecKeychainFindGenericPassword": &security.find, "SecKeychainAddGenericPassword": &security.add,
		"SecKeychainItemModifyAttributesAndData": &security.modify, "SecKeychainItemDelete": &security.del, "SecKeychainItemFreeContent": &security.free,
	} {
		purego.RegisterLibFunc(f, lib, name)
	}
	purego.RegisterLibFunc(&security.release, core, "CFRelease")
	if code := security.interaction(false); code != secOK {
		return problem{ErrUnavailable, "macOS would ask in a dialog for the keychain, and nobody may be there to answer."}
	}
	return nil
})

// opened is the keychain, unlocked. close it.
func (k keychain) opened() (ref uintptr, close func(), err error) {
	if err := loadSecurity(); err != nil {
		return 0, nil, err
	}
	// A process goes on with a keychain it had open after its file is gone.
	if _, err := os.Stat(k.path); errors.Is(err, os.ErrNotExist) {
		return 0, nil, k.problem(secNoSuchKeychain)
	}
	if code := security.open(k.path, &ref); code != secOK {
		return 0, nil, k.problem(code)
	}
	close = func() { security.release(ref) }
	if err := k.status(ref); err != nil {
		close()
		return 0, nil, err
	}
	return ref, close, nil
}

func (k keychain) status(ref uintptr) error {
	var bits uint32
	switch code := security.status(ref, &bits); {
	case code != secOK:
		return k.problem(code)
	case bits&keychainUnlocked == 0:
		return k.problem(secInteractionNotAllowed)
	}
	return nil
}

func (k keychain) problem(code int32) error {
	switch code {
	case secOK:
		return nil
	case secItemNotFound:
		return ErrNotFound
	case secAuthFailed:
		return problem{ErrDenied, "This build of poimo-agent cannot read passwords saved by another build. Install the signed release, or forget the password with qa remove and save it again."}
	case secInteractionNotAllowed, secInteractionRequired:
		return problem{ErrLocked, "The keychain is locked, so saved passwords cannot be read. Unlock it and try again. Nothing was changed."}
	case secNoSuchKeychain:
		return problem{ErrUnavailable, fmt.Sprintf("Passwords are kept in the login keychain, and there is none in %s.", k.path)}
	}
	return problem{ErrUnavailable, fmt.Sprintf("The keychain answered an error poimo-agent does not know (%d). Nothing was changed.", code)}
}

// after is the error of a call that was made with the keychain unlocked: it may have been locked since.
func (k keychain) after(ref uintptr, code int32) error {
	if code == secAuthFailed || code == secItemNotFound {
		if err := k.status(ref); err != nil {
			return err
		}
	}
	return k.problem(code)
}

func (k keychain) account(id string) string { return k.profile + "/" + id }

// item finds an item, without its value: that works for one this build cannot read too.
func (k keychain) item(ref uintptr, id string) (item uintptr, err error) {
	account := k.account(id)
	code := security.find(ref, uint32(len(keychainService)), keychainService, uint32(len(account)), account, nil, nil, &item)
	return item, k.after(ref, code)
}

func (k keychain) check(context.Context) error {
	_, close, err := k.opened()
	if err == nil {
		close()
	}
	return err
}

func (k keychain) read(_ context.Context, id string) ([]byte, error) {
	ref, close, err := k.opened()
	if err != nil {
		return nil, err
	}
	defer close()
	var length uint32
	var data unsafe.Pointer
	account := k.account(id)
	code := security.find(ref, uint32(len(keychainService)), keychainService, uint32(len(account)), account, &length, &data, nil)
	if err := k.after(ref, code); err != nil {
		return nil, err
	}
	defer security.free(nil, data)
	return append([]byte(nil), unsafe.Slice((*byte)(data), length)...), nil
}

func (k keychain) write(_ context.Context, id, label string, value []byte) error {
	ref, close, err := k.opened()
	if err != nil {
		return err
	}
	defer close()
	item, err := k.item(ref, id)
	if errors.Is(err, ErrNotFound) {
		account := k.account(id)
		code := security.add(ref, uint32(len(keychainService)), keychainService, uint32(len(account)), account, uint32(len(value)), unsafe.Pointer(&value[0]), &item)
		if err := k.after(ref, code); err != nil {
			return err
		}
		defer security.release(item)
		// The name Keychain Access shows. Without it the item works the same.
		text := []byte(label)
		security.modify(item, &attributes{1, &attribute{keychainLabel, uint32(len(text)), unsafe.Pointer(&text[0])}}, 0, nil)
		return nil
	}
	if err != nil {
		return err
	}
	defer security.release(item)
	return k.after(ref, security.modify(item, nil, uint32(len(value)), unsafe.Pointer(&value[0])))
}

func (k keychain) remove(_ context.Context, id string) error {
	ref, close, err := k.opened()
	if err != nil {
		return err
	}
	defer close()
	item, err := k.item(ref, id)
	if err != nil {
		return err
	}
	defer security.release(item)
	return k.after(ref, security.del(item))
}
