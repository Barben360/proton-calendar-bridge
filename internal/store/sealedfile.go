package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Barben360/proton-calendar-bridge/internal/acl"
	"github.com/Barben360/proton-calendar-bridge/internal/atomicfile"
	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// sealedFile is a JSON value of type T sealed in a file, under its own lock.
// It is what answers.sealed, aliases.sealed, invites.sealed and trusted.sealed
// share: the envelope, its version, the sealing, the lock and the rules on
// failure. aad is the prefix of the additional data the sealer authenticates
// (the sealer's name follows), so that one file cannot be passed for another.
type sealedFile[T any] struct {
	path, lock, aad string
	version         int
	sealer          seal.Sealer
}

func (f sealedFile[T]) aadFor(sealer string) []byte { return []byte(f.aad + sealer) }

// load returns the value; a missing file is the zero T. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return a zero value for a
// file it cannot read.
func (f sealedFile[T]) load() (T, error) {
	var zero T
	raw, err := atomicfile.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, fmt.Errorf("%s: not a sealed store: %w", f.path, seal.ErrCorrupt)
	}
	switch {
	case env.Version > f.version:
		return zero, &UnsupportedError{Newer: true, Path: f.path}
	case env.Version < f.version:
		return zero, fmt.Errorf("%s: envelope version %d: %w", f.path, env.Version, seal.ErrCorrupt)
	case env.Sealer != f.sealer.Name():
		return zero, &UnsupportedError{Sealer: env.Sealer, Path: f.path}
	}
	plain, err := f.sealer.Open(env.Data, f.aadFor(env.Sealer))
	if err != nil {
		return zero, err
	}
	var v T
	if err := json.Unmarshal(plain, &v); err != nil { // never echo it: it may quote the plaintext
		return zero, fmt.Errorf("%s: %w", f.path, seal.ErrCorrupt)
	}
	return v, nil
}

// update runs fn on the value under the lock and saves the result; if empty
// says the result is, the file is removed instead. If the file cannot be
// opened, or fn fails, nothing is written.
func (f sealedFile[T]) update(ctx context.Context, fn func(*T) error, empty func(T) bool) error {
	if err := acl.MkdirAll(filepath.Dir(f.path)); err != nil {
		return err
	}
	unlock, err := filelock.Lock(ctx, f.lock)
	if err != nil {
		return err
	}
	defer unlock()
	v, err := f.load()
	if err != nil {
		return err
	}
	if err := fn(&v); err != nil {
		return err
	}
	if empty(v) {
		return f.remove()
	}
	plain, err := json.Marshal(v)
	if err != nil {
		return err
	}
	name := f.sealer.Name()
	sealed, err := f.sealer.Seal(plain, f.aadFor(name))
	clear(plain)
	if err != nil {
		return err
	}
	out, err := json.Marshal(envelope{Version: f.version, Sealer: name, Data: sealed})
	if err != nil {
		return err
	}
	return atomicfile.Write(f.path, out)
}

// wipe removes the file under the lock (a logout); a missing file is not an
// error.
func (f sealedFile[T]) wipe(ctx context.Context) error {
	if err := acl.MkdirAll(filepath.Dir(f.path)); err != nil {
		return err
	}
	unlock, err := filelock.Lock(ctx, f.lock)
	if err != nil {
		return err
	}
	defer unlock()
	return f.remove()
}

func (f sealedFile[T]) remove() error {
	err := os.Remove(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		syncDir(filepath.Dir(f.path))
	}
	return err
}
