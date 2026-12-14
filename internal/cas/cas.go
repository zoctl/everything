// Package cas is the local cache: blobs by SHA-256 under cas/, read-only,
// and action results by action digest under ac/. A server's store also
// holds blobs by SHA-384 and SHA-512, which other clients name them by. Writes go through tmp/
// and a rename, so concurrent builds sharing one cache see whole files.
package cas

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
)

// A Store is a cache directory.
type Store struct {
	dir string
}

// Open opens the cache in dir, making it if needed.
func Open(dir string) (*Store, error) {
	if err := gc.Tag(dir); err != nil {
		return nil, err
	}
	for _, sub := range []string{"cas", "ac", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir}, nil
}

// Dir returns the cache's directory.
func (s *Store) Dir() string { return s.dir }

// path is where the blob or result d names is. A digest from outside
// that isn't a hash names a file that's never there, not one somewhere
// else.
func (s *Store) path(kind string, d reapi.Digest) string {
	if !ValidHash(d.Hash) {
		return filepath.Join(s.dir, kind, "invalid", "none")
	}
	return filepath.Join(s.dir, kind, d.Hash[:2], d.Hash)
}

// Has reports whether the blob d is in the store, and marks it used.
func (s *Store) Has(d reapi.Digest) bool {
	p := s.path("cas", d)
	fi, err := os.Stat(p)
	if err != nil || fi.Size() != d.Size {
		return false
	}
	gc.Touch(p, fi)
	return true
}

// Put stores b.
func (s *Store) Put(b []byte) (reapi.Digest, error) {
	d := reapi.DigestOf(b)
	if s.Has(d) {
		return d, nil
	}
	return d, s.write(s.path("cas", d), 0o444, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// Read returns the blob d.
func (s *Store) Read(d reapi.Digest) ([]byte, error) {
	if d.IsZero() {
		return nil, nil
	}
	return os.ReadFile(s.path("cas", d))
}

// PutFile stores the file at src and returns its digest: the digest of
// what got stored, should the file change while it's read.
func (s *Store) PutFile(src string) (reapi.Digest, error) {
	d, err := hashFile(src)
	if err != nil || s.Has(d) {
		return d, err
	}
	f, err := os.Open(src)
	if err != nil {
		return reapi.Digest{}, err
	}
	defer f.Close()
	tmp, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "blob")
	if err != nil {
		return reapi.Digest{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), f)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return reapi.Digest{}, err
	}
	d = reapi.Digest{Hash: hex.EncodeToString(h.Sum(nil)), Size: n}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return reapi.Digest{}, err
	}
	return d, s.place(tmp.Name(), s.path("cas", d))
}

func hashFile(name string) (reapi.Digest, error) {
	f, err := os.Open(name)
	if err != nil {
		return reapi.Digest{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return reapi.Digest{}, err
	}
	return reapi.Digest{Hash: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// write makes the file dst from fill, through a temporary file.
func (s *Store) write(dst string, mode os.FileMode, fill func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "blob")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = fill(tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), mode)
	}
	if err != nil {
		return err
	}
	return s.place(tmp.Name(), dst)
}

func (s *Store) place(tmp, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// Link puts the blob d at dst, which mustn't exist yet, read-only and
// executable or not: a hard link into the store when it can be, on
// macOS a clone, and a copy otherwise.
func (s *Store) Link(d reapi.Digest, dst string, executable bool) error {
	src := s.path("cas", d)
	mode := os.FileMode(0o444)
	if executable {
		// Hard links share their mode, so executables have their own copy.
		src += ".x"
		mode = 0o555
		if fi, err := os.Stat(src); err == nil {
			gc.Touch(src, fi)
		} else {
			if err := s.write(src, mode, func(w io.Writer) error { return copyFrom(w, s.path("cas", d)) }); err != nil {
				return err
			}
		}
	}
	if err := link(src, dst); err == nil {
		return nil
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	err = copyFrom(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func copyFrom(w io.Writer, name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// Action returns the cached result of the action whose digest is key,
// nil when there's none.
func (s *Store) Action(key reapi.Digest) (*reapi.ActionResult, error) {
	b, err := s.ActionBytes(key)
	if b == nil || err != nil {
		return nil, err
	}
	r, err := reapi.UnmarshalActionResult(b)
	if err != nil {
		return nil, fmt.Errorf("action cache %s: %w", key, err)
	}
	return r, nil
}

// ActionBytes returns the cached result of the action whose digest is
// key as it was stored, nil when there's none, and marks it used.
func (s *Store) ActionBytes(key reapi.Digest) ([]byte, error) {
	p := s.path("ac", key)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gc.Touch(p, nil)
	if b == nil {
		b = []byte{}
	}
	return b, nil
}

// PutAction caches r as the result of the action whose digest is key.
func (s *Store) PutAction(key reapi.Digest, r *reapi.ActionResult) error {
	return s.PutActionBytes(key, r.Marshal())
}

// PutActionBytes caches b, an encoded ActionResult, as the result of
// the action whose digest is key: every field of it, known here or not.
func (s *Store) PutActionBytes(key reapi.Digest, b []byte) error {
	if !ValidHash(key.Hash) {
		return fmt.Errorf("%q isn't an action's digest", key.Hash)
	}
	return s.write(s.path("ac", key), 0o644, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// Open opens the blob d for reading, and marks it used.
func (s *Store) Open(d reapi.Digest) (*os.File, error) {
	if !s.Has(d) {
		return nil, fmt.Errorf("blob %s: %w", d, os.ErrNotExist)
	}
	return os.Open(s.path("cas", d))
}

// ErrDigest is a blob that isn't what its digest says.
var ErrDigest = errors.New("the blob doesn't match its digest")

// PutReader stores what r holds as the blob want, which it has to be by
// the function want's hash is of: ErrDigest otherwise, and nothing is
// stored.
func (s *Store) PutReader(r io.Reader, want reapi.Digest) error {
	tmp, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "blob")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := NewHash(want.Hash)
	if h == nil {
		return fmt.Errorf("%w: %q isn't a hash", ErrDigest, want.Hash)
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := (reapi.Digest{Hash: hex.EncodeToString(h.Sum(nil)), Size: n}); got != want {
		return fmt.Errorf("%w: it's %s, not %s", ErrDigest, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o444); err != nil {
		return err
	}
	return s.place(tmp.Name(), s.path("cas", want))
}

// Sized returns the digest of the blob whose hash is hash, when the
// store has it.
func (s *Store) Sized(hash string) (reapi.Digest, bool) {
	if !ValidHash(hash) {
		return reapi.Digest{}, false
	}
	d := reapi.Digest{Hash: hash}
	fi, err := os.Stat(s.path("cas", d))
	if err != nil {
		return d, false
	}
	d.Size = fi.Size()
	return d, true
}

// ValidHash reports whether hash is a SHA-256, SHA-384 or SHA-512 in
// lower-case hex, which is what a digest from outside has to be before
// it names a file here. They differ in length, so one never names
// another's file.
func ValidHash(hash string) bool {
	switch len(hash) {
	case sha256.Size * 2, sha512.Size384 * 2, sha512.Size * 2:
	default:
		return false
	}
	for i := 0; i < len(hash); i++ {
		if c := hash[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NewHash returns the function like is a hash of, by its length: nil
// when it's none of them.
func NewHash(like string) hash.Hash {
	switch len(like) {
	case sha256.Size * 2:
		return sha256.New()
	case sha512.Size384 * 2:
		return sha512.New384()
	case sha512.Size * 2:
		return sha512.New()
	}
	return nil
}

// Empty reports whether d is the digest of nothing, which needs no file.
func Empty(d reapi.Digest) bool {
	h := NewHash(d.Hash)
	return d.Size == 0 && h != nil && hex.EncodeToString(h.Sum(nil)) == d.Hash
}
