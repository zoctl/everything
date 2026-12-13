package rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// A Client calls the methods of one gRPC server.
type Client struct {
	base  string
	token string
	hc    *http.Client
}

// Options are how a Client connects.
type Options struct {
	// Token goes with every call as "authorization: Bearer <token>".
	Token string
	// CA is a file of PEM certificates to trust instead of the system's,
	// for a grpcs server with a certificate of its own.
	CA string
	// Cert and Key are the files of a certificate and its key, for a
	// grpcs server that wants one from its clients.
	Cert, Key string
}

// Dial returns a Client for target: grpc://host:port in plaintext,
// grpcs://host:port with TLS. Nothing connects until the first call.
func Dial(target string, o Options) (*Client, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	if u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("%s isn't grpc://host:port or grpcs://host:port", target)
	}
	if (o.Cert == "") != (o.Key == "") {
		return nil, errors.New("a client certificate and its key go together")
	}
	c := &Client{token: o.Token}
	tr := &http.Transport{HTTP2: pings, Proxy: http.ProxyFromEnvironment}
	switch u.Scheme {
	case "grpc":
		c.base = "http://" + u.Host
		tr.Protocols = protocols(false)
	case "grpcs":
		c.base = "https://" + u.Host
		tr.Protocols = protocols(true)
		cfg := &tls.Config{}
		if o.CA != "" {
			cas, err := pool(o.CA)
			if err != nil {
				return nil, err
			}
			cfg.RootCAs = cas
		}
		if o.Cert != "" {
			pair, err := tls.LoadX509KeyPair(o.Cert, o.Key)
			if err != nil {
				return nil, fmt.Errorf("the client certificate: %w", err)
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		tr.TLSClientConfig = cfg
	default:
		return nil, fmt.Errorf("%s isn't grpc://host:port or grpcs://host:port", target)
	}
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

// Close drops the client's idle connections.
func (c *Client) Close() { c.hc.CloseIdleConnections() }

// A ClientStream is one call: messages out, then messages back, or
// both at once.
type ClientStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	body   *io.PipeWriter
	ready  chan struct{} // closed when resp or err is set
	resp   *http.Response
	err    error
	sendMu sync.Mutex
	done   bool
}

// Stream starts a call of method. Close it when done with it.
func (c *Client) Stream(ctx context.Context, method string) *ClientStream {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	s := &ClientStream{ctx: ctx, cancel: cancel, body: pw, ready: make(chan struct{})}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+method, pr)
	if err != nil {
		s.err = err
		close(s.ready)
		return s
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("TE", "trailers")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if dl, ok := ctx.Deadline(); ok {
		// So the server gives up when the caller has.
		ms := max(time.Until(dl).Milliseconds(), 1)
		req.Header.Set("Grpc-Timeout", strconv.FormatInt(min(ms, 99999999), 10)+"m")
	}
	go func() {
		s.resp, s.err = c.hc.Do(req)
		if s.err != nil {
			pr.CloseWithError(s.err)
		}
		close(s.ready)
	}()
	// A canceled context alone doesn't end a call whose request is
	// still open: the transport is reading the pipe, not the context.
	context.AfterFunc(ctx, func() {
		pw.CloseWithError(ctx.Err())
		<-s.ready
		if s.resp != nil {
			s.resp.Body.Close()
		}
	})
	return s
}

// Send sends a message. An error means the call is over: Recv says how.
func (s *ClientStream) Send(msg []byte) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return frame(s.body, msg)
}

// CloseSend says there's no more to send.
func (s *ClientStream) CloseSend() error { return s.body.Close() }

// Recv returns the server's next message: io.EOF after the last of a
// call that ended OK, an *Error for one that didn't.
func (s *ClientStream) Recv() ([]byte, error) {
	select {
	case <-s.ready:
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	if s.err != nil {
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		return nil, Errorf(Unavailable, "%v", s.err)
	}
	if s.done {
		return nil, io.EOF
	}
	if s.resp.StatusCode != http.StatusOK {
		code := Unknown
		switch s.resp.StatusCode {
		case http.StatusUnauthorized:
			code = Unauthenticated
		case http.StatusForbidden:
			code = PermissionDenied
		case http.StatusNotFound, http.StatusUnsupportedMediaType:
			code = Unimplemented
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			code = Unavailable
		}
		return nil, Errorf(code, "the server answered HTTP %s: is it a gRPC server?", s.resp.Status)
	}
	msg, err := unframe(s.resp.Body)
	if err == nil {
		return msg, nil
	}
	if err != io.EOF {
		var e *Error
		switch {
		case errors.As(err, &e):
			return nil, err
		case s.ctx.Err() != nil:
			return nil, s.ctx.Err()
		}
		return nil, Errorf(Unavailable, "the call broke off: %v", err)
	}
	// The status is in the trailers, or with the headers when the
	// server had nothing else to say.
	status, message := s.resp.Trailer.Get("Grpc-Status"), s.resp.Trailer.Get("Grpc-Message")
	if status == "" {
		status, message = s.resp.Header.Get("Grpc-Status"), s.resp.Header.Get("Grpc-Message")
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return nil, Errorf(Unknown, "the call ended without a status")
	}
	if code != OK {
		return nil, &Error{Code: code, Message: decodeMessage(message)}
	}
	s.done = true
	return nil, io.EOF
}

// Close ends the call, whatever state it's in.
func (s *ClientStream) Close() {
	s.body.Close()
	s.cancel()
}

// Unary calls a method with one request and one response.
func (c *Client) Unary(ctx context.Context, method string, req []byte) ([]byte, error) {
	s := c.Stream(ctx, method)
	defer s.Close()
	// A failed send is a call the server ended early: Recv has why.
	if err := s.Send(req); err == nil {
		s.CloseSend()
	}
	resp, err := s.Recv()
	if err == io.EOF {
		return nil, Errorf(Internal, "%s ended without a response", method)
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.Recv(); err != io.EOF {
		if err == nil {
			err = Errorf(Internal, "%s sent more than one response", method)
		}
		return nil, err
	}
	return resp, nil
}
