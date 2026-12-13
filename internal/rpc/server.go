package rpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A ServerStream is one call as its handler sees it.
type ServerStream struct {
	ctx    context.Context
	r      *http.Request
	w      http.ResponseWriter
	rc     *http.ResponseController
	sendMu sync.Mutex
}

// Context ends when the call does: the client went away, or its
// deadline passed.
func (s *ServerStream) Context() context.Context { return s.ctx }

// Recv returns the client's next message, io.EOF after its last.
func (s *ServerStream) Recv() ([]byte, error) {
	msg, err := unframe(s.r.Body)
	if err != nil && err != io.EOF && s.ctx.Err() != nil {
		return nil, s.ctx.Err()
	}
	return msg, err
}

// Send sends a message now.
func (s *ServerStream) Send(msg []byte) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := frame(s.w, msg); err != nil {
		return err
	}
	return s.rc.Flush()
}

// A Handler serves one call. What it returns is the call's status.
type Handler func(s *ServerStream) error

// A Caller is what a call brought to say who it's from, either of
// which may be missing.
type Caller struct {
	// Token is what came as "authorization: Bearer <token>".
	Token string
	// Cert is the certificate the connection proved, with ClientCA.
	Cert *x509.Certificate
}

// A Server is an http.Handler serving gRPC methods.
type Server struct {
	// Auth, when set, decides whether a call of method goes ahead: its
	// error is the call's status, and its context is the handler's.
	Auth func(ctx context.Context, method string, c Caller) (context.Context, error)
	// ClientCA, when set, is a file of PEM certificates. Served with
	// TLS, a connection then has to bring a certificate one of them
	// signed.
	ClientCA string
	// Log, when set, hears what net/http says of connections that go
	// wrong, a line at a time.
	Log      func(format string, args ...any)
	handlers map[string]Handler
}

// logWriter hands net/http's log lines to a Server's Log.
type logWriter func(format string, args ...any)

func (w logWriter) Write(p []byte) (int, error) {
	w("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// Handle serves method, a path like /package.Service/Method.
func (s *Server) Handle(method string, h Handler) {
	if s.handlers == nil {
		s.handlers = map[string]Handler{}
	}
	s.handlers[method] = h
}

// Methods are the methods the server has, sorted.
func (s *Server) Methods() []string {
	out := make([]string, 0, len(s.handlers))
	for m := range s.handlers {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// Unary serves a method with one request and one response.
func (s *Server) Unary(method string, f func(ctx context.Context, req []byte) ([]byte, error)) {
	s.Handle(method, func(st *ServerStream) error {
		req, err := st.Recv()
		if err == io.EOF {
			return Errorf(InvalidArgument, "the call has no request")
		}
		if err != nil {
			return err
		}
		resp, err := f(st.Context(), req)
		if err != nil {
			return err
		}
		return st.Send(resp)
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor != 2 || !strings.HasPrefix(r.Header.Get("Content-Type"), contentType) {
		http.Error(w, "this is a gRPC server (Remote Execution API v2): it takes HTTP/2 POSTs of application/grpc", http.StatusUnsupportedMediaType)
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Add("Trailer", "Grpc-Status")
	h.Add("Trailer", "Grpc-Message")
	ctx := r.Context()
	if d, ok := timeout(r.Header.Get("Grpc-Timeout")); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	st := &ServerStream{ctx: ctx, r: r, w: w, rc: http.NewResponseController(w)}
	var err error
	if s.Auth != nil && r.Method == http.MethodPost {
		if c, aerr := s.Auth(ctx, r.URL.Path, caller(r)); aerr != nil {
			err = aerr
		} else {
			st.ctx = c
		}
	}
	switch handler := s.handlers[r.URL.Path]; {
	case err != nil:
	case r.Method != http.MethodPost:
		err = Errorf(Unimplemented, "gRPC calls are POSTs")
	case handler == nil:
		err = Errorf(Unimplemented, "%s isn't a method here", r.URL.Path)
	default:
		err = handler(st)
	}
	code, msg := Code(err), ""
	if err != nil {
		msg = err.Error()
		var e *Error
		if errors.As(err, &e) {
			msg = e.Message
		}
	}
	h.Set("Grpc-Status", strconv.Itoa(code))
	if msg != "" {
		h.Set("Grpc-Message", encodeMessage(msg))
	}
}

func caller(r *http.Request) Caller {
	var c Caller
	c.Token, _ = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	// Verified chains, not peer certificates: those are whatever the
	// client sent.
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
		c.Cert = r.TLS.VerifiedChains[0][0]
	}
	return c
}

// pool reads a file of PEM certificates.
func pool(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", file)
	}
	return p, nil
}

// Serve serves gRPC on l until ctx is done: with TLS when cert and key
// name a certificate's files, in plaintext HTTP/2 otherwise.
func (s *Server) Serve(ctx context.Context, l net.Listener, cert, key string) error {
	hs := &http.Server{
		Handler:     s,
		Protocols:   protocols(cert != ""),
		HTTP2:       pings,
		BaseContext: func(net.Listener) context.Context { return ctx },
		// A connection has this long to say what it wants; calls
		// themselves run as long as they do.
		ReadHeaderTimeout: 30 * time.Second,
	}
	if s.Log != nil {
		hs.ErrorLog = log.New(logWriter(s.Log), "", 0)
	}
	if s.ClientCA != "" {
		if cert == "" {
			return errors.New("client certificates take TLS: a certificate and a key to serve with")
		}
		cas, err := pool(s.ClientCA)
		if err != nil {
			return err
		}
		hs.TLSConfig = &tls.Config{ClientCAs: cas, ClientAuth: tls.RequireAndVerifyClientCert}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			hs.Close()
		case <-done:
		}
	}()
	defer close(done)
	var err error
	if cert != "" {
		err = hs.ServeTLS(l, cert, key)
	} else {
		err = hs.Serve(l)
	}
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
