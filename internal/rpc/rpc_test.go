package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, s *Server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("can't listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, l, "", "") }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return "grpc://" + l.Addr().String()
}

func TestCalls(t *testing.T) {
	s := &Server{}
	s.Unary("/t.T/Echo", func(ctx context.Context, req []byte) ([]byte, error) {
		return append([]byte("echo "), req...), nil
	})
	s.Unary("/t.T/Fail", func(ctx context.Context, req []byte) ([]byte, error) {
		return nil, Errorf(NotFound, "no %s: 100%% gone\nand more ü", req)
	})
	s.Unary("/t.T/Plain", func(ctx context.Context, req []byte) ([]byte, error) {
		return nil, errors.New("plain")
	})
	s.Handle("/t.T/Count", func(st *ServerStream) error {
		req, err := st.Recv()
		if err != nil {
			return err
		}
		for i := 0; i < len(req); i++ {
			if err := st.Send([]byte(fmt.Sprint(i))); err != nil {
				return err
			}
		}
		return nil
	})
	s.Handle("/t.T/Sum", func(st *ServerStream) error {
		n := 0
		for {
			msg, err := st.Recv()
			if err == io.EOF {
				return st.Send([]byte(fmt.Sprint(n)))
			}
			if err != nil {
				return err
			}
			n += len(msg)
		}
	})
	// Both ways at once: an answer to each message as it comes.
	s.Handle("/t.T/Chat", func(st *ServerStream) error {
		if err := st.Send([]byte("hello")); err != nil {
			return err
		}
		for {
			msg, err := st.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := st.Send(bytes.ToUpper(msg)); err != nil {
				return err
			}
		}
	})
	s.Handle("/t.T/Wait", func(st *ServerStream) error {
		<-st.Context().Done()
		return st.Context().Err()
	})
	c, err := Dial(serve(t, s), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx := context.Background()

	if got, err := c.Unary(ctx, "/t.T/Echo", []byte("hi")); err != nil || string(got) != "echo hi" {
		t.Errorf("Echo = %q, %v", got, err)
	}
	big := bytes.Repeat([]byte("x"), 3<<20)
	if got, err := c.Unary(ctx, "/t.T/Echo", big); err != nil || len(got) != len(big)+5 {
		t.Errorf("Echo of 3 MiB = %d bytes, %v", len(got), err)
	}
	if got, err := c.Unary(ctx, "/t.T/Echo", nil); err != nil || string(got) != "echo " {
		t.Errorf("Echo of nothing = %q, %v", got, err)
	}
	_, err = c.Unary(ctx, "/t.T/Fail", []byte("thing"))
	var e *Error
	if !errors.As(err, &e) || e.Code != NotFound || e.Message != "no thing: 100% gone\nand more ü" {
		t.Errorf("Fail = %v", err)
	}
	if _, err = c.Unary(ctx, "/t.T/Plain", nil); Code(err) != Unknown || !strings.Contains(err.Error(), "plain") {
		t.Errorf("Plain = %v", err)
	}
	if _, err = c.Unary(ctx, "/t.T/Nope", nil); Code(err) != Unimplemented {
		t.Errorf("Nope = %v", err)
	}

	st := c.Stream(ctx, "/t.T/Count")
	st.Send([]byte("abc"))
	st.CloseSend()
	var got []string
	for {
		msg, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(msg))
	}
	st.Close()
	if strings.Join(got, ",") != "0,1,2" {
		t.Errorf("Count = %v", got)
	}

	st = c.Stream(ctx, "/t.T/Sum")
	for i := 0; i < 100; i++ {
		if err := st.Send(make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	st.CloseSend()
	if msg, err := st.Recv(); err != nil || string(msg) != "100000" {
		t.Errorf("Sum = %q, %v", msg, err)
	}
	if _, err := st.Recv(); err != io.EOF {
		t.Errorf("after Sum: %v", err)
	}
	st.Close()

	st = c.Stream(ctx, "/t.T/Chat")
	if msg, err := st.Recv(); err != nil || string(msg) != "hello" {
		t.Fatalf("Chat's greeting = %q, %v", msg, err)
	}
	for _, w := range []string{"one", "two", "three"} {
		if err := st.Send([]byte(w)); err != nil {
			t.Fatal(err)
		}
		if msg, err := st.Recv(); err != nil || string(msg) != strings.ToUpper(w) {
			t.Fatalf("Chat(%s) = %q, %v", w, msg, err)
		}
	}
	st.CloseSend()
	if _, err := st.Recv(); err != io.EOF {
		t.Errorf("after Chat: %v", err)
	}
	st.Close()

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := c.Unary(short, "/t.T/Wait", nil); Code(err) != DeadlineExceeded {
		t.Errorf("Wait = %v", err)
	}
}

func TestAuth(t *testing.T) {
	type who struct{}
	s := &Server{Auth: func(ctx context.Context, method string, c Caller) (context.Context, error) {
		switch {
		case c.Cert != nil:
			return nil, errors.New("a certificate without TLS")
		case c.Token != "s3cret":
			return nil, Errorf(Unauthenticated, "no")
		case method == "/t.T/Closed":
			return nil, Errorf(PermissionDenied, "not that one")
		}
		return context.WithValue(ctx, who{}, "them"), nil
	}}
	echo := func(ctx context.Context, req []byte) ([]byte, error) {
		name, _ := ctx.Value(who{}).(string)
		return append(req, name...), nil
	}
	s.Unary("/t.T/Echo", echo)
	s.Unary("/t.T/Closed", echo)
	addr := serve(t, s)
	for _, tt := range []struct {
		token, method string
		want          int
	}{
		{"", "/t.T/Echo", Unauthenticated},
		{"wrong", "/t.T/Echo", Unauthenticated},
		{"s3cret", "/t.T/Echo", OK},
		{"s3cret", "/t.T/Closed", PermissionDenied},
		// Who isn't let in doesn't learn what's here.
		{"wrong", "/t.T/Nothing", Unauthenticated},
		{"s3cret", "/t.T/Nothing", Unimplemented},
	} {
		c, err := Dial(addr, Options{Token: tt.token})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Unary(context.Background(), tt.method, []byte("x"))
		if Code(err) != tt.want {
			t.Errorf("token %q, %s: %v, want %s", tt.token, tt.method, err, CodeName(tt.want))
		}
		if err == nil && string(got) != "xthem" {
			t.Errorf("the handler's context: %q", got)
		}
		c.Close()
	}
}

func TestDial(t *testing.T) {
	for _, bad := range []string{"host:1", "http://host:1", "grpc://", "grpc://host:1/path"} {
		if _, err := Dial(bad, Options{}); err == nil {
			t.Errorf("Dial(%q) worked", bad)
		}
	}
	c, err := Dial("grpc://127.0.0.1:1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Unary(context.Background(), "/t.T/Echo", nil); Code(err) != Unavailable {
		t.Errorf("a server that isn't there: %v", err)
	}
}

func TestMessages(t *testing.T) {
	for _, s := range []string{"", "plain", "100% of\nit ü", "%zz"} {
		if got := decodeMessage(encodeMessage(s)); got != s {
			t.Errorf("%q came back %q", s, got)
		}
	}
	for s, want := range map[string]time.Duration{"5S": 5 * time.Second, "100m": 100 * time.Millisecond, "2H": 2 * time.Hour} {
		if got, ok := timeout(s); !ok || got != want {
			t.Errorf("timeout(%q) = %v, %v", s, got, ok)
		}
	}
	for _, bad := range []string{"", "5", "S", "5x", "-1S"} {
		if _, ok := timeout(bad); ok {
			t.Errorf("timeout(%q) parsed", bad)
		}
	}
}

// A call whose request is still open ends when its context does.
func TestCancel(t *testing.T) {
	s := &Server{}
	gone := make(chan error, 1)
	s.Handle("/t.T/Wait", func(st *ServerStream) error {
		if _, err := st.Recv(); err != nil {
			return err
		}
		<-st.Context().Done()
		gone <- st.Context().Err()
		return st.Context().Err()
	})
	c, err := Dial(serve(t, s), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	st := c.Stream(ctx, "/t.T/Wait")
	defer st.Close()
	if err := st.Send([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		_, err := st.Recv()
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Recv after the cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Recv didn't return when the context was canceled")
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the server never heard the call was over")
	}
}
