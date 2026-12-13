package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/build"
	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	exec "github.com/zoctl/everything/internal/run"
	"github.com/zoctl/everything/internal/server"
	"github.com/zoctl/everything/internal/worker"
)

var _ exec.Remote = (*remote.Client)(nil)

// defaultListen is where serve listens unless told otherwise: this
// machine only.
const defaultListen = "127.0.0.1:8980"

// remoteFlags are build's and test's flags for a remote server.
type remoteFlags struct {
	cache, exec *string
	upload      *bool
	fs          *flag.FlagSet
}

func addRemoteFlags(fs *flag.FlagSet) *remoteFlags {
	return &remoteFlags{
		fs:     fs,
		cache:  fs.String("remote-cache", "", "a Remote Execution API server to share results with, grpc://host:port or grpcs://host:port; off for none"),
		exec:   fs.String("remote-exec", "", "a server to run the actions on too; off for none"),
		upload: fs.Bool("remote-upload", true, "add what runs here to the remote cache"),
	}
}

// A remoteSetup is what a build uses of a remote server.
type remoteSetup struct {
	client   *remote.Client
	execute  bool
	noUpload bool
}

func (r *remoteSetup) close() {
	if r != nil && r.client != nil {
		r.client.Close()
	}
}

// readToken returns a token from a file, without the space around it.
func readToken(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", fmt.Errorf("%s holds no token", file)
	}
	return t, nil
}

// remoteToken is the token calls bring: what a flag's file holds, else
// $EVERYTHING_REMOTE_TOKEN, else what $EVERYTHING_REMOTE_TOKEN_FILE or,
// last, the remote block's file holds.
func remoteToken(flagFile, blockFile string) (string, error) {
	if flagFile != "" {
		return readToken(flagFile)
	}
	if t := os.Getenv("EVERYTHING_REMOTE_TOKEN"); t != "" {
		return t, nil
	}
	for _, f := range []string{os.Getenv("EVERYTHING_REMOTE_TOKEN_FILE"), blockFile} {
		if f != "" {
			return readToken(f)
		}
	}
	return "", nil
}

// clientFiles sets the files of o the environment names: the
// certificates to trust, and the certificate and key to bring.
func clientFiles(o *rpc.Options) {
	for _, v := range []struct {
		env string
		to  *string
	}{{"EVERYTHING_REMOTE_CA", &o.CA}, {"EVERYTHING_REMOTE_CERT", &o.Cert}, {"EVERYTHING_REMOTE_KEY", &o.Key}} {
		if s := os.Getenv(v.env); s != "" {
			*v.to = s
		}
	}
}

// pick is the first of a flag, an environment variable and the
// workspace's remote block that says anything; off says none.
func pick(flag, env, block string) string {
	for _, v := range []string{flag, os.Getenv(env)} {
		if v == "off" {
			return ""
		}
		if v != "" {
			return v
		}
	}
	return block
}

// remote connects to the server the flags, the environment or the
// workspace's remote block name, nil when they name none. A cache that
// isn't there is a warning and no remote; a server meant to run the
// actions has to be.
func (a *app) remote(ctx context.Context, w *build.Workspace, f *remoteFlags) (*remoteSetup, error) {
	block := w.Remote
	if block == nil {
		block = &build.Remote{}
	}
	cache := pick(*f.cache, "EVERYTHING_REMOTE_CACHE", block.Cache)
	target := pick(*f.exec, "EVERYTHING_REMOTE_EXEC", block.Exec)
	rs := &remoteSetup{execute: target != "", noUpload: block.NoUpload}
	switch {
	case target == "":
		target = cache
	case cache != "" && cache != target:
		return nil, fmt.Errorf("the remote cache is %s and the actions would run on %s: a server that runs actions is the cache too, so name one (-remote-exec off runs them here)", cache, target)
	}
	if target == "" {
		return nil, nil
	}
	f.fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "remote-upload" {
			rs.noUpload = !*f.upload
		}
	})
	opts := rpc.Options{CA: block.CA, Cert: block.Cert, Key: block.Key}
	clientFiles(&opts)
	var err error
	if opts.Token, err = remoteToken("", block.TokenFile); err != nil {
		return nil, fmt.Errorf("the remote server's token: %w", err)
	}
	client, err := remote.Dial(target, opts)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	caps, err := client.Capabilities(cctx)
	switch {
	case err != nil && rs.execute:
		client.Close()
		return nil, fmt.Errorf("the remote server %s: %w", target, err)
	case err != nil:
		client.Close()
		fmt.Fprintf(a.stderr, "everything: warning: the remote cache %s: %v; building without it\n", target, err)
		return nil, nil
	case rs.execute && !caps.Exec:
		client.Close()
		return nil, fmt.Errorf("the remote server %s is a cache that doesn't run actions: -remote-cache takes it", target)
	}
	if !caps.UpdateActions {
		rs.noUpload = true
	}
	rs.client = client
	return rs, nil
}

// serverDir is the directory a serve or a worker keeps its blobs in
// unless told otherwise: beside the build cache, not in it.
func serverDir(name string) (string, error) {
	d, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, name), nil
}

// limits are -size and -age, else the environment's for the cache, else
// its defaults: a server's directory is no workspace's.
func limits(size, age string) (int64, time.Duration, error) {
	max, err := cacheMax(nil)
	if size != "" {
		max, err = gc.ParseSize(size)
	}
	if err != nil {
		return 0, 0, err
	}
	maxAge, err := cacheMaxAge(nil)
	if age != "" {
		maxAge, err = gc.ParseAge(age)
	}
	return max, maxAge, err
}

// logger writes lines with the time in front, one at a time.
func (a *app) logger() func(format string, args ...any) {
	var mu sync.Mutex
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(a.stderr, time.Now().Format("2006-01-02 15:04:05 ")+format+"\n", args...)
	}
}

// loopback reports whether addr is only reachable from this machine.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *app) serve(args []string) int {
	fs := a.flags("serve", "[-listen addr] [-dir dir] [-token-file file] [-users file] [-tls-cert file -tls-key file [-tls-client-ca file]] [-open]", `Serves Bazel's Remote Execution API v2 over gRPC: a content addressable
store, an action cache, ByteStream, and an Execution service that hands
actions to the workers everything worker connects. everything build
-remote-cache or -remote-exec uses it.

Without workers it's a cache. It keeps what it's sent in -dir, trimmed
to -size and -age as everything gc trims a build's cache.

A server other machines can reach wants to know who's calling, and TLS
to keep it private. One token, from $EVERYTHING_REMOTE_TOKEN or
-token-file, lets whoever brings it do everything. -users is a file of
users with a token and roles each, which everything token adds to:
read for the cache, write to fill it and run actions, worker to run
them. -tls-client-ca has every connection bring a certificate, which
is enough alone or names a user of the file.`)
	listen := fs.String("listen", defaultListen, "the address to listen on")
	dirFlag := fs.String("dir", "", "where the blobs and results go (default the user cache directory's everything-server)")
	tokenFile := fs.String("token-file", "", "a file holding the token calls have to bring")
	usersFile := fs.String("users", "", "a file of users: a name, roles and sha256:<hex of the token's SHA-256> or cert a line")
	cert := fs.String("tls-cert", "", "a certificate's file, to serve TLS")
	key := fs.String("tls-key", "", "its key's file")
	clientCA := fs.String("tls-client-ca", "", "a file of PEM certificates: connections have to bring a certificate one of them signed")
	size := fs.String("size", "", "the store's size limit, like 50G (default $EVERYTHING_CACHE_SIZE, else 10G)")
	age := fs.String("age", "", "how long a blob stays unused, like 30d (default $EVERYTHING_CACHE_AGE, else 30d)")
	open := fs.Bool("open", false, "listen beyond this machine without a token")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) > 0 {
		fs.Usage()
		return 2
	}
	if (*cert == "") != (*key == "") {
		return a.fail(errors.New("-tls-cert and -tls-key go together"))
	}
	if *clientCA != "" && *cert == "" {
		return a.fail(errors.New("-tls-client-ca takes TLS: -tls-cert and -tls-key"))
	}
	token, err := remoteToken(*tokenFile, "")
	if err != nil {
		return a.fail(err)
	}
	logf := a.logger()
	policy := &auth.Policy{Token: token, Certs: *clientCA != ""}
	if *usersFile != "" {
		if policy.Users, err = auth.Load(abs(a.cwd, *usersFile)); err != nil {
			return a.fail(err)
		}
		policy.Users.Log = logf
	}
	if policy.Open() && !*open && !loopback(*listen) {
		return a.fail(fmt.Errorf("%s is reachable from other machines, and without a token anyone there can fill the cache and run commands on the workers: set $EVERYTHING_REMOTE_TOKEN, -token-file or -users, or pass -open", *listen))
	}
	max, maxAge, err := limits(*size, *age)
	if err != nil {
		return a.fail(err)
	}
	dir := *dirFlag
	if dir == "" {
		if dir, err = serverDir("everything-server"); err != nil {
			return a.fail(err)
		}
	}
	store, err := cas.Open(abs(a.cwd, dir))
	if err != nil {
		return a.fail(err)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return a.fail(err)
	}
	s := server.New(store, server.Options{Max: max, MaxAge: maxAge, Auth: policy, Log: logf})
	s.RPC().Log = logf
	if *clientCA != "" {
		s.RPC().ClientCA = abs(a.cwd, *clientCA)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.Run(ctx)
	scheme := "grpc"
	if *cert != "" {
		scheme = "grpcs"
	}
	var asks []string
	if token != "" {
		asks = append(asks, "a token")
	}
	if policy.Users != nil {
		asks = append(asks, fmt.Sprintf("%d users", policy.Users.Len()))
	}
	if policy.Certs {
		asks = append(asks, "client certificates")
	}
	with := "no token"
	if len(asks) > 0 {
		with = strings.Join(asks, ", ")
	}
	logf("serving %s://%s from %s with %s", scheme, l.Addr(), store.Dir(), with)
	if err := s.RPC().Serve(ctx, l, *cert, *key); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *app) worker(args []string) int {
	fs := a.flags("worker", "[-j n] [-name name] [-platform k=v,...] [-sandbox=false] [-system paths] [-user-temp] [-timeout d] [-dir dir] [-token-file file] [-ca file] [-cert file -key file] grpc://host:port", `Runs actions for an everything serve: it connects to the server, takes
the actions its platform fits, fetches their inputs and toolchains from
the server's store, runs each in a sandbox as a build here would, and
uploads what it made. It needs nothing installed but everything itself,
and reaches the server, not the other way round.

A worker says it has OSFamily and ISA for this machine, and whatever
-platform adds: an action asking for a property runs only on a worker
having it with that value. A system toolchain's actions run only when
-system gives the paths it names. The token is $EVERYTHING_REMOTE_TOKEN or
-token-file: the server's own, or a user's with the worker role.`)
	jobs := fs.Int("j", 0, "actions at once (default one per CPU)")
	name := fs.String("name", "", "what the server's log calls it (default the host's name)")
	platform := fs.String("platform", "", "more platform properties, like pool=big,gpu=true")
	box := fs.Bool("sandbox", true, "run actions in the OS sandbox; without it the server caches nothing the worker makes")
	system := fs.String("system", "", "the paths of this machine a system toolchain may name, comma separated, like /Applications/Xcode.app; without it actions using one are refused")
	userTemp := fs.Bool("user-temp", false, "let a system toolchain that asks have the per-user temporary and cache directories, as Apple's tools need")
	timeout := fs.Duration("timeout", 0, "the longest an action runs, like 30m (default no limit)")
	dirFlag := fs.String("dir", "", "its cache of blobs, toolchains and modules (default the user cache directory's everything-worker)")
	tokenFile := fs.String("token-file", "", "a file holding the server's token")
	ca := fs.String("ca", "", "a file of PEM certificates to trust for a grpcs server, instead of the system's")
	cert := fs.String("cert", "", "a certificate's file, for a server that wants one (default $EVERYTHING_REMOTE_CERT)")
	key := fs.String("key", "", "its key's file (default $EVERYTHING_REMOTE_KEY)")
	size := fs.String("size", "", "the cache's size limit, like 50G (default $EVERYTHING_CACHE_SIZE, else 10G)")
	age := fs.String("age", "", "how long an entry stays unused, like 30d (default $EVERYTHING_CACHE_AGE, else 30d)")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) != 1 {
		fs.Usage()
		return 2
	}
	props := map[string]string{}
	for _, kv := range strings.Split(*platform, ",") {
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return a.fail(fmt.Errorf("-platform takes name=value pairs, not %q", kv))
		}
		props[k] = v
	}
	var hostPaths []string
	for _, p := range strings.Split(*system, ",") {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			return a.fail(fmt.Errorf("-system takes absolute paths, not %q", p))
		}
		hostPaths = append(hostPaths, filepath.Clean(p))
	}
	token, err := remoteToken(*tokenFile, "")
	if err != nil {
		return a.fail(err)
	}
	var opts rpc.Options
	clientFiles(&opts)
	for _, f := range []struct{ flag, to *string }{{ca, &opts.CA}, {cert, &opts.Cert}, {key, &opts.Key}} {
		if *f.flag != "" {
			*f.to = *f.flag
		}
	}
	opts.Token = token
	max, maxAge, err := limits(*size, *age)
	if err != nil {
		return a.fail(err)
	}
	dir := *dirFlag
	if dir == "" {
		if dir, err = serverDir("everything-worker"); err != nil {
			return a.fail(err)
		}
	}
	client, err := remote.Dial(rest[0], opts)
	if err != nil {
		return a.fail(err)
	}
	defer client.Close()
	logf := a.logger()
	w, err := worker.New(client, worker.Options{
		Name: *name, Dir: abs(a.cwd, dir), Jobs: *jobs, Platform: props, NoSandbox: !*box,
		System: hostPaths, UserTemp: *userTemp,
		Timeout: *timeout, Max: max, MaxAge: maxAge, Log: logf,
	})
	if err != nil {
		return a.fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logf("working for %s", rest[0])
	w.Run(ctx)
	return 0
}

func (a *app) token(args []string) int {
	fs := a.flags("token", "[-role roles] [-users file] name", `Makes a token for a user of an everything serve -users: it prints the
token, which is theirs to keep and isn't stored anywhere, and the line
of the users file that lets it in, which holds the token's SHA-256 and
not the token. With -users the line is added to that file, which the
server reads again when it changes; taking a line out locks its token
out.

Roles are read (fetch from the cache: everyone has it), write (fill
the cache and run actions, as a build does) and worker (run actions
for the server).`)
	role := fs.String("role", "write", "the user's roles, comma separated: read, write, worker")
	usersFile := fs.String("users", "", "the users file to add the line to")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) != 1 {
		fs.Usage()
		return 2
	}
	name := rest[0]
	if name == "" || strings.ContainsAny(name, " \t\n#") {
		return a.fail(fmt.Errorf("%q isn't a name: no spaces, and no #", name))
	}
	roles, err := auth.ParseRoles(*role)
	if err != nil {
		return a.fail(err)
	}
	token := auth.NewToken()
	line := auth.Line(name, roles, token)
	if *usersFile == "" {
		fmt.Fprintln(a.stdout, token)
		fmt.Fprintf(a.stderr, "everything: the line for the server's users file:\n%s\n", line)
		return 0
	}
	file := abs(a.cwd, *usersFile)
	if old, err := os.ReadFile(file); err == nil {
		// Not a line after one that doesn't end, and not into a file
		// the server couldn't read.
		if _, err := auth.Parse(strings.NewReader(string(old))); err != nil {
			return a.fail(fmt.Errorf("%s: %w", file, err))
		}
		if len(old) > 0 && old[len(old)-1] != '\n' {
			line = "\n" + line
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return a.fail(err)
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return a.fail(err)
	}
	if _, err = fmt.Fprintln(f, line); err == nil {
		err = f.Close()
	}
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintln(a.stdout, token)
	fmt.Fprintf(a.stderr, "everything: added %s to %s\n", name, file)
	return 0
}
