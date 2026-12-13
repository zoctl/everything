// Interop checks everything's hand-written gRPC and Remote Execution
// API messages against grpc-go and the stubs generated from the API's
// .proto files. run.sh drives it; it's a module of its own so that
// neither becomes a dependency of everything.
//
//	interop client host:port   grpc-go's client against everything serve with a worker
//	interop server host:port   a grpc-go server for everything build -remote-cache and -remote-exec
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	lrpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	bspb "google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func digest(b []byte) *repb.Digest {
	s := sha256.Sum256(b)
	return &repb.Digest{Hash: hex.EncodeToString(s[:]), SizeBytes: int64(len(b))}
}

func must(err error, what string) {
	if err != nil {
		log.Fatalf("FAIL %s: %v", what, err)
	}
}

func check(ok bool, format string, args ...any) {
	if !ok {
		log.Fatalf("FAIL "+format, args...)
	}
	fmt.Printf("ok   "+format+"\n", args...)
}

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: interop client|server host:port")
	}
	switch os.Args[1] {
	case "client":
		client(os.Args[2])
	case "server":
		serve(os.Args[2])
	}
}

// ---- grpc-go client against everything serve ----

func client(addr string) {
	creds := insecure.NewCredentials()
	if ca := os.Getenv("CA"); ca != "" {
		pem, err := os.ReadFile(ca)
		must(err, "the CA")
		cfg := &tls.Config{RootCAs: x509.NewCertPool()}
		cfg.RootCAs.AppendCertsFromPEM(pem)
		if cert := os.Getenv("CERT"); cert != "" {
			pair, err := tls.LoadX509KeyPair(cert, os.Getenv("KEY"))
			must(err, "the client certificate")
			cfg.Certificates = []tls.Certificate{pair}
		}
		creds = credentials.NewTLS(cfg)
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	must(err, "dial")
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if t := os.Getenv("TOKEN"); t != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+t)
	}
	cas := repb.NewContentAddressableStorageClient(conn)
	ac := repb.NewActionCacheClient(conn)
	ex := repb.NewExecutionClient(conn)
	bs := bspb.NewByteStreamClient(conn)

	caps, err := repb.NewCapabilitiesClient(conn).GetCapabilities(ctx, &repb.GetCapabilitiesRequest{})
	must(err, "GetCapabilities")
	cc, ec := caps.GetCacheCapabilities(), caps.GetExecutionCapabilities()
	fns := cc.GetDigestFunctions()
	check(len(fns) == 3 && fns[0] == repb.DigestFunction_SHA256 && fns[1] == repb.DigestFunction_SHA384 && fns[2] == repb.DigestFunction_SHA512, "capabilities: digest functions %v", fns)
	check(cc.GetActionCacheUpdateCapabilities().GetUpdateEnabled(), "capabilities: action cache updates")
	check(cc.GetMaxBatchTotalSizeBytes() > 0, "capabilities: max batch %d", cc.GetMaxBatchTotalSizeBytes())
	check(ec.GetExecEnabled() && ec.GetDigestFunction() == repb.DigestFunction_SHA256, "capabilities: exec enabled, %v", ec.GetDigestFunction())
	check(caps.GetHighApiVersion().GetMajor() == 2 && caps.GetLowApiVersion().GetMajor() == 2, "capabilities: api %v to %v", caps.GetLowApiVersion(), caps.GetHighApiVersion())
	check(len(cc.GetSupportedCompressors()) == 1 && cc.GetSupportedCompressors()[0] == repb.Compressor_ZSTD &&
		len(cc.GetSupportedBatchUpdateCompressors()) == 1 && cc.GetSupportedBatchUpdateCompressors()[0] == repb.Compressor_ZSTD,
		"capabilities: zstd, %v and in batches %v", cc.GetSupportedCompressors(), cc.GetSupportedBatchUpdateCompressors())
	check(cc.GetSymlinkAbsolutePathStrategy() == repb.SymlinkAbsolutePathStrategy_DISALLOWED, "capabilities: symlinks to absolute paths are %v", cc.GetSymlinkAbsolutePathStrategy())

	// CAS in batches.
	a, b := []byte("blob a"), []byte("blob b, longer")
	missing, err := cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{digest(a), digest(b)}, DigestFunction: repb.DigestFunction_SHA256})
	must(err, "FindMissingBlobs")
	check(len(missing.GetMissingBlobDigests()) == 2, "FindMissingBlobs: %d missing", len(missing.GetMissingBlobDigests()))
	up, err := cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: digest(a), Data: a}, {Digest: digest(b), Data: b}, {Digest: digest([]byte("x")), Data: []byte("y")},
	}})
	must(err, "BatchUpdateBlobs")
	rs := up.GetResponses()
	check(len(rs) == 3 && rs[0].GetStatus().GetCode() == 0 && rs[1].GetStatus().GetCode() == 0 && rs[2].GetStatus().GetCode() == int32(codes.InvalidArgument),
		"BatchUpdateBlobs: statuses %d %d %d (%s)", rs[0].GetStatus().GetCode(), rs[1].GetStatus().GetCode(), rs[2].GetStatus().GetCode(), rs[2].GetStatus().GetMessage())
	missing, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{digest(a), digest(b), digest([]byte("nope"))}})
	must(err, "FindMissingBlobs")
	check(len(missing.GetMissingBlobDigests()) == 1 && missing.GetMissingBlobDigests()[0].GetHash() == digest([]byte("nope")).GetHash(), "FindMissingBlobs after: %d missing", len(missing.GetMissingBlobDigests()))
	rd, err := cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{digest(b), digest([]byte("nope")), digest(nil)}})
	must(err, "BatchReadBlobs")
	rr := rd.GetResponses()
	check(len(rr) == 3 && bytes.Equal(rr[0].GetData(), b) && rr[1].GetStatus().GetCode() == int32(codes.NotFound) && rr[2].GetStatus().GetCode() == 0 && len(rr[2].GetData()) == 0,
		"BatchReadBlobs: data, NOT_FOUND, the empty blob")

	// ByteStream.
	big := make([]byte, 5<<20+11)
	rand.Read(big)
	bd := digest(big)
	name := fmt.Sprintf("uploads/%s/blobs/%s/%d", "0b9f7f3c-1b0e-4b6a-9f43-4e3c3b9e6a11", bd.GetHash(), bd.GetSizeBytes())
	w, err := bs.Write(ctx)
	must(err, "Write")
	for off := 0; off < len(big); off += 1 << 20 {
		end := min(off+1<<20, len(big))
		req := &bspb.WriteRequest{WriteOffset: int64(off), Data: big[off:end], FinishWrite: end == len(big)}
		if off == 0 {
			req.ResourceName = name
		}
		must(w.Send(req), "Write.Send")
	}
	wr, err := w.CloseAndRecv()
	must(err, "Write.CloseAndRecv")
	check(wr.GetCommittedSize() == int64(len(big)), "ByteStream.Write: committed %d", wr.GetCommittedSize())
	qs, err := bs.QueryWriteStatus(ctx, &bspb.QueryWriteStatusRequest{ResourceName: name})
	must(err, "QueryWriteStatus")
	check(qs.GetComplete() && qs.GetCommittedSize() == int64(len(big)), "ByteStream.QueryWriteStatus: complete")
	read := func(off, limit int64) []byte {
		r, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: fmt.Sprintf("blobs/%s/%d", bd.GetHash(), bd.GetSizeBytes()), ReadOffset: off, ReadLimit: limit})
		must(err, "Read")
		var out []byte
		for {
			m, err := r.Recv()
			if err == io.EOF {
				return out
			}
			must(err, "Read.Recv")
			out = append(out, m.GetData()...)
		}
	}
	check(bytes.Equal(read(0, 0), big), "ByteStream.Read: all %d bytes", len(big))
	check(bytes.Equal(read(3<<20+5, 1000), big[3<<20+5:3<<20+1005]), "ByteStream.Read: an offset and a limit")
	r, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: "blobs/" + digest([]byte("nope")).GetHash() + "/4"})
	must(err, "Read")
	_, err = r.Recv()
	check(status.Code(err) == codes.NotFound, "ByteStream.Read of a missing blob: %v", err)
	// A second write of a blob that's there ends early, and that's fine.
	w, err = bs.Write(ctx)
	must(err, "Write")
	w.Send(&bspb.WriteRequest{ResourceName: name, Data: big[:1<<20]})
	wr, err = w.CloseAndRecv()
	check(err == nil && wr.GetCommittedSize() == int64(len(big)), "ByteStream.Write of a blob that's there: %v, committed %d", err, wr.GetCommittedSize())

	// Action cache.
	key := digest([]byte("an action key"))
	_, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: key})
	check(status.Code(err) == codes.NotFound, "GetActionResult of an unknown action: %v", status.Code(err))
	res := &repb.ActionResult{
		OutputFiles: []*repb.OutputFile{{Path: "out/a", Digest: digest(a), IsExecutable: true}},
		ExitCode:    0, StdoutDigest: digest(b),
		ExecutionMetadata: &repb.ExecutedActionMetadata{Worker: "interop"},
	}
	got, err := ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{ActionDigest: key, ActionResult: res})
	must(err, "UpdateActionResult")
	check(proto.Equal(got, res), "UpdateActionResult returns the result")
	got, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: key})
	must(err, "GetActionResult")
	check(proto.Equal(got, res), "GetActionResult: the same message, metadata included")

	// Execute.
	put := func(m proto.Message) *repb.Digest {
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		must(err, "marshal")
		_, err = cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: digest(raw), Data: raw}}})
		must(err, "BatchUpdateBlobs")
		return digest(raw)
	}
	sub := &repb.Directory{Files: []*repb.FileNode{{Name: "b.txt", Digest: digest(b)}}}
	root := &repb.Directory{
		Files:       []*repb.FileNode{{Name: "a.txt", Digest: digest(a)}},
		Directories: []*repb.DirectoryNode{{Name: "sub", Digest: put(sub)}},
	}
	rootD := put(root)
	action := func(script string, timeout time.Duration, noCache bool) *repb.Digest {
		cmd := &repb.Command{
			Arguments:            []string{"/bin/sh", "-c", script},
			EnvironmentVariables: []*repb.Command_EnvironmentVariable{{Name: "PATH", Value: "/usr/bin:/bin"}, {Name: "WORD", Value: "interop"}},
			OutputPaths:          []string{"dir", "out.txt"},
			Platform:             &repb.Platform{Properties: []*repb.Platform_Property{{Name: "OSFamily", Value: os.Getenv("OSFAMILY")}}},
		}
		if os.Getenv("OSFAMILY") == "" {
			cmd.Platform = nil
		}
		act := &repb.Action{CommandDigest: put(cmd), InputRootDigest: rootD, DoNotCache: noCache}
		if timeout > 0 {
			act.Timeout = durationpb.New(timeout)
		}
		return put(act)
	}
	run := func(ad *repb.Digest) (*repb.ExecuteResponse, []string) {
		st, err := ex.Execute(ctx, &repb.ExecuteRequest{ActionDigest: ad})
		must(err, "Execute")
		var stages []string
		for {
			op, err := st.Recv()
			must(err, "Execute.Recv")
			md := &repb.ExecuteOperationMetadata{}
			must(op.GetMetadata().UnmarshalTo(md), "the operation's metadata")
			if md.GetActionDigest().GetHash() != ad.GetHash() {
				log.Fatalf("FAIL the metadata names action %v", md.GetActionDigest())
			}
			if n := len(stages); n == 0 || stages[n-1] != md.GetStage().String() {
				stages = append(stages, md.GetStage().String())
			}
			if !op.GetDone() {
				continue
			}
			resp := &repb.ExecuteResponse{}
			must(op.GetResponse().UnmarshalTo(resp), "the operation's response")
			if _, err := st.Recv(); err != io.EOF {
				log.Fatalf("FAIL after the last operation: %v", err)
			}
			return resp, stages
		}
	}
	ad := action(`cat a.txt sub/b.txt > out.txt && mkdir -p dir/deep && echo $WORD > dir/deep/w && echo said`, 0, false)
	resp, stages := run(ad)
	ar := resp.GetResult()
	check(resp.GetStatus().GetCode() == 0 && ar.GetExitCode() == 0 && !resp.GetCachedResult(), "Execute: stages %v, status %d %q", stages, resp.GetStatus().GetCode(), resp.GetStatus().GetMessage())
	check(len(ar.GetOutputFiles()) == 1 && ar.GetOutputFiles()[0].GetPath() == "out.txt" && ar.GetOutputFiles()[0].GetDigest().GetHash() == digest(append(append([]byte{}, a...), b...)).GetHash(),
		"Execute: out.txt is the inputs joined")
	check(len(ar.GetOutputDirectories()) == 1 && ar.GetOutputDirectories()[0].GetPath() == "dir", "Execute: an output directory")
	rdr, err := cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{ar.GetOutputDirectories()[0].GetTreeDigest(), ar.GetStdoutDigest()}})
	must(err, "BatchReadBlobs")
	tree := &repb.Tree{}
	must(proto.Unmarshal(rdr.GetResponses()[0].GetData(), tree), "the Tree")
	check(len(tree.GetRoot().GetDirectories()) == 1 && tree.GetRoot().GetDirectories()[0].GetName() == "deep" && len(tree.GetChildren()) == 1 &&
		tree.GetChildren()[0].GetFiles()[0].GetName() == "w" && tree.GetChildren()[0].GetFiles()[0].GetDigest().GetHash() == digest([]byte("interop\n")).GetHash(),
		"Execute: the Tree decodes, and holds dir/deep/w")
	check(string(rdr.GetResponses()[1].GetData()) == "said\n", "Execute: stdout %q", rdr.GetResponses()[1].GetData())
	if os.Getenv("UNSANDBOXED") == "" {
		resp, stages = run(ad)
		check(resp.GetCachedResult() && proto.Equal(resp.GetResult(), ar), "Execute again: cached, stages %v", stages)
		got, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: ad})
		check(err == nil && proto.Equal(got, ar), "GetActionResult of what ran: %v", err)
	}
	resp, _ = run(action(`echo bad >&2; exit 7`, 0, false))
	check(resp.GetStatus().GetCode() == 0 && resp.GetResult().GetExitCode() == 7, "Execute of a failing command: exit %d", resp.GetResult().GetExitCode())
	resp, _ = run(action(`sleep 20`, 400*time.Millisecond, true))
	check(resp.GetStatus().GetCode() == int32(codes.DeadlineExceeded), "Execute past its timeout: %s", codes.Code(resp.GetStatus().GetCode()))
	st, err := ex.Execute(ctx, &repb.ExecuteRequest{ActionDigest: digest([]byte("no action"))})
	must(err, "Execute")
	_, err = st.Recv()
	check(status.Code(err) == codes.FailedPrecondition, "Execute of a missing action: %v", err)

	// WaitExecution picks up an operation another call started.
	slow := action(`sleep 1; echo late > out.txt`, 0, true)
	st, err = ex.Execute(ctx, &repb.ExecuteRequest{ActionDigest: slow})
	must(err, "Execute")
	op, err := st.Recv()
	must(err, "Execute.Recv")
	ws, err := ex.WaitExecution(ctx, &repb.WaitExecutionRequest{Name: op.GetName()})
	must(err, "WaitExecution")
	for {
		op, err = ws.Recv()
		must(err, "WaitExecution.Recv")
		if op.GetDone() {
			break
		}
	}
	resp = &repb.ExecuteResponse{}
	must(op.GetResponse().UnmarshalTo(resp), "the operation's response")
	check(resp.GetResult().GetExitCode() == 0 && len(resp.GetResult().GetOutputFiles()) == 1, "WaitExecution: %s finished", op.GetName())

	// GetTree.
	gt, err := cas.GetTree(ctx, &repb.GetTreeRequest{RootDigest: rootD})
	must(err, "GetTree")
	var dirs []*repb.Directory
	for {
		m, err := gt.Recv()
		if err == io.EOF {
			break
		}
		must(err, "GetTree.Recv")
		dirs = append(dirs, m.GetDirectories()...)
	}
	check(len(dirs) == 2 && proto.Equal(dirs[0], root) && proto.Equal(dirs[1], sub), "GetTree: the root and its directory")

	// Another digest function, by its enum or by the hash's length.
	sum := sha512.Sum512(a)
	d512 := &repb.Digest{Hash: hex.EncodeToString(sum[:]), SizeBytes: int64(len(a))}
	up, err = cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{DigestFunction: repb.DigestFunction_SHA512, Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: d512, Data: a}}})
	check(err == nil && up.GetResponses()[0].GetStatus().GetCode() == 0, "BatchUpdateBlobs by SHA-512: %v", err)
	missing, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{d512}})
	check(err == nil && len(missing.GetMissingBlobDigests()) == 0, "FindMissingBlobs by SHA-512: %v", err)
	_, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{d512}, DigestFunction: repb.DigestFunction_SHA384})
	check(status.Code(err) == codes.InvalidArgument, "FindMissingBlobs of a SHA-512 digest as SHA-384: %v", err)
	rd, err = cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{d512}, DigestFunction: repb.DigestFunction_SHA512})
	check(err == nil && bytes.Equal(rd.GetResponses()[0].GetData(), a), "BatchReadBlobs by SHA-512: %v", err)

	// Instances: one action cache each over the same blobs.
	_, err = ac.UpdateActionResult(ctx, &repb.UpdateActionResultRequest{InstanceName: "team/a", ActionDigest: key, ActionResult: &repb.ActionResult{ExitCode: 9}})
	must(err, "UpdateActionResult in an instance")
	got, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{InstanceName: "team/a", ActionDigest: key})
	check(err == nil && got.GetExitCode() == 9, "GetActionResult in an instance: %v", err)
	got, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{ActionDigest: key})
	check(err == nil && proto.Equal(got, res), "GetActionResult outside it: the result from before")
	_, err = ac.GetActionResult(ctx, &repb.GetActionResultRequest{InstanceName: "team/b", ActionDigest: key})
	check(status.Code(err) == codes.NotFound, "GetActionResult in another instance: %v", status.Code(err))
	missing, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{InstanceName: "team/b", BlobDigests: []*repb.Digest{digest(a)}})
	check(err == nil && len(missing.GetMissingBlobDigests()) == 0, "FindMissingBlobs in another instance: %v", err)
	_, err = cas.FindMissingBlobs(ctx, &repb.FindMissingBlobsRequest{InstanceName: "team/blobs"})
	check(status.Code(err) == codes.InvalidArgument, "an instance named with a reserved word: %v", status.Code(err))

	// Compressed blobs. frame is data as the plainest zstd frame: its
	// size, then one raw block.
	frame := func(data []byte) []byte {
		n := len(data)
		return append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x20, byte(n), byte(n<<3 | 1), byte(n >> 5), byte(n >> 13)}, data...)
	}
	isFrame := func(z []byte) bool { return len(z) > 4 && bytes.Equal(z[:4], []byte{0x28, 0xb5, 0x2f, 0xfd}) }
	z1, z2 := []byte("a blob sent as zstd, in a batch"), []byte("a blob sent as zstd, in a write")
	up, err = cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{
		{Digest: digest(z1), Data: frame(z1), Compressor: repb.Compressor_ZSTD},
		{Digest: digest([]byte("not a frame")), Data: []byte("not a frame"), Compressor: repb.Compressor_ZSTD},
		{Digest: digest([]byte("deflated")), Data: []byte("deflated"), Compressor: repb.Compressor_DEFLATE},
	}})
	must(err, "BatchUpdateBlobs of zstd")
	rs = up.GetResponses()
	check(len(rs) == 3 && rs[0].GetStatus().GetCode() == 0 && rs[1].GetStatus().GetCode() == int32(codes.InvalidArgument) && rs[2].GetStatus().GetCode() == int32(codes.InvalidArgument),
		"BatchUpdateBlobs of zstd: statuses %v", rs)
	zname := fmt.Sprintf("team/a/uploads/%s/compressed-blobs/zstd/%s/%d", "22222222-2222-4222-8222-222222222222", digest(z2).GetHash(), len(z2))
	zwrite := func() (*bspb.WriteResponse, error) {
		w, err := bs.Write(ctx)
		must(err, "Write")
		w.Send(&bspb.WriteRequest{ResourceName: zname, Data: frame(z2), FinishWrite: true})
		return w.CloseAndRecv()
	}
	wr, err = zwrite()
	check(err == nil && wr.GetCommittedSize() == int64(len(frame(z2))), "ByteStream.Write of zstd: %v, committed %d", err, wr.GetCommittedSize())
	wr, err = zwrite()
	check(err == nil && wr.GetCommittedSize() == -1, "ByteStream.Write of zstd that's there: %v, committed %d", err, wr.GetCommittedSize())
	rd, err = cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{digest(z1), digest(z2)}, AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD}})
	must(err, "BatchReadBlobs taking zstd")
	zs := rd.GetResponses()
	check(len(zs) == 2 && string(zs[0].GetData()) == string(z1) && string(zs[1].GetData()) == string(z2) && zs[0].GetCompressor() == repb.Compressor_IDENTITY,
		"BatchReadBlobs: what came as zstd is the blobs")
	zr, err := bs.Read(ctx, &bspb.ReadRequest{ResourceName: fmt.Sprintf("compressed-blobs/zstd/%s/%d", digest(z1).GetHash(), len(z1))})
	must(err, "Read of zstd")
	var zgot []byte
	for {
		m, err := zr.Recv()
		if err == io.EOF {
			break
		}
		must(err, "Read.Recv of zstd")
		zgot = append(zgot, m.GetData()...)
	}
	check(isFrame(zgot) && bytes.Contains(zgot, z1[:8]), "ByteStream.Read of zstd: a frame of %d bytes", len(zgot))
	// Something that shrinks: 1 MiB of one byte.
	ones := bytes.Repeat([]byte{'1'}, 1<<20)
	_, err = cas.BatchUpdateBlobs(ctx, &repb.BatchUpdateBlobsRequest{Requests: []*repb.BatchUpdateBlobsRequest_Request{{Digest: digest(ones), Data: ones}}})
	must(err, "BatchUpdateBlobs")
	rd, err = cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{digest(ones)}, AcceptableCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD}})
	must(err, "BatchReadBlobs taking zstd")
	one := rd.GetResponses()[0]
	check(one.GetCompressor() == repb.Compressor_ZSTD && isFrame(one.GetData()) && len(one.GetData()) < 1<<10, "BatchReadBlobs: 1 MiB of one byte as %v, %d bytes", one.GetCompressor(), len(one.GetData()))

	// Symlinks, in an input root and in what an action makes.
	linked := put(&repb.Directory{
		Files:    []*repb.FileNode{{Name: "a.txt", Digest: digest(a)}},
		Symlinks: []*repb.SymlinkNode{{Name: "gone", Target: "nowhere"}, {Name: "l", Target: "a.txt"}},
	})
	lcmd := &repb.Command{
		Arguments:            []string{"/bin/sh", "-c", `test -L l && test -L gone && cat l > out.txt && ln -s out.txt made && mkdir dir && ln -s ../out.txt dir/up`},
		EnvironmentVariables: []*repb.Command_EnvironmentVariable{{Name: "PATH", Value: "/usr/bin:/bin"}},
		OutputPaths:          []string{"dir", "made", "out.txt"},
	}
	resp, _ = run(put(&repb.Action{CommandDigest: put(lcmd), InputRootDigest: linked, DoNotCache: true}))
	ar = resp.GetResult()
	check(resp.GetStatus().GetCode() == 0 && ar.GetExitCode() == 0, "Execute over symlinks: status %d %q, exit %d", resp.GetStatus().GetCode(), resp.GetStatus().GetMessage(), ar.GetExitCode())
	check(len(ar.GetOutputSymlinks()) == 1 && ar.GetOutputSymlinks()[0].GetPath() == "made" && ar.GetOutputSymlinks()[0].GetTarget() == "out.txt", "Execute: an output symlink, %v", ar.GetOutputSymlinks())
	check(len(ar.GetOutputFiles()) == 1 && ar.GetOutputFiles()[0].GetDigest().GetHash() == digest(a).GetHash(), "Execute: out.txt is what the link led to")
	if len(ar.GetOutputDirectories()) == 1 {
		rdr, err = cas.BatchReadBlobs(ctx, &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{ar.GetOutputDirectories()[0].GetTreeDigest()}})
		must(err, "BatchReadBlobs")
		tree = &repb.Tree{}
		must(proto.Unmarshal(rdr.GetResponses()[0].GetData(), tree), "the Tree")
		ls := tree.GetRoot().GetSymlinks()
		check(len(ls) == 1 && ls[0].GetName() == "up" && ls[0].GetTarget() == "../out.txt", "Execute: the Tree's symlink, %v", ls)
	} else {
		check(false, "Execute over symlinks: %d output directories", len(ar.GetOutputDirectories()))
	}
	abs := put(&repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "l", Target: "/etc/passwd"}}})
	st, err = ex.Execute(ctx, &repb.ExecuteRequest{ActionDigest: put(&repb.Action{CommandDigest: put(lcmd), InputRootDigest: abs, DoNotCache: true})})
	must(err, "Execute")
	for {
		op, err = st.Recv()
		if err != nil || op.GetDone() {
			break
		}
	}
	ecode := status.Code(err)
	if err == nil {
		resp = &repb.ExecuteResponse{}
		must(op.GetResponse().UnmarshalTo(resp), "the operation's response")
		ecode = codes.Code(resp.GetStatus().GetCode())
	}
	check(ecode == codes.InvalidArgument, "Execute over a symlink to an absolute path: %s", ecode)
	fmt.Println("PASS client")
}

// ---- grpc-go server for everything build ----

type srv struct {
	repb.UnimplementedContentAddressableStorageServer
	repb.UnimplementedActionCacheServer
	repb.UnimplementedCapabilitiesServer
	repb.UnimplementedExecutionServer
	bspb.UnimplementedByteStreamServer

	mu    sync.Mutex
	blobs map[string][]byte
	ac    map[string]*repb.ActionResult
	calls map[string]int
}

func (s *srv) count(name string) {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()
}

func (s *srv) get(d *repb.Digest) ([]byte, bool) {
	if d.GetSizeBytes() == 0 {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.blobs[d.GetHash()]
	return b, ok
}

func (s *srv) put(b []byte) *repb.Digest {
	d := digest(b)
	s.mu.Lock()
	s.blobs[d.GetHash()] = b
	s.mu.Unlock()
	return d
}

func (s *srv) GetCapabilities(ctx context.Context, r *repb.GetCapabilitiesRequest) (*repb.ServerCapabilities, error) {
	s.count("GetCapabilities")
	return &repb.ServerCapabilities{
		CacheCapabilities: &repb.CacheCapabilities{
			DigestFunctions:                 []repb.DigestFunction_Value{repb.DigestFunction_MD5, repb.DigestFunction_SHA1, repb.DigestFunction_SHA256, repb.DigestFunction_BLAKE3},
			ActionCacheUpdateCapabilities:   &repb.ActionCacheUpdateCapabilities{UpdateEnabled: true},
			MaxBatchTotalSizeBytes:          4 << 20,
			SupportedCompressors:            []repb.Compressor_Value{repb.Compressor_ZSTD, repb.Compressor_DEFLATE},
			SupportedBatchUpdateCompressors: []repb.Compressor_Value{repb.Compressor_ZSTD},
		},
		ExecutionCapabilities: &repb.ExecutionCapabilities{
			DigestFunction: repb.DigestFunction_SHA256, ExecEnabled: os.Getenv("NOEXEC") == "",
			DigestFunctions: []repb.DigestFunction_Value{repb.DigestFunction_SHA256, repb.DigestFunction_BLAKE3},
		},
	}, nil
}

func (s *srv) FindMissingBlobs(ctx context.Context, r *repb.FindMissingBlobsRequest) (*repb.FindMissingBlobsResponse, error) {
	s.count("FindMissingBlobs")
	out := &repb.FindMissingBlobsResponse{}
	for _, d := range r.GetBlobDigests() {
		if _, ok := s.get(d); !ok {
			out.MissingBlobDigests = append(out.MissingBlobDigests, d)
		}
	}
	return out, nil
}

func (s *srv) BatchUpdateBlobs(ctx context.Context, r *repb.BatchUpdateBlobsRequest) (*repb.BatchUpdateBlobsResponse, error) {
	s.count("BatchUpdateBlobs")
	out := &repb.BatchUpdateBlobsResponse{}
	for _, q := range r.GetRequests() {
		st := status.New(codes.OK, "")
		if d := digest(q.GetData()); d.GetHash() != q.GetDigest().GetHash() || d.GetSizeBytes() != q.GetDigest().GetSizeBytes() {
			st = status.New(codes.InvalidArgument, "the data isn't the digest's")
		} else {
			s.put(q.GetData())
		}
		out.Responses = append(out.Responses, &repb.BatchUpdateBlobsResponse_Response{Digest: q.GetDigest(), Status: st.Proto()})
	}
	return out, nil
}

func (s *srv) BatchReadBlobs(ctx context.Context, r *repb.BatchReadBlobsRequest) (*repb.BatchReadBlobsResponse, error) {
	s.count("BatchReadBlobs")
	out := &repb.BatchReadBlobsResponse{}
	for _, d := range r.GetDigests() {
		b, ok := s.get(d)
		st := status.New(codes.OK, "")
		if !ok {
			st = status.New(codes.NotFound, "no such blob")
		}
		out.Responses = append(out.Responses, &repb.BatchReadBlobsResponse_Response{Digest: d, Data: b, Status: st.Proto()})
	}
	return out, nil
}

func (s *srv) GetActionResult(ctx context.Context, r *repb.GetActionResultRequest) (*repb.ActionResult, error) {
	s.count("GetActionResult")
	s.mu.Lock()
	defer s.mu.Unlock()
	if res, ok := s.ac[r.GetActionDigest().GetHash()]; ok {
		return res, nil
	}
	return nil, status.Error(codes.NotFound, "no result for it: 100% missing, with a ü and a\nnewline")
}

func (s *srv) UpdateActionResult(ctx context.Context, r *repb.UpdateActionResultRequest) (*repb.ActionResult, error) {
	s.count("UpdateActionResult")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ac[r.GetActionDigest().GetHash()] = r.GetActionResult()
	return r.GetActionResult(), nil
}

func parseBlob(name string) (*repb.Digest, error) {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		if p == "blobs" && i+2 < len(parts) {
			n, err := strconv.ParseInt(parts[i+2], 10, 64)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, "bad size in "+name)
			}
			return &repb.Digest{Hash: parts[i+1], SizeBytes: n}, nil
		}
	}
	return nil, status.Error(codes.InvalidArgument, "bad resource name "+name)
}

func (s *srv) Read(r *bspb.ReadRequest, st bspb.ByteStream_ReadServer) error {
	s.count("Read")
	d, err := parseBlob(r.GetResourceName())
	if err != nil {
		return err
	}
	b, ok := s.get(d)
	if !ok {
		return status.Error(codes.NotFound, "no such blob")
	}
	b = b[r.GetReadOffset():]
	for len(b) > 0 {
		n := min(len(b), 700<<10) // odd-sized pieces
		if err := st.Send(&bspb.ReadResponse{Data: b[:n]}); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (s *srv) Write(st bspb.ByteStream_WriteServer) error {
	s.count("Write")
	var buf []byte
	var d *repb.Digest
	for {
		m, err := st.Recv()
		if err == io.EOF {
			return status.Error(codes.InvalidArgument, "the write never finished")
		}
		if err != nil {
			return err
		}
		if d == nil {
			if d, err = parseBlob(m.GetResourceName()); err != nil {
				return err
			}
			if !strings.Contains(m.GetResourceName(), "uploads/") {
				return status.Error(codes.InvalidArgument, "not an upload")
			}
		}
		if m.GetWriteOffset() != int64(len(buf)) {
			return status.Errorf(codes.InvalidArgument, "offset %d after %d bytes", m.GetWriteOffset(), len(buf))
		}
		buf = append(buf, m.GetData()...)
		if m.GetFinishWrite() {
			break
		}
	}
	if got := digest(buf); got.GetHash() != d.GetHash() || got.GetSizeBytes() != d.GetSizeBytes() {
		return status.Error(codes.InvalidArgument, "the data isn't the digest's")
	}
	s.put(buf)
	return st.SendAndClose(&bspb.WriteResponse{CommittedSize: int64(len(buf))})
}

func (s *srv) operation(name string, ad *repb.Digest, stage repb.ExecutionStage_Value, resp *repb.ExecuteResponse) *lrpb.Operation {
	md, _ := anypb.New(&repb.ExecuteOperationMetadata{Stage: stage, ActionDigest: ad})
	op := &lrpb.Operation{Name: name, Metadata: md}
	if resp != nil {
		r, _ := anypb.New(resp)
		op.Done, op.Result = true, &lrpb.Operation_Response{Response: r}
	}
	return op
}

func (s *srv) Execute(r *repb.ExecuteRequest, st repb.Execution_ExecuteServer) error {
	s.count("Execute")
	ad := r.GetActionDigest()
	name := "operations/" + ad.GetHash()[:16]
	if err := st.Send(s.operation(name, ad, repb.ExecutionStage_QUEUED, nil)); err != nil {
		return err
	}
	if err := st.Send(s.operation(name, ad, repb.ExecutionStage_EXECUTING, nil)); err != nil {
		return err
	}
	res, err := s.run(st.Context(), ad)
	resp := &repb.ExecuteResponse{Result: res}
	if err != nil {
		resp = &repb.ExecuteResponse{Status: status.Convert(err).Proto(), Message: "the stub couldn't run it"}
	} else if res.GetExitCode() == 0 {
		s.mu.Lock()
		s.ac[ad.GetHash()] = res
		s.mu.Unlock()
	}
	return st.Send(s.operation(name, ad, repb.ExecutionStage_COMPLETED, resp))
}

// run decodes the action with the generated code, lays its input root
// out and runs its command.
func (s *srv) run(ctx context.Context, ad *repb.Digest) (*repb.ActionResult, error) {
	raw, ok := s.get(ad)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "the action isn't in the CAS")
	}
	act := &repb.Action{}
	if err := proto.Unmarshal(raw, act); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "the action: %v", err)
	}
	raw, ok = s.get(act.GetCommandDigest())
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "the command isn't in the CAS")
	}
	cmd := &repb.Command{}
	if err := proto.Unmarshal(raw, cmd); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "the command: %v", err)
	}
	// The encoding has to be the canonical one, or digests differ
	// between clients.
	for what, m := range map[string]proto.Message{"action": act, "command": cmd} {
		again, _ := proto.MarshalOptions{Deterministic: true}.Marshal(m)
		orig, _ := s.get(map[string]*repb.Digest{"action": ad, "command": act.GetCommandDigest()}[what])
		if !bytes.Equal(again, orig) {
			return nil, status.Errorf(codes.InvalidArgument, "the %s isn't encoded as protobuf-go encodes it", what)
		}
	}
	var props []string
	plat := cmd.GetPlatform()
	if act.GetPlatform() != nil {
		plat = act.GetPlatform()
	}
	for _, p := range plat.GetProperties() {
		props = append(props, p.GetName()+"="+p.GetValue())
	}
	if !sort.StringsAreSorted(props) {
		return nil, status.Errorf(codes.InvalidArgument, "platform properties out of order: %v", props)
	}
	log.Printf("execute %s: %q in %q, outputs %v, platform %v, timeout %v", ad.GetHash()[:12], cmd.GetArguments(), cmd.GetWorkingDirectory(), cmd.GetOutputPaths(), props, act.GetTimeout().AsDuration())
	dir, err := os.MkdirTemp("", "interop")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := s.layout(act.GetInputRootDigest(), dir); err != nil {
		return nil, err
	}
	wd := filepath.Join(dir, filepath.FromSlash(cmd.GetWorkingDirectory()))
	for _, o := range cmd.GetOutputPaths() {
		os.MkdirAll(filepath.Dir(filepath.Join(wd, filepath.FromSlash(o))), 0o755)
	}
	c := exec.CommandContext(ctx, cmd.GetArguments()[0], cmd.GetArguments()[1:]...)
	c.Dir = wd
	for _, e := range cmd.GetEnvironmentVariables() {
		c.Env = append(c.Env, e.GetName()+"="+e.GetValue())
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	res := &repb.ActionResult{}
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return nil, status.Errorf(codes.Internal, "running it: %v", err)
		}
		res.ExitCode = int32(ee.ExitCode())
	}
	res.StdoutDigest, res.StderrDigest = s.put(stdout.Bytes()), s.put(stderr.Bytes())
	for _, o := range cmd.GetOutputPaths() {
		p := filepath.Join(wd, filepath.FromSlash(o))
		fi, err := os.Stat(p)
		switch {
		case err != nil:
		case fi.IsDir():
			tree := &repb.Tree{}
			rootDir, err := s.tree(p, tree)
			if err != nil {
				return nil, err
			}
			tree.Root = rootDir
			b, _ := proto.Marshal(tree)
			res.OutputDirectories = append(res.OutputDirectories, &repb.OutputDirectory{Path: o, TreeDigest: s.put(b)})
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			res.OutputFiles = append(res.OutputFiles, &repb.OutputFile{Path: o, Digest: s.put(b), IsExecutable: fi.Mode()&0o111 != 0})
		}
	}
	return res, nil
}

func (s *srv) layout(d *repb.Digest, dir string) error {
	raw, ok := s.get(d)
	if !ok {
		return status.Errorf(codes.FailedPrecondition, "directory %s isn't in the CAS", d.GetHash())
	}
	m := &repb.Directory{}
	if err := proto.Unmarshal(raw, m); err != nil {
		return status.Errorf(codes.InvalidArgument, "a directory: %v", err)
	}
	if again, _ := (proto.MarshalOptions{Deterministic: true}).Marshal(m); !bytes.Equal(again, raw) {
		return status.Error(codes.InvalidArgument, "a directory isn't encoded as protobuf-go encodes it")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, f := range m.GetFiles() {
		b, ok := s.get(f.GetDigest())
		if !ok {
			return status.Errorf(codes.FailedPrecondition, "file %s isn't in the CAS", f.GetName())
		}
		mode := os.FileMode(0o644)
		if f.GetIsExecutable() {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, f.GetName()), b, mode); err != nil {
			return err
		}
	}
	for _, sub := range m.GetDirectories() {
		if err := s.layout(sub.GetDigest(), filepath.Join(dir, sub.GetName())); err != nil {
			return err
		}
	}
	return nil
}

// tree adds dir's directories to t.Children and returns dir's own.
func (s *srv) tree(dir string, t *repb.Tree) (*repb.Directory, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := &repb.Directory{}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			child, err := s.tree(p, t)
			if err != nil {
				return nil, err
			}
			t.Children = append(t.Children, child)
			b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(child)
			out.Directories = append(out.Directories, &repb.DirectoryNode{Name: e.Name(), Digest: digest(b)})
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		fi, _ := e.Info()
		out.Files = append(out.Files, &repb.FileNode{Name: e.Name(), Digest: s.put(b), IsExecutable: fi.Mode()&0o111 != 0})
	}
	return out, nil
}

func serve(addr string) {
	l, err := net.Listen("tcp", addr)
	must(err, "listen")
	s := &srv{blobs: map[string][]byte{}, ac: map[string]*repb.ActionResult{}, calls: map[string]int{}}
	auth := func(ctx context.Context) error {
		want := os.Getenv("TOKEN")
		if want == "" {
			return nil
		}
		md, _ := metadata.FromIncomingContext(ctx)
		if v := md.Get("authorization"); len(v) != 1 || v[0] != "Bearer "+want {
			return status.Error(codes.Unauthenticated, "wrong token")
		}
		return nil
	}
	g := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			if err := auth(ctx); err != nil {
				return nil, err
			}
			return h(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			if err := auth(ss.Context()); err != nil {
				return err
			}
			return h(srv, ss)
		}),
	)
	repb.RegisterContentAddressableStorageServer(g, s)
	repb.RegisterActionCacheServer(g, s)
	repb.RegisterCapabilitiesServer(g, s)
	repb.RegisterExecutionServer(g, s)
	bspb.RegisterByteStreamServer(g, s)
	go func() {
		for range time.Tick(time.Second) {
			s.mu.Lock()
			var names []string
			for n, c := range s.calls {
				names = append(names, fmt.Sprintf("%s=%d", n, c))
			}
			sort.Strings(names)
			line := fmt.Sprintf("%s; %d blobs, %d results\n", strings.Join(names, " "), len(s.blobs), len(s.ac))
			s.mu.Unlock()
			if p := os.Getenv("CALLS"); p != "" {
				os.WriteFile(p, []byte(line), 0o644)
			}
		}
	}()
	log.Printf("grpc-go REAPI stub on %s", l.Addr())
	must(g.Serve(l), "serve")
}
