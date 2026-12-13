package reapi

import (
	"bytes"
	"reflect"
	"testing"
)

func TestRPCMessages(t *testing.T) {
	d1, d2 := DigestOf([]byte("one")), DigestOf([]byte("two"))

	br := &BlobsRequest{Instance: "main", Digests: []Digest{d1, d2}, Func: SHA256}
	if got, err := UnmarshalFindMissing(br.MarshalFindMissing()); err != nil || !reflect.DeepEqual(got, br) {
		t.Errorf("FindMissingBlobsRequest = %+v, %v", got, err)
	}
	if got, err := UnmarshalBatchRead(br.MarshalBatchRead()); err != nil || !reflect.DeepEqual(got, br) {
		t.Errorf("BatchReadBlobsRequest = %+v, %v", got, err)
	}
	if got, err := UnmarshalMissing(MarshalMissing([]Digest{d2})); err != nil || !reflect.DeepEqual(got, []Digest{d2}) {
		t.Errorf("FindMissingBlobsResponse = %+v, %v", got, err)
	}
	if got, err := UnmarshalMissing(MarshalMissing(nil)); err != nil || got != nil {
		t.Errorf("an empty FindMissingBlobsResponse = %+v, %v", got, err)
	}

	up := &BatchUpdateBlobsRequest{Instance: "i", Blobs: []Blob{{Digest: d1, Data: []byte("one")}, {Digest: DigestOf(nil)}}}
	got, err := UnmarshalBatchUpdateBlobsRequest(up.Marshal())
	if err != nil || len(got.Blobs) != 2 || got.Blobs[0].Digest != d1 || string(got.Blobs[0].Data) != "one" || len(got.Blobs[1].Data) != 0 {
		t.Errorf("BatchUpdateBlobsRequest = %+v, %v", got, err)
	}
	blobs := []Blob{{Digest: d1, Data: []byte("one")}, {Digest: d2, Status: Status{Code: 5, Message: "gone"}}}
	if got, err := UnmarshalBatchReadResponse(MarshalBatchReadResponse(blobs)); err != nil || !reflect.DeepEqual(got, blobs) {
		t.Errorf("BatchReadBlobsResponse = %+v, %v", got, err)
	}
	statuses := []Blob{{Digest: d1}, {Digest: d2, Status: Status{Code: 3, Message: "bad"}}}
	if got, err := UnmarshalBatchUpdateResponse(MarshalBatchUpdateResponse(statuses)); err != nil || !reflect.DeepEqual(got, statuses) {
		t.Errorf("BatchUpdateBlobsResponse = %+v, %v", got, err)
	}

	tr := &GetTreeRequest{Instance: "i", Root: d1, PageSize: 10, PageToken: "3", Func: SHA256}
	if got, err := UnmarshalGetTreeRequest(tr.Marshal()); err != nil || !reflect.DeepEqual(got, tr) {
		t.Errorf("GetTreeRequest = %+v, %v", got, err)
	}
	dir := (&Directory{Files: []FileNode{{Name: "f", Digest: d1}}}).Marshal()
	tp := &GetTreeResponse{Directories: [][]byte{dir, {}}, NextPageToken: "2"}
	if got, err := UnmarshalGetTreeResponse(tp.Marshal()); err != nil || len(got.Directories) != 2 ||
		!bytes.Equal(got.Directories[0], dir) || len(got.Directories[1]) != 0 || got.NextPageToken != "2" {
		t.Errorf("GetTreeResponse = %+v, %v", got, err)
	}

	res := (&ActionResult{ExitCode: 2, StdoutDigest: d1}).Marshal()
	ar := &ActionRequest{Instance: "i", Action: d1, Func: SHA256}
	if got, err := UnmarshalGetActionResult(ar.MarshalGet()); err != nil || !reflect.DeepEqual(got, ar) {
		t.Errorf("GetActionResultRequest = %+v, %v", got, err)
	}
	ar.Result = res
	if got, err := UnmarshalUpdateActionResult(ar.MarshalUpdate()); err != nil || !reflect.DeepEqual(got, ar) {
		t.Errorf("UpdateActionResultRequest = %+v, %v", got, err)
	}
	ex := &ActionRequest{Instance: "i", Action: d2, SkipCacheLookup: true}
	if got, err := UnmarshalExecute(ex.MarshalExecute()); err != nil || !reflect.DeepEqual(got, ex) {
		t.Errorf("ExecuteRequest = %+v, %v", got, err)
	}
	if got, err := UnmarshalName(MarshalName("operations/7")); err != nil || got != "operations/7" {
		t.Errorf("a name = %q, %v", got, err)
	}

	for _, op := range []*Operation{
		{Name: "operations/1", Stage: StageQueued, Action: d1},
		{Name: "operations/1", Stage: StageCompleted, Action: d1, Done: true,
			Response: &ExecuteResponse{Result: res, Cached: true, Message: "hi"}},
		// A result with nothing in it is still there.
		{Name: "operations/2", Stage: StageCompleted, Done: true,
			Response: &ExecuteResponse{Result: (&ActionResult{}).Marshal()}},
		{Name: "operations/3", Stage: StageCompleted, Done: true,
			Response: &ExecuteResponse{Status: Status{Code: 4, Message: "too slow"}}},
		{Name: "operations/4", Done: true, Error: &Status{Code: 14, Message: "no worker"}},
	} {
		got, err := UnmarshalOperation(op.Marshal())
		if err != nil || !reflect.DeepEqual(got, op) {
			t.Errorf("Operation = %+v (response %+v), %v\nwant %+v", got, got.Response, err, op)
		}
	}

	c := &Capabilities{Exec: true, UpdateActions: true, MaxBatch: 4 << 20, Functions: []byte{SHA256, SHA512}, Zstd: true}
	if got, err := UnmarshalCapabilities(c.Marshal()); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("ServerCapabilities = %+v, %v", got, err)
	}
	// No functions said is SHA-256.
	if got, err := UnmarshalCapabilities((&Capabilities{}).Marshal()); err != nil || !reflect.DeepEqual(got, &Capabilities{Functions: []byte{SHA256}}) {
		t.Errorf("ServerCapabilities of nothing = %+v, %v", got, err)
	}
	zr := &BlobsRequest{Instance: "i", Digests: []Digest{DigestOf(nil)}, Func: SHA256, Compressors: []byte{ZSTD}}
	if got, err := UnmarshalBatchRead(zr.MarshalBatchRead()); err != nil || !reflect.DeepEqual(got, zr) {
		t.Errorf("BatchReadBlobsRequest = %+v, %v", got, err)
	}
	zblobs := []Blob{{Digest: DigestOf(nil), Data: []byte("z"), Compressor: ZSTD}}
	if got, err := UnmarshalBatchReadResponse(MarshalBatchReadResponse(zblobs)); err != nil || !reflect.DeepEqual(got, zblobs) {
		t.Errorf("BatchReadBlobsResponse = %+v, %v", got, err)
	}
	if got, err := UnmarshalBatchUpdateBlobsRequest((&BatchUpdateBlobsRequest{Blobs: zblobs}).Marshal()); err != nil || !reflect.DeepEqual(got.Blobs, zblobs) {
		t.Errorf("BatchUpdateBlobsRequest = %+v, %v", got, err)
	}

	rr := &ReadRequest{Resource: "i/blobs/" + d1.Hash + "/3", Offset: 1, Limit: 2}
	if got, err := UnmarshalReadRequest(rr.Marshal()); err != nil || !reflect.DeepEqual(got, rr) {
		t.Errorf("ReadRequest = %+v, %v", got, err)
	}
	if got, err := UnmarshalReadResponse(MarshalReadResponse([]byte("data"))); err != nil || string(got) != "data" {
		t.Errorf("ReadResponse = %q, %v", got, err)
	}
	wr := &WriteRequest{Resource: "uploads/u/blobs/h/1", Offset: 5, Finish: true, Data: []byte("x")}
	if got, err := UnmarshalWriteRequest(wr.Marshal()); err != nil || !reflect.DeepEqual(got, wr) {
		t.Errorf("WriteRequest = %+v, %v", got, err)
	}
	if n, done, err := UnmarshalWritten(MarshalWritten(9, true)); err != nil || n != 9 || !done {
		t.Errorf("WriteResponse = %d, %v, %v", n, done, err)
	}

	h := &Hello{Name: "w1", Platform: Platform{{"ISA", "arm64"}, {"OSFamily", "linux"}}, Unsandboxed: true}
	if got, err := UnmarshalHello(h.Marshal()); err != nil || !reflect.DeepEqual(got, h) {
		t.Errorf("Hello = %+v, %v", got, err)
	}
	for _, j := range []*Job{
		{ID: "operations/1", Action: d1, Archives: []Archive{{Name: "go", Digest: d2}}},
		{ID: "operations/2", Action: d1, Instance: "team/a"},
	} {
		if got, err := UnmarshalJob(j.Marshal()); err != nil || !reflect.DeepEqual(got, j) {
			t.Errorf("Job = %+v, %v", got, err)
		}
	}
	for _, d := range []*Done{
		{ID: "operations/1", Result: res, Message: "note"},
		{ID: "operations/1", Result: (&ActionResult{}).Marshal()},
		{ID: "operations/1", Status: Status{Code: 13, Message: "broke"}},
	} {
		if got, err := UnmarshalDone(d.Marshal()); err != nil || !reflect.DeepEqual(got, d) {
			t.Errorf("Done = %+v, %v", got, err)
		}
	}
}

func TestRPCMalformed(t *testing.T) {
	bad := []byte{0x0a, 0x7f, 'x'} // a field longer than the message
	if _, err := UnmarshalFindMissing(bad); err == nil {
		t.Error("a truncated FindMissingBlobsRequest decoded")
	}
	if _, err := UnmarshalOperation(bad); err == nil {
		t.Error("a truncated Operation decoded")
	}
	if _, err := UnmarshalJob(bad); err == nil {
		t.Error("a truncated Job decoded")
	}
}
