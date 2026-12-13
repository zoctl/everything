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
	ca := block.CA
	if v := os.Getenv("EVERYTHING_REMOTE_CA"); v != "" {
		ca = v
	}
	token, err := remoteToken("", block.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("the remote server's token: %w", err)
	}
	client, err := remote.Dial(target, rpc.Options{Token: token, CA: ca})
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

// limits are -size and -age, else the cache's own.
func limits(size, age string) (int64, time.Duration, error) {
	max, err := cacheMax()
	if size != "" {
		max, err = gc.ParseSize(size)
	}
	if err != nil {
		return 0, 0, err
	}
	maxAge, err := cacheMaxAge()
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
	fs := a.flags("serve", "[-listen addr] [-dir dir] [-token-file file] [-tls-cert file -tls-key file] [-open]", `Serves Bazel's Remote Execution API v2 over gRPC: a content addressable
store, an action cache, ByteStream, and an Execution service that hands
actions to the workers everything worker connects. everything build
-remote-cache or -remote-exec uses it.

Without workers it's a cache. It keeps what it's sent in -dir, trimmed
to -size and -age as everything gc trims a build's cache. A token, from
$EVERYTHING_REMOTE_TOKEN or -token-file, is what clients and workers
have to bring; a server other machines can reach wants one, and TLS to
keep it private.`)
	listen := fs.String("listen", defaultListen, "the address to listen on")
	dirFlag := fs.String("dir", "", "where the blobs and results go (default the user cache directory's everything-server)")
	tokenFile := fs.String("token-file", "", "a file holding the token calls have to bring")
	cert := fs.String("tls-cert", "", "a certificate's file, to serve TLS")
	key := fs.String("tls-key", "", "its key's file")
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
	token, err := remoteToken(*tokenFile, "")
	if err != nil {
		return a.fail(err)
	}
	if token == "" && !*open && !loopback(*listen) {
		return a.fail(fmt.Errorf("%s is reachable from other machines, and without a token anyone there can fill the cache and run commands on the workers: set $EVERYTHING_REMOTE_TOKEN or -token-file, or pass -open", *listen))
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
	logf := a.logger()
	s := server.New(store, server.Options{Max: max, MaxAge: maxAge, Log: logf})
	s.RPC().Token, s.RPC().Log = token, logf
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.Run(ctx)
	scheme := "grpc"
	if *cert != "" {
		scheme = "grpcs"
	}
	with := "no token"
	if token != "" {
		with = "a token"
	}
	logf("serving %s://%s from %s with %s", scheme, l.Addr(), store.Dir(), with)
	if err := s.RPC().Serve(ctx, l, *cert, *key); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *app) worker(args []string) int {
	fs := a.flags("worker", "[-j n] [-name name] [-platform k=v,...] [-sandbox=false] [-timeout d] [-dir dir] [-token-file file] [-ca file] grpc://host:port", `Runs actions for an everything serve: it connects to the server, takes
the actions its platform fits, fetches their inputs and toolchains from
the server's store, runs each in a sandbox as a build here would, and
uploads what it made. It needs nothing installed but everything itself,
and reaches the server, not the other way round.

A worker says it has OSFamily and ISA for this machine, and whatever
-platform adds: an action asking for a property runs only on a worker
having it with that value. The token is $EVERYTHING_REMOTE_TOKEN or
-token-file.`)
	jobs := fs.Int("j", 0, "actions at once (default one per CPU)")
	name := fs.String("name", "", "what the server's log calls it (default the host's name)")
	platform := fs.String("platform", "", "more platform properties, like pool=big,gpu=true")
	box := fs.Bool("sandbox", true, "run actions in the OS sandbox; without it the server caches nothing the worker makes")
	timeout := fs.Duration("timeout", 0, "the longest an action runs, like 30m (default no limit)")
	dirFlag := fs.String("dir", "", "its cache of blobs, toolchains and modules (default the user cache directory's everything-worker)")
	tokenFile := fs.String("token-file", "", "a file holding the server's token")
	ca := fs.String("ca", "", "a file of PEM certificates to trust for a grpcs server, instead of the system's")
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
	token, err := remoteToken(*tokenFile, "")
	if err != nil {
		return a.fail(err)
	}
	if *ca == "" {
		*ca = os.Getenv("EVERYTHING_REMOTE_CA")
	}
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
	client, err := remote.Dial(rest[0], rpc.Options{Token: token, CA: *ca})
	if err != nil {
		return a.fail(err)
	}
	defer client.Close()
	logf := a.logger()
	w, err := worker.New(client, worker.Options{
		Name: *name, Dir: abs(a.cwd, dir), Jobs: *jobs, Platform: props, NoSandbox: !*box,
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
