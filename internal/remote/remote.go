// Package remote is a client of a Remote Execution API server: its
// CAS, its action cache and its Execution service.
package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zoctl/everything/internal/cas"
	"github.com/zoctl/everything/internal/reapi"
	"github.com/zoctl/everything/internal/rpc"
)

// A Client talks to one server.
type Client struct {
	c        *rpc.Client
	instance string
}

// Dial returns a Client for target: grpc://host:port or, with TLS,
// grpcs://host:port, and after it the server's instance name when it
// has them, grpcs://host:port/instance. Nothing connects until the
// first call.
func Dial(target string, o rpc.Options) (*Client, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	instance := strings.Trim(u.Path, "/")
	u.Path, u.RawPath = "", ""
	c, err := rpc.Dial(u.String(), o)
	if err != nil {
		return nil, err
	}
	return &Client{c: c, instance: instance}, nil
}

// Close drops the client's idle connections.
func (c *Client) Close() { c.c.Close() }

// Instance returns a Client for another of the server's instances over
// the same connection. Closing either closes both.
func (c *Client) Instance(name string) *Client {
	return &Client{c: c.c, instance: strings.Trim(name, "/")}
}

// RPC is the connection, for calls that aren't the API's.
func (c *Client) RPC() *rpc.Client { return c.c }

// Capabilities asks the server what it can do, which also says whether
// it's there.
func (c *Client) Capabilities(ctx context.Context) (*reapi.Capabilities, error) {
	b, err := c.c.Unary(ctx, reapi.MethodGetCapabilities, reapi.MarshalName(c.instance))
	if err != nil {
		return nil, err
	}
	return reapi.UnmarshalCapabilities(b)
}

// ActionResult returns what the server's cache has for an action, nil
// when it has nothing.
func (c *Client) ActionResult(ctx context.Context, action reapi.Digest) (*reapi.ActionResult, error) {
	req := &reapi.ActionRequest{Instance: c.instance, Action: action, Func: reapi.SHA256}
	b, err := c.c.Unary(ctx, reapi.MethodGetActionResult, req.MarshalGet())
	if rpc.Code(err) == rpc.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return reapi.UnmarshalActionResult(b)
}

// PutActionResult caches res as an action's result.
func (c *Client) PutActionResult(ctx context.Context, action reapi.Digest, res *reapi.ActionResult) error {
	req := &reapi.ActionRequest{Instance: c.instance, Action: action, Result: res.Marshal(), Func: reapi.SHA256}
	_, err := c.c.Unary(ctx, reapi.MethodUpdateActionResult, req.MarshalUpdate())
	return err
}

const (
	// batchBytes is the most blob data one batch call carries, and the
	// biggest blob that goes in one; the rest go through ByteStream.
	batchBytes = rpc.MaxSend
	// batchDigests is the most digests one call names.
	batchDigests = 2000
	// chunk is a piece of a ByteStream write.
	chunk = 1 << 20
)

// retryWait is how long Execute waits before it picks up a call that
// broke off, and that much longer after each break in a row.
var retryWait = 500 * time.Millisecond

// unique returns ds without repeats and without the empty blob, which
// nobody needs sent.
func unique(ds []reapi.Digest) []reapi.Digest {
	seen := map[reapi.Digest]bool{}
	var out []reapi.Digest
	for _, d := range ds {
		if d.Hash == "" || d.Size == 0 || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

// Missing returns the blobs among ds the server lacks.
func (c *Client) Missing(ctx context.Context, ds []reapi.Digest) ([]reapi.Digest, error) {
	var missing []reapi.Digest
	for len(ds) > 0 {
		n := min(len(ds), batchDigests)
		req := &reapi.BlobsRequest{Instance: c.instance, Digests: ds[:n], Func: reapi.SHA256}
		ds = ds[n:]
		b, err := c.c.Unary(ctx, reapi.MethodFindMissingBlobs, req.MarshalFindMissing())
		if err != nil {
			return nil, err
		}
		m, err := reapi.UnmarshalMissing(b)
		if err != nil {
			return nil, err
		}
		missing = append(missing, m...)
	}
	return missing, nil
}

// Upload sends the blobs among ds the server lacks, from the store.
func (c *Client) Upload(ctx context.Context, s *cas.Store, ds []reapi.Digest) error {
	missing, err := c.Missing(ctx, unique(ds))
	if err != nil {
		return err
	}
	var batch []reapi.Blob
	size := int64(0)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		req := &reapi.BatchUpdateBlobsRequest{Instance: c.instance, Blobs: batch, Func: reapi.SHA256}
		batch, size = nil, 0
		b, err := c.c.Unary(ctx, reapi.MethodBatchUpdateBlobs, req.Marshal())
		if err != nil {
			return err
		}
		resp, err := reapi.UnmarshalBatchUpdateResponse(b)
		if err != nil {
			return err
		}
		for _, r := range resp {
			if r.Status.Code != rpc.OK {
				return fmt.Errorf("blob %s: %w", r.Digest, &rpc.Error{Code: int(r.Status.Code), Message: r.Status.Message})
			}
		}
		return nil
	}
	for _, d := range missing {
		if d.Size > batchBytes/2 {
			f, err := s.Open(d)
			if err != nil {
				return err
			}
			err = c.write(ctx, f, d)
			f.Close()
			if err != nil {
				return fmt.Errorf("blob %s: %w", d, err)
			}
			continue
		}
		if size+d.Size > batchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		data, err := s.Read(d)
		if err != nil {
			return err
		}
		batch = append(batch, reapi.Blob{Digest: d, Data: data})
		size += d.Size
	}
	return flush()
}

// UploadFile sends a file whose digest is d when the server lacks it.
func (c *Client) UploadFile(ctx context.Context, name string, d reapi.Digest) error {
	missing, err := c.Missing(ctx, []reapi.Digest{d})
	if err != nil || len(missing) == 0 {
		return err
	}
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.write(ctx, f, d)
}

func (c *Client) resource(kind string, d reapi.Digest) string {
	name := fmt.Sprintf("%s/%s/%d", kind, d.Hash, d.Size)
	if c.instance != "" {
		name = c.instance + "/" + name
	}
	return name
}

// write sends r, the blob d, through ByteStream.
func (c *Client) write(ctx context.Context, r io.Reader, d reapi.Digest) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	st := c.c.Stream(ctx, reapi.MethodWrite)
	defer st.Close()
	req := &reapi.WriteRequest{Resource: c.resource("uploads/"+uuid+"/blobs", d)}
	buf := make([]byte, chunk)
	var sendErr error
	for {
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		req.Data = buf[:n]
		req.Finish = req.Offset+int64(n) >= d.Size || n < len(buf)
		if sendErr = st.Send(req.Marshal()); sendErr != nil {
			break // the server ended the call: Recv says why, or that it has the blob
		}
		req.Offset += int64(n)
		req.Resource = ""
		if req.Finish {
			st.CloseSend()
			break
		}
	}
	b, err := st.Recv()
	if err != nil {
		if err == io.EOF {
			err = errors.New("the write ended without a response")
		}
		return err
	}
	// A server that already had the blob may answer before reading it
	// all, with its whole size.
	if n, _, err := reapi.UnmarshalWritten(b); err != nil || n != d.Size {
		return fmt.Errorf("the server took %d of %d bytes", n, d.Size)
	}
	return nil
}

// Download fetches the blobs among ds the store lacks, each checked
// against its digest.
func (c *Client) Download(ctx context.Context, s *cas.Store, ds []reapi.Digest) error {
	var batch []reapi.Digest
	size := int64(0)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		req := &reapi.BlobsRequest{Instance: c.instance, Digests: batch, Func: reapi.SHA256}
		batch, size = nil, 0
		b, err := c.c.Unary(ctx, reapi.MethodBatchReadBlobs, req.MarshalBatchRead())
		if err != nil {
			return err
		}
		resp, err := reapi.UnmarshalBatchReadResponse(b)
		if err != nil {
			return err
		}
		got := map[reapi.Digest]bool{}
		for _, r := range resp {
			if r.Status.Code != rpc.OK {
				return fmt.Errorf("blob %s: %w", r.Digest, &rpc.Error{Code: int(r.Status.Code), Message: r.Status.Message})
			}
			if err := s.PutReader(bytes.NewReader(r.Data), r.Digest); err != nil {
				return err
			}
			got[r.Digest] = true
		}
		for _, d := range req.Digests {
			if !got[d] {
				return fmt.Errorf("blob %s: the server left it out of its answer", d)
			}
		}
		return nil
	}
	for _, d := range ds {
		// The empty blob is made here, not fetched.
		if d.Hash != "" && d.Size == 0 && !s.Has(d) {
			if _, err := s.Put(nil); err != nil {
				return err
			}
		}
	}
	for _, d := range unique(ds) {
		if s.Has(d) {
			continue
		}
		if d.Size > batchBytes/2 {
			if err := c.read(ctx, s, d); err != nil {
				return fmt.Errorf("blob %s: %w", d, err)
			}
			continue
		}
		if size+d.Size > batchBytes || len(batch) >= batchDigests {
			if err := flush(); err != nil {
				return err
			}
		}
		batch = append(batch, d)
		size += d.Size
	}
	return flush()
}

// read fetches the blob d through ByteStream.
func (c *Client) read(ctx context.Context, s *cas.Store, d reapi.Digest) error {
	st := c.c.Stream(ctx, reapi.MethodRead)
	defer st.Close()
	if err := st.Send((&reapi.ReadRequest{Resource: c.resource("blobs", d)}).Marshal()); err == nil {
		st.CloseSend()
	}
	return s.PutReader(&streamReader{st: st}, d)
}

// streamReader reads the pieces of a ByteStream read.
type streamReader struct {
	st  *rpc.ClientStream
	buf []byte
}

func (r *streamReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		b, err := r.st.Recv()
		if err != nil {
			return 0, err
		}
		if r.buf, err = reapi.UnmarshalReadResponse(b); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// Execute runs an action whose inputs are uploaded and returns its
// result, and what the server has to say about it. A call that breaks
// off while the action runs is picked up again.
func (c *Client) Execute(ctx context.Context, action reapi.Digest) (*reapi.ActionResult, string, error) {
	req := &reapi.ActionRequest{Instance: c.instance, Action: action, Func: reapi.SHA256}
	method, body := reapi.MethodExecute, req.MarshalExecute()
	breaks := 0
	for {
		op, progressed, err := c.watch(ctx, method, body)
		switch {
		case err == nil && op.Done:
			return finish(op)
		case ctx.Err() != nil:
			return nil, "", ctx.Err()
		case err == nil:
			err = errors.New("the server ended the call before the action did")
		}
		code := rpc.Code(err)
		// An operation the server no longer knows starts again.
		if method == reapi.MethodWaitExecution && code == rpc.NotFound {
			method, body = reapi.MethodExecute, req.MarshalExecute()
			continue
		}
		if code != rpc.Unavailable && code != rpc.Unknown {
			return nil, "", err
		}
		if progressed {
			breaks = 0
		}
		if breaks++; breaks > 5 {
			return nil, "", err
		}
		if op != nil && op.Name != "" {
			method, body = reapi.MethodWaitExecution, reapi.MarshalName(op.Name)
		}
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(time.Duration(breaks) * retryWait):
		}
	}
}

// watch follows one Execute or WaitExecution call to its last
// operation.
func (c *Client) watch(ctx context.Context, method string, body []byte) (last *reapi.Operation, progressed bool, err error) {
	st := c.c.Stream(ctx, method)
	defer st.Close()
	if err := st.Send(body); err == nil {
		st.CloseSend()
	}
	for {
		b, err := st.Recv()
		if err == io.EOF {
			return last, progressed, nil
		}
		if err != nil {
			return last, progressed, err
		}
		op, err := reapi.UnmarshalOperation(b)
		if err != nil {
			return last, progressed, err
		}
		last, progressed = op, true
		if op.Done {
			return last, progressed, nil
		}
	}
}

func finish(op *reapi.Operation) (*reapi.ActionResult, string, error) {
	if op.Error != nil && op.Error.Code != rpc.OK {
		return nil, "", &rpc.Error{Code: int(op.Error.Code), Message: op.Error.Message}
	}
	resp := op.Response
	if resp == nil {
		return nil, "", errors.New("the server's operation is done with neither a result nor an error")
	}
	if resp.Status.Code != rpc.OK {
		return nil, resp.Message, &rpc.Error{Code: int(resp.Status.Code), Message: resp.Status.Message}
	}
	if resp.Result == nil {
		return nil, resp.Message, errors.New("the server's response has no result")
	}
	res, err := reapi.UnmarshalActionResult(resp.Result)
	return res, resp.Message, err
}
