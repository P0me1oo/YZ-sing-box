package v2rayhttp

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

type closeReader struct {
	io.Reader
	closed atomic.Bool
}

func (r *closeReader) Close() error { r.closed.Store(true); return nil }

func TestHTTP2LateSetup(t *testing.T) {
	for range 100 {
		conn := NewLateHTTPConn(io.Discard, nil)
		done := make(chan error, 1)
		go func() {
			data, err := io.ReadAll(conn)
			if err == nil && string(data) != "response" {
				err = errors.New("lost response")
			}
			done <- err
		}()
		conn.Setup(strings.NewReader("response"), nil)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
}

func TestHTTP2CloseBeforeSetup(t *testing.T) {
	conn := NewLateHTTPConn(io.Discard, nil)
	done := make(chan error, 1)
	go func() { _, err := conn.Read(make([]byte, 1)); done <- err }()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("read after close: %v", err)
	}
	reader := &closeReader{Reader: strings.NewReader("late")}
	conn.Setup(reader, nil)
	if !reader.closed.Load() {
		t.Fatal("late response body leaked")
	}
}

func TestHTTP2SetupError(t *testing.T) {
	conn := NewLateHTTPConn(io.Discard, nil)
	expected := errors.New("handshake failed")
	conn.Setup(nil, expected)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, expected) {
		t.Fatalf("lost setup error: %v", err)
	}
	conn.Close()
}
