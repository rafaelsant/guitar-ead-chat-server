package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
)

// PublishServerURL writes the server's public WebSocket URL to Firestore
// (config/server.wsUrl) so the web app can find it. Used when the server sits
// behind a Cloudflare quick tunnel, whose random hostname changes on restart.
func (a *Authenticator) PublishServerURL(ctx context.Context, wsURL string) error {
	if !strings.HasPrefix(wsURL, "wss://") && !strings.HasPrefix(wsURL, "ws://") {
		return fmt.Errorf("PUBLIC_WS_URL %q must start with wss:// or ws://", wsURL)
	}
	if a.firebaseApp == nil || !a.credentialed {
		return errors.New("no Firebase credentials to write config/server")
	}
	client, err := a.firebaseApp.Firestore(ctx)
	if err != nil {
		return fmt.Errorf("creating firestore client: %w", err)
	}
	defer client.Close()
	_, err = client.Collection("config").Doc("server").Set(ctx, map[string]interface{}{
		"wsUrl":     wsURL,
		"updatedAt": time.Now(),
	}, firestore.MergeAll)
	if err != nil {
		return fmt.Errorf("writing config/server: %w", err)
	}
	return nil
}
