package v2rayhttpupgrade

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type upgradeCapture struct{ received chan []byte }

func (h upgradeCapture) NewConnectionEx(_ context.Context, conn net.Conn, _, _ M.Socksaddr, _ N.CloseHandlerFunc) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	data := make([]byte, 64)
	n, _ := io.ReadFull(conn, data)
	h.received <- data[:n]
}

// A pipelined authentication packet may already be in net/http's reader when Hijack returns.
func TestUpgradePreservesBufferedPayload(t *testing.T) {
	capture := upgradeCapture{received: make(chan []byte, 1)}
	server, err := NewServer(t.Context(), log.NewNOPFactory().Logger(), option.V2RayHTTPUpgradeOptions{Path: "/upgrade"}, nil, capture)
	if err != nil {
		t.Fatal(err)
	}
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	payload := bytes.Repeat([]byte("x"), 64)
	writer := &upgradeWriter{conn: conn, reader: bufio.NewReader(io.MultiReader(bytes.NewReader(payload), conn)), header: http.Header{}}
	// Force net/http's buffered state without depending on packet scheduling.
	if _, err = writer.reader.Peek(len(payload)); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "http://test/upgrade", nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	server.ServeHTTP(writer, request)
	select {
	case got := <-capture.received:
		if !bytes.Equal(got, payload) {
			t.Fatalf("upgrade lost buffered payload: got %d bytes", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade blocked")
	}
}

type upgradeWriter struct {
	conn   net.Conn
	reader *bufio.Reader
	header http.Header
}

func (w *upgradeWriter) Header() http.Header         { return w.header }
func (w *upgradeWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *upgradeWriter) WriteHeader(int)             {}
func (w *upgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(w.reader, bufio.NewWriter(io.Discard)), nil
}

func TestUpgradeRejectsRealWebSocket(t *testing.T) {
	server, err := NewServer(t.Context(), log.NewNOPFactory().Logger(), option.V2RayHTTPUpgradeOptions{Path: "/"}, nil, upgradeCapture{})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://test/", strings.NewReader(""))
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "invalid")
	writer := httptest.NewRecorder()
	server.ServeHTTP(writer, req)
	if writer.Code != 404 {
		t.Fatal("real WebSocket was accepted")
	}
}
