package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

var fastKeepalive = Keepalive{PingInterval: 50 * time.Millisecond, PongWait: 300 * time.Millisecond}

func dialSignaling(t *testing.T) *websocket.Conn {
	t.Helper()
	s := NewSignalingServer(NewDevTokenVerifier(true, nil), nil, ICEConfig{})
	s.keepalive = fastKeepalive
	srv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// An idle but healthy client (one that answers pings, as browsers do) must
// stay connected well past pongWait.
func TestKeepalivePingsIdleClientAndKeepsItConnected(t *testing.T) {
	conn := dialSignaling(t)

	var pings atomic.Int32
	conn.SetPingHandler(func(data string) error {
		pings.Add(1)
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})

	readErr := make(chan error, 1)
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				readErr <- err
				return
			}
		}
	}()

	select {
	case err := <-readErr:
		t.Fatalf("connection closed while idle: %v", err)
	case <-time.After(4 * fastKeepalive.PongWait):
	}
	if pings.Load() < 3 {
		t.Fatalf("expected several pings, got %d", pings.Load())
	}
}

// A client that stops answering is dropped once pongWait passes.
func TestKeepaliveDropsUnresponsiveClient(t *testing.T) {
	conn := dialSignaling(t)
	conn.SetPingHandler(func(string) error { return nil }) // never pong

	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(5 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("server did not drop the unresponsive client (closed after %v: %v)", elapsed, err)
			}
			return
		}
	}
}
