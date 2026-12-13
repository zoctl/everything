package server_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zoctl/everything/internal/auth"
	"github.com/zoctl/everything/internal/gc"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/remote"
	"github.com/zoctl/everything/internal/rpc"
	"github.com/zoctl/everything/internal/server"
	"github.com/zoctl/everything/internal/worker"
)

// TestRoles has a reader, a writer and a worker on one server, each
// with a token of its own: every method takes who may call it and
// refuses the rest, and an action the writer sends runs on the worker.
func TestRoles(t *testing.T) {
	tokens := map[string]string{"reader": auth.NewToken(), "writer": auth.NewToken(), "runner": auth.NewToken()}
	file := filepath.Join(t.TempDir(), "users")
	lines := auth.Line("reader", []auth.Role{auth.Read}, tokens["reader"]) + "\n" +
		auth.Line("writer", []auth.Role{auth.Write}, tokens["writer"]) + "\n" +
		auth.Line("runner", []auth.Role{auth.Work}, tokens["runner"]) + "\n"
	if err := os.WriteFile(file, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := auth.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	r := start(t, server.Options{Auth: &auth.Policy{Users: users}}, "")
	c := ctx(t)
	clients := map[string]*remote.Client{"nobody": r.client, "stranger": r.dial(auth.NewToken())}
	for name, token := range tokens {
		clients[name] = r.dial(token)
	}

	// What each is told it can do.
	for name, want := range map[string]bool{"reader": false, "writer": true, "runner": false} {
		caps, err := clients[name].Capabilities(c)
		if err != nil || caps.UpdateActions != want || caps.Exec != want {
			t.Errorf("%s's capabilities = %+v, %v; want updates and exec %v", name, caps, err, want)
		}
	}

	// The writer fills the store, with a blob for each way in.
	small, big := put(t, r.local, []byte("a blob")), put(t, r.local, random(t, 3<<20))
	if err := clients["writer"].Upload(c, r.local, []reapi.Digest{small, big}); err != nil {
		t.Fatal(err)
	}
	key := reapi.DigestOf([]byte("an action"))
	res := &reapi.ActionResult{OutputFiles: []reapi.OutputFile{{Path: "o", Digest: small}}}
	if err := clients["writer"].PutActionResult(c, key, res); err != nil {
		t.Fatal(err)
	}

	// Each method, with a request that needn't make sense: one that's
	// let in fails some other way or not at all.
	methods := map[string]auth.Role{
		reapi.MethodGetCapabilities:    auth.Read,
		reapi.MethodFindMissingBlobs:   auth.Read,
		reapi.MethodBatchReadBlobs:     auth.Read,
		reapi.MethodGetTree:            auth.Read,
		reapi.MethodGetActionResult:    auth.Read,
		reapi.MethodRead:               auth.Read,
		reapi.MethodBatchUpdateBlobs:   "blobs",
		reapi.MethodWrite:              "blobs",
		reapi.MethodQueryWriteStatus:   "blobs",
		reapi.MethodUpdateActionResult: auth.Write,
		reapi.MethodExecute:            auth.Write,
		reapi.MethodWaitExecution:      auth.Write,
		reapi.MethodWork:               auth.Work,
	}
	// A method added to the server is added here, with who may call it.
	for _, m := range server.New(store(t), server.Options{}).RPC().Methods() {
		if _, ok := methods[m]; !ok {
			t.Errorf("%s is a method of the server this test doesn't know", m)
		}
	}
	allowed := func(who string, need auth.Role) bool {
		switch who {
		case "nobody", "stranger":
			return false
		case "reader":
			return need == auth.Read
		case "writer":
			return need != auth.Work
		}
		return need == auth.Read || need == "blobs" || need == auth.Work
	}
	for method, need := range methods {
		for who, client := range clients {
			short, cancel := context.WithTimeout(c, time.Second)
			st := client.RPC().Stream(short, method)
			st.Send([]byte{})
			st.CloseSend()
			_, err := st.Recv()
			st.Close()
			cancel()
			code := rpc.Code(err)
			switch {
			case who == "nobody" || who == "stranger":
				if code != rpc.Unauthenticated {
					t.Errorf("%s calling %s: %v, want UNAUTHENTICATED", who, method, err)
				}
			case allowed(who, need):
				if code == rpc.Unauthenticated || code == rpc.PermissionDenied {
					t.Errorf("%s calling %s: %v", who, method, err)
				}
			default:
				if code != rpc.PermissionDenied || !strings.Contains(err.Error(), who+" can't call that") {
					t.Errorf("%s calling %s: %v, want PERMISSION_DENIED", who, method, err)
				}
			}
		}
	}

	// The reader gets what's there and can't add to it.
	local := store(t)
	if err := clients["reader"].Download(c, local, []reapi.Digest{small, big}); err != nil || !local.Has(small) || !local.Has(big) {
		t.Errorf("the reader's download: %v", err)
	}
	if got, err := clients["reader"].ActionResult(c, key); err != nil || got == nil || len(got.OutputFiles) != 1 {
		t.Errorf("the reader's result = %+v, %v", got, err)
	}
	more := put(t, local, []byte("the reader's"))
	huge := put(t, local, random(t, 3<<20))
	for _, d := range []reapi.Digest{more, huge} {
		if err := clients["reader"].Upload(c, local, []reapi.Digest{d}); rpc.Code(err) != rpc.PermissionDenied {
			t.Errorf("the reader's upload of %d bytes: %v", d.Size, err)
		}
		if r.server.Has(d) {
			t.Errorf("the reader's %d bytes are in the store", d.Size)
		}
	}
	if err := clients["reader"].PutActionResult(c, reapi.DigestOf([]byte("another")), res); rpc.Code(err) != rpc.PermissionDenied {
		t.Errorf("the reader's result: %v", err)
	}

	// The worker's token runs what the writer's sends, and the log says
	// whose worker it is.
	dir := t.TempDir()
	w, err := worker.New(clients["runner"], worker.Options{Name: "w", Dir: dir, Jobs: 1, NoSandbox: true})
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(wctx) }()
	t.Cleanup(func() { cancel(); <-done; gc.RemoveAll(dir) })
	cmd := put(t, r.local, (&reapi.Command{
		Arguments:   []string{"/bin/sh", "-c", "echo made > out.txt"},
		Env:         []reapi.EnvVar{{Name: "PATH", Value: "/usr/bin:/bin"}},
		OutputPaths: []string{"out.txt"},
	}).Marshal())
	ad := put(t, r.local, (&reapi.Action{CommandDigest: cmd, InputRootDigest: reapi.DigestOf(nil)}).Marshal())
	if err := clients["writer"].Upload(c, r.local, []reapi.Digest{cmd, ad}); err != nil {
		t.Fatal(err)
	}
	got, msg, err := clients["writer"].Execute(c, ad)
	if err != nil || got == nil || got.ExitCode != 0 || len(got.OutputFiles) != 1 || got.OutputFiles[0].Digest != reapi.DigestOf([]byte("made\n")) {
		t.Fatalf("the writer's action = %+v, %q, %v", got, msg, err)
	}
	if !r.server.Has(got.OutputFiles[0].Digest) {
		t.Error("what the worker made isn't in the store")
	}
	if _, _, err := clients["reader"].Execute(c, ad); rpc.Code(err) != rpc.PermissionDenied {
		t.Errorf("the reader's action: %v", err)
	}
	if !r.logs.has("worker %s joined with %s%s") {
		t.Errorf("the log has no worker joining")
	}
}

// TestSharedTokenAndUsers has both: the server's own token does
// everything beside the users' own.
func TestSharedTokenAndUsers(t *testing.T) {
	reader := auth.NewToken()
	file := filepath.Join(t.TempDir(), "users")
	if err := os.WriteFile(file, []byte(auth.Line("ci", []auth.Role{auth.Read}, reader)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := auth.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	r := start(t, server.Options{Auth: &auth.Policy{Users: users}}, "s3cret")
	c := ctx(t)
	d := put(t, r.local, []byte("x"))
	if err := r.client.Upload(c, r.local, []reapi.Digest{d}); err != nil {
		t.Errorf("the server's token: %v", err)
	}
	ci := r.dial(reader)
	if err := ci.Download(c, store(t), []reapi.Digest{d}); err != nil {
		t.Errorf("ci's download: %v", err)
	}
	if err := ci.PutActionResult(c, d, &reapi.ActionResult{}); rpc.Code(err) != rpc.PermissionDenied {
		t.Errorf("ci's result: %v", err)
	}
	if _, err := r.dial("").Capabilities(c); rpc.Code(err) != rpc.Unauthenticated {
		t.Errorf("nobody: %v", err)
	}
}
