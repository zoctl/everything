package auth

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func cert(name string) *x509.Certificate {
	return &x509.Certificate{Subject: pkix.Name{CommonName: name}}
}

func TestParse(t *testing.T) {
	a, b := NewToken(), NewToken()
	if len(a) != 64 || a == b {
		t.Fatalf("tokens %q and %q", a, b)
	}
	file := strings.Join([]string{
		"# who may call",
		"",
		Line("alice", []Role{Write}, a) + "  # her laptop",
		Line("alice", []Role{Write}, b),
		"laptop  worker,write  cert",
	}, "\n")
	users, err := Parse(strings.NewReader(file))
	if err != nil || len(users) != 3 {
		t.Fatalf("Parse = %+v, %v", users, err)
	}
	if u := users[2]; u.Name != "laptop" || !u.cert || !u.May(Work) || !u.May(Write) || !u.May(Read) {
		t.Errorf("laptop = %+v", u)
	}
	if u := users[0]; u.Name != "alice" || u.cert || u.May(Work) || !u.May(Write) || u.String() != "alice" {
		t.Errorf("alice = %+v", u)
	}
	for line, want := range map[string]string{
		"alice write":               "want a name",
		"alice admin cert":          `"admin" isn't a role`,
		"alice write, cert":         `"" isn't a role`,
		"alice write " + a:          "a token itself doesn't go here",
		"alice write sha256:abcd":   "64 hex digits",
		"a write cert\na read cert": "a has a cert line already",
		Line("a", nil, a):           "want a name",
		Line("a", []Role{Read}, a) + "\n" + Line("b", []Role{Read}, a): "b has the token a has",
	} {
		if _, err := Parse(strings.NewReader(line)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", line, err, want)
		}
	}
	if roles, err := ParseRoles("worker,read,write"); err != nil || joinRoles(roles) != "read,worker,write" {
		t.Errorf("ParseRoles = %v, %v", roles, err)
	}
}

func TestPolicy(t *testing.T) {
	alice, ci := NewToken(), NewToken()
	file := filepath.Join(t.TempDir(), "users")
	lines := Line("alice", []Role{Write}, alice) + "\n" + Line("ci", []Role{Read}, ci) + "\nbuild1 worker cert\n"
	if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := Load(file)
	if err != nil || users.Len() != 3 {
		t.Fatalf("Load = %v, %v", users, err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a file that isn't there loaded")
	}
	var open *Policy
	if !open.Open() || !(&Policy{}).Open() || (&Policy{Certs: true}).Open() {
		t.Error("Open is wrong about what asks for nothing")
	}
	for _, tt := range []struct {
		name   string
		policy *Policy
		token  string
		cert   *x509.Certificate
		want   string // the user's name, or what the error says
		roles  string // what it may do, of write and worker
	}{
		{"nothing asked", &Policy{}, "", nil, "", "write worker"},
		{"nothing asked, nil", nil, "anything", nil, "", "write worker"},
		{"the token", &Policy{Token: "s3cret"}, "s3cret", nil, "", "write worker"},
		{"another token", &Policy{Token: "s3cret"}, "s3cre", nil, "error: wants a token", ""},
		{"no token", &Policy{Token: "s3cret"}, "", nil, "error: wants a token", ""},
		{"a user", &Policy{Users: users}, alice, nil, "alice", "write"},
		{"a reader", &Policy{Users: users}, ci, nil, "ci", ""},
		{"a stranger", &Policy{Users: users}, NewToken(), nil, "error: wants a token", ""},
		{"nobody", &Policy{Users: users}, "", nil, "error: wants a token", ""},
		{"a user's hash isn't a token", &Policy{Users: users}, strings.Fields(lines)[2], nil, "error: wants a token", ""},
		{"users and the token", &Policy{Users: users, Token: "s3cret"}, "s3cret", nil, "", "write worker"},
		{"a certificate is enough", &Policy{Certs: true}, "", cert("anyone"), "anyone", "write worker"},
		{"no certificate", &Policy{Certs: true}, "", nil, "error: wants a client certificate", ""},
		{"a certificate and the token", &Policy{Certs: true, Token: "s3cret"}, "s3cret", cert("x"), "", "write worker"},
		{"a certificate without the token", &Policy{Certs: true, Token: "s3cret"}, "", cert("x"), "error: wants a token", ""},
		{"the token without a certificate", &Policy{Certs: true, Token: "s3cret"}, "s3cret", nil, "error: wants a client certificate", ""},
		{"a cert user", &Policy{Certs: true, Users: users}, "", cert("build1"), "build1", "worker"},
		{"a cert user's name as a token", &Policy{Users: users}, "build1", nil, "error: wants a token", ""},
		{"a certificate that's nobody's", &Policy{Certs: true, Users: users}, "", cert("alice"), `error: the certificate is "alice"'s`, ""},
		{"a certificate and a user's token", &Policy{Certs: true, Users: users}, alice, cert("whoever"), "alice", "write"},
	} {
		u, err := tt.policy.User(tt.token, tt.cert)
		if want, bad := strings.CutPrefix(tt.want, "error: "); bad {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %+v, %v; want an error with %q", tt.name, u, err, want)
			}
			continue
		}
		var roles []string
		for _, r := range []Role{Write, Work} {
			if u.May(r) {
				roles = append(roles, string(r))
			}
		}
		if err != nil || u.Name != tt.want || strings.Join(roles, " ") != tt.roles || !u.May(Read) {
			t.Errorf("%s: %+v, %v; want %q with %q", tt.name, u, err, tt.want, tt.roles)
		}
	}
	if u := From(context.Background()); !u.May(Work) || u.String() != "the shared token" {
		t.Errorf("a context without a user = %+v", u)
	}
	if u := From(With(context.Background(), User{Name: "ci"})); u.Name != "ci" || u.May(Write) {
		t.Errorf("a context with a user = %+v", u)
	}
}

// TestReload takes a user out of the file, puts another in, and breaks
// it: the server follows the first two and keeps what it had on the
// third.
func TestReload(t *testing.T) {
	alice, bob := NewToken(), NewToken()
	file := filepath.Join(t.TempDir(), "users")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(Line("alice", []Role{Write}, alice) + "\n")
	users, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var said []string
	users.Log = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		said = append(said, format)
	}
	p := &Policy{Users: users}
	// again makes the next call look at the file, without the wait.
	again := func() {
		users.mu.Lock()
		users.checked = time.Time{}
		users.mu.Unlock()
	}
	if _, err := p.User(alice, nil); err != nil {
		t.Fatal(err)
	}
	write(Line("bob", []Role{Read}, bob) + "\n")
	if _, err := p.User(alice, nil); err != nil {
		t.Errorf("within the second the file isn't looked at: %v", err)
	}
	again()
	if _, err := p.User(alice, nil); err == nil {
		t.Error("alice is out of the file and still let in")
	}
	if u, err := p.User(bob, nil); err != nil || u.Name != "bob" {
		t.Errorf("bob, who's new = %+v, %v", u, err)
	}
	write("bob read sha256:nonsense\n")
	again()
	if u, err := p.User(bob, nil); err != nil || u.Name != "bob" {
		t.Errorf("bob, after the file broke = %+v, %v", u, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	again()
	if u, err := p.User(bob, nil); err != nil || u.Name != "bob" {
		t.Errorf("bob, after the file went = %+v, %v", u, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(said) != 3 || !strings.Contains(said[0], "read %s again") || !strings.Contains(said[1], "keeping") || !strings.Contains(said[2], "keeping") {
		t.Errorf("the log heard %q", said)
	}
}
