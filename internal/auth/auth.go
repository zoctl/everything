// Package auth decides who may call a server and what they may do
// there: one shared token, a file of users with a token or a
// certificate each, or both.
package auth

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// A Role is something a user may do.
type Role string

const (
	// Read is fetching blobs and results. Every user may.
	Read Role = "read"
	// Write is sending blobs, storing results and running actions:
	// what a build does.
	Write Role = "write"
	// Work is taking actions to run and sending back what they made:
	// what a worker does. It sees every build's inputs.
	Work Role = "worker"
)

// A User is who a call is from.
type User struct {
	// Name is for the log. The shared token's user has none.
	Name  string
	Roles []Role

	hash [sha256.Size]byte
	cert bool
}

// Everyone is the user of a server that asks for nothing, and of its
// shared token: every role.
var Everyone = User{Roles: []Role{Read, Write, Work}}

// May reports whether u has role. Anyone may read.
func (u User) May(role Role) bool {
	if role == Read {
		return true
	}
	for _, r := range u.Roles {
		if r == role {
			return true
		}
	}
	return false
}

// String is u for a log line or a message.
func (u User) String() string {
	if u.Name == "" {
		return "the shared token"
	}
	return u.Name
}

type key struct{}

// With returns ctx carrying u.
func With(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, key{}, u)
}

// From returns the user a call's context carries, Everyone when it
// carries none.
func From(ctx context.Context) User {
	if u, ok := ctx.Value(key{}).(User); ok {
		return u
	}
	return Everyone
}

// NewToken returns a token nobody can guess: 32 random bytes in hex.
func NewToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Line is the line of a users file that lets token in as name.
func Line(name string, roles []Role, token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%s %s sha256:%s", name, joinRoles(roles), hex.EncodeToString(sum[:]))
}

func joinRoles(roles []Role) string {
	s := make([]string, len(roles))
	for i, r := range roles {
		s[i] = string(r)
	}
	return strings.Join(s, ",")
}

// ParseRoles reads a comma separated list of roles.
func ParseRoles(s string) ([]Role, error) {
	var out []Role
	for _, f := range strings.Split(s, ",") {
		switch r := Role(f); r {
		case Read, Write, Work:
			out = append(out, r)
		default:
			return nil, fmt.Errorf("%q isn't a role: read, write and worker are", f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// Parse reads a users file: a line a user, of a name, its roles and
// what proves it's them, with # comments.
//
//	alice   write         sha256:<the SHA-256 of her token, in hex>
//	ci      read          sha256:...
//	worker1 worker        sha256:...
//	laptop  write,worker  cert
//
// A cert user is whoever connects with a certificate of that common
// name. A name may have more than one line, while a token changes.
func Parse(r io.Reader) ([]User, error) {
	var users []User
	hashes := map[[sha256.Size]byte]string{}
	certs := map[string]bool{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want a name, roles and sha256:<hex> or cert", n)
		}
		roles, err := ParseRoles(f[1])
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", n, err)
		}
		u := User{Name: f[0], Roles: roles}
		if f[2] == "cert" {
			if certs[u.Name] {
				return nil, fmt.Errorf("line %d: %s has a cert line already", n, u.Name)
			}
			certs[u.Name] = true
			u.cert = true
			users = append(users, u)
			continue
		}
		h, ok := strings.CutPrefix(f[2], "sha256:")
		sum, err := hex.DecodeString(h)
		if !ok || err != nil || len(sum) != sha256.Size {
			return nil, fmt.Errorf("line %d: %q isn't cert or sha256: and 64 hex digits; a token itself doesn't go here", n, f[2])
		}
		copy(u.hash[:], sum)
		if other, dup := hashes[u.hash]; dup {
			return nil, fmt.Errorf("line %d: %s has the token %s has", n, u.Name, other)
		}
		hashes[u.hash] = u.Name
		users = append(users, u)
	}
	return users, sc.Err()
}

// Users are a users file, read again when it changes.
type Users struct {
	// Log, when set, hears of a file that changed, for better or worse.
	Log func(format string, args ...any)

	file string
	mu   sync.Mutex
	// users are what the file held the last time it parsed.
	users   []User
	mod     time.Time
	size    int64
	checked time.Time
}

// Load reads a users file.
func Load(file string) (*Users, error) {
	u := &Users{file: file}
	if err := u.read(); err != nil {
		return nil, err
	}
	return u, nil
}

// Len is how many lines of users there are.
func (u *Users) Len() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.users)
}

func (u *Users) read() error {
	f, err := os.Open(u.file)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	u.mod, u.size = fi.ModTime(), fi.Size()
	users, err := Parse(f)
	if err != nil {
		return fmt.Errorf("%s: %w", u.file, err)
	}
	u.users = users
	return nil
}

// fresh reads the file again if it changed, looking once a second at
// most. One that stops parsing leaves the users as they were.
func (u *Users) fresh() {
	now := time.Now()
	if now.Sub(u.checked) < time.Second {
		return
	}
	u.checked = now
	fi, err := os.Stat(u.file)
	if err == nil && fi.ModTime().Equal(u.mod) && fi.Size() == u.size {
		return
	}
	if err == nil {
		err = u.read()
	}
	switch {
	case u.Log == nil:
	case err != nil:
		u.Log("users: %v; keeping the %d from before", err, len(u.users))
	default:
		u.Log("users: read %s again: %d", u.file, len(u.users))
	}
}

// find returns the user a token or, without one, a certificate proves.
func (u *Users) find(token string, cert *x509.Certificate) (User, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fresh()
	if token == "" {
		if cert == nil {
			return User{}, false
		}
		for _, x := range u.users {
			if x.cert && x.Name == cert.Subject.CommonName {
				return x, true
			}
		}
		return User{}, false
	}
	// Every line, however early one matches: how long this takes says
	// nothing of which.
	sum := sha256.Sum256([]byte(token))
	found := -1
	for i, x := range u.users {
		if !x.cert && subtle.ConstantTimeCompare(sum[:], x.hash[:]) == 1 {
			found = i
		}
	}
	if found < 0 {
		return User{}, false
	}
	return u.users[found], true
}

// A Policy is what a server asks of its callers. The zero Policy asks
// for nothing.
type Policy struct {
	// Token, when set, lets whoever brings it do everything.
	Token string
	// Users, when set, are let in by their own tokens or certificates,
	// each to what its roles allow.
	Users *Users
	// Certs says every connection has proved a certificate the server
	// trusts. Without a Token or Users, that's enough to do everything.
	Certs bool
}

// Open reports whether p asks for nothing.
func (p *Policy) Open() bool {
	return p == nil || (p.Token == "" && p.Users == nil && !p.Certs)
}

// ErrUnknown is a call that brought no token or certificate the policy
// knows.
var ErrUnknown = errors.New("the server wants a token, and the call brought none or another")

// User returns who a call is from, by the bearer token it brought and
// the certificate its connection proved, either of which may be
// missing.
func (p *Policy) User(token string, cert *x509.Certificate) (User, error) {
	if p.Open() {
		return Everyone, nil
	}
	if p.Certs && cert == nil {
		return User{}, errors.New("the server wants a client certificate, and the connection brought none")
	}
	if p.Token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(p.Token)) == 1 {
		return Everyone, nil
	}
	if p.Users != nil {
		if u, ok := p.Users.find(token, cert); ok {
			return u, nil
		}
		if token == "" && cert != nil {
			return User{}, fmt.Errorf("the certificate is %q's, who isn't a cert user of the server, and the call brought no token", cert.Subject.CommonName)
		}
		return User{}, ErrUnknown
	}
	if p.Token == "" && cert != nil {
		u := Everyone
		u.Name = cert.Subject.CommonName
		return u, nil
	}
	return User{}, ErrUnknown
}
