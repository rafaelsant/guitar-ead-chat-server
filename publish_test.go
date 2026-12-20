package main

import (
	"context"
	"testing"
)

type fakePublisher struct{ urls []string }

func (f *fakePublisher) PublishServerURL(ctx context.Context, wsURL string) error {
	f.urls = append(f.urls, wsURL)
	return nil
}

func TestPublishServerURL(t *testing.T) {
	ctx := context.Background()
	p := &fakePublisher{}
	if err := PublishServerURL(ctx, p, "https://example.com/ws"); err == nil {
		t.Error("expected an error for a non-WebSocket URL")
	}
	if err := PublishServerURL(ctx, nil, "wss://example.com/ws"); err == nil {
		t.Error("expected an error without a publisher")
	}
	if err := PublishServerURL(ctx, p, "wss://example.com/ws"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.urls) != 1 || p.urls[0] != "wss://example.com/ws" {
		t.Errorf("publisher got %v", p.urls)
	}
}
