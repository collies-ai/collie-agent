package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/collies-ai/collie-agent/internal/config"
)

// fileBackend is one 0600 file with every value. Any program of the same user can read it.
type fileBackend struct{ path string }

type fileValues struct {
	Version int                        `json:"version"`
	Values  map[string]json.RawMessage `json:"values"`
}

func (f fileBackend) load() (fileValues, error) {
	b, err := os.ReadFile(f.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fileValues{Version: 1, Values: map[string]json.RawMessage{}}, nil
	case errors.Is(err, fs.ErrPermission):
		return fileValues{}, problem{ErrDenied, fmt.Sprintf("This user cannot read %s, which has the saved passwords.", f.path)}
	case err != nil:
		return fileValues{}, problem{ErrUnavailable, fmt.Sprintf("The file with the saved passwords cannot be read: %v.", err)}
	}
	var v fileValues
	if json.Unmarshal(b, &v) != nil || v.Version != 1 || v.Values == nil { // its error can quote a value
		return fileValues{}, problem{ErrUnavailable, fmt.Sprintf("%s is damaged or from a newer poimo-agent, so the saved passwords cannot be read. Nothing was changed.", f.path)}
	}
	return v, nil
}

func (f fileBackend) check(context.Context) error { _, err := f.load(); return err }

func (f fileBackend) read(_ context.Context, id string) ([]byte, error) {
	v, err := f.load()
	if err != nil {
		return nil, err
	}
	value, ok := v.Values[id]
	if !ok {
		return nil, ErrNotFound
	}
	return value, nil
}

func (f fileBackend) write(_ context.Context, id, _ string, value []byte) error {
	v, err := f.load()
	if err != nil {
		return err
	}
	v.Values[id] = value
	return config.WritePrivate(f.path, v)
}

func (f fileBackend) remove(_ context.Context, id string) error {
	v, err := f.load()
	if err != nil {
		return err
	}
	if _, ok := v.Values[id]; !ok {
		return ErrNotFound
	}
	delete(v.Values, id)
	return config.WritePrivate(f.path, v)
}
