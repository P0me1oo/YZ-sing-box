package trojan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type fragmentedAuthConn struct {
	reader   *bytes.Reader
	fragment int
	closed   bool
}

func (c *fragmentedAuthConn) Read(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.fragment > 0 && len(p) > c.fragment {
		p = p[:c.fragment]
	}
	return c.reader.Read(p)
}

func (c *fragmentedAuthConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *fragmentedAuthConn) Close() error                     { c.closed = true; return nil }
func (c *fragmentedAuthConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *fragmentedAuthConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *fragmentedAuthConn) SetDeadline(time.Time) error      { return nil }
func (c *fragmentedAuthConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fragmentedAuthConn) SetWriteDeadline(time.Time) error { return nil }

type authCapture struct {
	user        int
	destination M.Socksaddr
	payload     []byte
	err         error
	called      bool
}

func (h *authCapture) NewConnectionEx(
	ctx context.Context,
	conn net.Conn,
	_ M.Socksaddr,
	destination M.Socksaddr,
	_ N.CloseHandlerFunc,
) {
	defer conn.Close()
	h.called = true
	h.user, _ = auth.UserFromContext[int](ctx)
	h.destination = destination
	h.payload, h.err = io.ReadAll(conn)
}

func (h *authCapture) NewPacketConnectionEx(
	ctx context.Context,
	conn N.PacketConn,
	_ M.Socksaddr,
	_ M.Socksaddr,
	_ N.CloseHandlerFunc,
) {
	defer conn.Close()
	h.called = true
	h.user, _ = auth.UserFromContext[int](ctx)
	packet := buf.NewPacket()
	defer packet.Release()
	h.destination, h.err = conn.ReadPacket(packet)
	h.payload = append([]byte{}, packet.Bytes()...)
}

func trojanRequest(t *testing.T, credential string, command byte, destination M.Socksaddr, payload []byte) []byte {
	t.Helper()
	var request bytes.Buffer
	key := Key(credential)
	request.Write(key[:])
	request.Write(CRLF)
	request.WriteByte(command)
	if err := M.SocksaddrSerializer.WriteAddrPort(&request, destination); err != nil {
		t.Fatal(err)
	}
	request.Write(CRLF)
	if command == CommandUDP {
		if err := M.SocksaddrSerializer.WriteAddrPort(&request, destination); err != nil {
			t.Fatal(err)
		}
		request.Write([]byte{byte(len(payload) >> 8), byte(len(payload))})
		request.Write(CRLF)
	}
	request.Write(payload)
	return request.Bytes()
}

func TestServiceFragmentedAuthentication(t *testing.T) {
	t.Parallel()
	destination := M.ParseSocksaddr("audit.example:443")
	payload := []byte("payload-must-not-be-consumed-as-authentication")
	for _, command := range []byte{CommandTCP, CommandUDP} {
		for _, fragment := range []int{1, 2, 7, 55, 56, 4096} {
			t.Run(fmt.Sprintf("command-%d/fragment-%d", command, fragment), func(t *testing.T) {
				handler, fallback := new(authCapture), new(authCapture)
				service := NewService[int](handler, fallback, logger.NOP())
				if err := service.UpdateUsers([]int{42}, []string{"fragmented-test-credential"}); err != nil {
					t.Fatal(err)
				}
				conn := &fragmentedAuthConn{
					reader: bytes.NewReader(trojanRequest(
						t, "fragmented-test-credential", command, destination, payload,
					)),
					fragment: fragment,
				}
				err := service.NewConnection(t.Context(), conn, M.Socksaddr{}, nil)
				if err != nil || !handler.called || fallback.called {
					t.Fatalf("fragmented valid request misclassified: error=%v accepted=%v fallback=%v",
						err, handler.called, fallback.called)
				}
				if handler.err != nil || handler.user != 42 || handler.destination != destination ||
					!bytes.Equal(handler.payload, payload) || !conn.closed {
					t.Fatalf("request was not preserved: user=%d destination=%v bytes=%d error=%v closed=%v",
						handler.user, handler.destination, len(handler.payload), handler.err, conn.closed)
				}
			})
		}
	}
}

func TestServiceInvalidAuthenticationAndFallback(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{name: "wrong key", payload: trojanRequest(
			t, "wrong-test-credential", CommandTCP, M.ParseSocksaddr("audit.example:443"), []byte("payload"),
		)},
		{name: "short ordinary request", payload: []byte("GET / HTTP/1.0\r\n\r\n")},
	} {
		for _, enableFallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fallback-%t", test.name, enableFallback), func(t *testing.T) {
				handler, fallback := new(authCapture), new(authCapture)
				var fallbackHandler N.TCPConnectionHandlerEx
				if enableFallback {
					fallbackHandler = fallback
				}
				service := NewService[int](handler, fallbackHandler, logger.NOP())
				if err := service.UpdateUsers([]int{42}, []string{"valid-test-credential"}); err != nil {
					t.Fatal(err)
				}
				conn := &fragmentedAuthConn{reader: bytes.NewReader(test.payload), fragment: 7}
				err := service.NewConnection(t.Context(), conn, M.Socksaddr{}, nil)
				if handler.called {
					t.Fatal("invalid request authenticated")
				}
				if !enableFallback {
					if err == nil {
						t.Fatal("invalid request without fallback succeeded")
					}
					return
				}
				if err != nil || !fallback.called || !bytes.Equal(fallback.payload, test.payload) || !conn.closed {
					t.Fatalf("fallback did not receive the original request: error=%v called=%v bytes=%d",
						err, fallback.called, len(fallback.payload))
				}
			})
		}
	}
}

func TestServiceTruncatedAuthenticationReturns(t *testing.T) {
	t.Parallel()
	for _, size := range []int{0, 1, KeyLength - 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			conn, peer := net.Pipe()
			defer conn.Close()
			defer peer.Close()
			handler := new(authCapture)
			service := NewService[int](handler, nil, logger.NOP())
			done := make(chan error, 1)
			go func() {
				err := service.NewConnection(t.Context(), conn, M.Socksaddr{}, nil)
				_ = conn.Close()
				done <- err
			}()
			if _, err := peer.Write(bytes.Repeat([]byte("a"), size)); err != nil {
				t.Fatal(err)
			}
			_ = peer.Close()
			select {
			case err := <-done:
				if err == nil || handler.called {
					t.Fatal("truncated request authenticated")
				}
				if size == 0 && !errors.Is(err, io.EOF) {
					t.Fatalf("empty connection lost EOF: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("truncated peer left authentication blocked")
			}
		})
	}
}

type shortHTTPFallback struct {
	request []byte
	done    chan error
}

func (h shortHTTPFallback) NewConnectionEx(
	_ context.Context,
	conn net.Conn,
	_ M.Socksaddr,
	_ M.Socksaddr,
	_ N.CloseHandlerFunc,
) {
	defer conn.Close()
	received := make([]byte, len(h.request))
	_, err := io.ReadFull(conn, received)
	if err == nil && !bytes.Equal(received, h.request) {
		err = errors.New("fallback changed the short request")
	}
	if err == nil {
		_, err = conn.Write([]byte("HTTP/1.0 200 OK\r\n\r\nok"))
	}
	h.done <- err
}

func TestServiceShortHTTPFallsBackWithoutEOF(t *testing.T) {
	t.Parallel()
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	request := []byte("GET / HTTP/1.0\r\n\r\n")
	fallback := shortHTTPFallback{request: request, done: make(chan error, 1)}
	handler := new(authCapture)
	service := NewService[int](handler, fallback, logger.NOP())
	done := make(chan error, 1)
	go func() {
		done <- service.NewConnection(t.Context(), conn, M.Socksaddr{}, nil)
	}()
	if err := peer.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(request); err != nil {
		t.Fatal(err)
	}
	// The peer remains open and waits for the HTTP response.
	response, err := io.ReadAll(peer)
	if err != nil || string(response) != "HTTP/1.0 200 OK\r\n\r\nok" {
		t.Fatalf("short HTTP request stalled instead of falling back: response=%q error=%v", response, err)
	}
	if err := <-fallback.done; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || handler.called {
		t.Fatalf("fallback completion error=%v authenticated=%v", err, handler.called)
	}
}
