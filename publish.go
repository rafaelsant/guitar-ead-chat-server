package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ServerURLPublisher is the server discovery port: it tells the web app where
// this server's WebSocket endpoint lives. Needed when the server sits behind a
// Cloudflare quick tunnel, whose random hostname changes on restart.
// Adapter: FirestoreServerURLPublisher (firebase.go), writing config/server.wsUrl.
type ServerURLPublisher interface {
	PublishServerURL(ctx context.Context, wsURL string) error
}

// PublishServerURL checks wsURL and hands it to the publisher. A nil publisher
// means the server has no credentials to write anywhere.
func PublishServerURL(ctx context.Context, p ServerURLPublisher, wsURL string) error {
	if !strings.HasPrefix(wsURL, "wss://") && !strings.HasPrefix(wsURL, "ws://") {
		return fmt.Errorf("PUBLIC_WS_URL %q must start with wss:// or ws://", wsURL)
	}
	if p == nil {
		return errors.New("no Firebase credentials to write config/server")
	}
	return p.PublishServerURL(ctx, wsURL)
}
