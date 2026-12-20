package main

import (
	"context"
	"log"
	"time"

	"github.com/gorilla/websocket"
)

// Cloudflare tunnels (and some NATs and browsers) close a WebSocket that
// carries no traffic for about two minutes. Once a call is up, media flows
// over WebRTC and the signaling socket goes quiet, so the server pings it.
// Browsers answer pings on their own; the client needs no code for this.
type Keepalive struct {
	PingInterval time.Duration
	PongWait     time.Duration // reads fail if nothing arrives for this long
}

func DefaultKeepalive() Keepalive {
	return Keepalive{PingInterval: 25 * time.Second, PongWait: 60 * time.Second}
}

const keepaliveWriteWait = 10 * time.Second

// Start pings conn every PingInterval until ctx is done, and makes reads fail
// if nothing (pong or message) arrives within PongWait, so a dead peer is
// noticed instead of holding its room slot forever.
func (k Keepalive) Start(ctx context.Context, conn *websocket.Conn) {
	k.Extend(conn)
	conn.SetPongHandler(func(string) error { return k.Extend(conn) })

	go func() {
		ticker := time.NewTicker(k.PingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// WriteControl may run concurrently with other writers.
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(keepaliveWriteWait)); err != nil {
					log.Printf("[Signaling] Keepalive ping failed: %v", err)
					return
				}
			}
		}
	}()
}

// Extend pushes the read deadline forward; call it whenever the peer is heard.
func (k Keepalive) Extend(conn *websocket.Conn) error {
	return conn.SetReadDeadline(time.Now().Add(k.PongWait))
}
