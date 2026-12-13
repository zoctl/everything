// Package rpc speaks gRPC over net/http's HTTP/2: length-prefixed
// messages in a POST's body and the status in its trailers, which is
// all the protocol is. Messages are bytes; internal/reapi encodes them.
// A gRPC client or server made with grpc-go talks to it.
package rpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The status codes of gRPC.
const (
	OK                 = 0
	Canceled           = 1
	Unknown            = 2
	InvalidArgument    = 3
	DeadlineExceeded   = 4
	NotFound           = 5
	AlreadyExists      = 6
	PermissionDenied   = 7
	ResourceExhausted  = 8
	FailedPrecondition = 9
	Aborted            = 10
	OutOfRange         = 11
	Unimplemented      = 12
	Internal           = 13
	Unavailable        = 14
	DataLoss           = 15
	Unauthenticated    = 16
)

var codeNames = []string{"OK", "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED", "NOT_FOUND",
	"ALREADY_EXISTS", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION", "ABORTED",
	"OUT_OF_RANGE", "UNIMPLEMENTED", "INTERNAL", "UNAVAILABLE", "DATA_LOSS", "UNAUTHENTICATED"}

// CodeName returns a code as gRPC writes it.
func CodeName(code int) string {
	if code >= 0 && code < len(codeNames) {
		return codeNames[code]
	}
	return "CODE_" + strconv.Itoa(code)
}

// An Error is a call that ended with a status other than OK.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return CodeName(e.Code)
	}
	return e.Message + " (" + CodeName(e.Code) + ")"
}

// Errorf returns an Error.
func Errorf(code int, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Code returns err's status code: OK for nil, the context's for a
// context error, Unknown for anything that isn't an Error.
func Code(err error) int {
	var e *Error
	switch {
	case err == nil:
		return OK
	case errors.As(err, &e):
		return e.Code
	case errors.Is(err, context.Canceled):
		return Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return DeadlineExceeded
	}
	return Unknown
}

// MaxSend is the most a message here holds: gRPC's servers and clients
// refuse more than 4 MiB unless told otherwise, so what's bigger goes
// in pieces. MaxRecv is the most one read here takes.
const (
	MaxSend = 2 << 20
	MaxRecv = 64 << 20
)

const contentType = "application/grpc"

// frame writes msg with gRPC's prefix: not compressed, and its length.
func frame(w io.Writer, msg []byte) error {
	buf := make([]byte, 5+len(msg))
	binary.BigEndian.PutUint32(buf[1:], uint32(len(msg)))
	copy(buf[5:], msg)
	_, err := w.Write(buf)
	return err
}

// unframe reads the next message, io.EOF when there's none.
func unframe(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 0 {
		return nil, Errorf(Unimplemented, "the message is compressed, which isn't supported")
	}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxRecv {
		return nil, Errorf(ResourceExhausted, "a message of %d bytes is more than the %d allowed", n, MaxRecv)
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return msg, nil
}

// encodeMessage is a status message as grpc-message carries it:
// percent-encoded outside printable ASCII.
func encodeMessage(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= ' ' && c <= '~' && c != '%' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func decodeMessage(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// timeout reads a grpc-timeout header: digits and a unit.
func timeout(s string) (time.Duration, bool) {
	if len(s) < 2 || len(s) > 9 {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:len(s)-1], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	unit, ok := map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second,
		'm': time.Millisecond, 'u': time.Microsecond, 'n': time.Nanosecond}[s[len(s)-1]]
	return time.Duration(n) * unit, ok
}

// protocols are the HTTP versions gRPC runs over: HTTP/2 with TLS, or
// without it and without an upgrade, as gRPC's plaintext is.
func protocols(tls bool) *http.Protocols {
	p := new(http.Protocols)
	if tls {
		p.SetHTTP2(true)
	} else {
		p.SetUnencryptedHTTP2(true)
	}
	return p
}

// pings keep a quiet connection from being dropped on the way, and find
// one that was: a worker waiting for work, a client for a long action.
var pings = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 20 * time.Second}
