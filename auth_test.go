package main

import (
	"context"
	"testing"
)

func TestDevAuthenticator(t *testing.T) {
	ctx := context.Background()
	auth, err := NewAuthenticator(ctx, "", true)
	if err != nil {
		t.Fatalf("Expected no error when creating Dev Authenticator, got %v", err)
	}

	profile, err := auth.VerifyToken(ctx, "dev-token-testuser")
	if err != nil {
		t.Fatalf("Expected successful verification of dev-token, got %v", err)
	}

	if profile.UID != "testuser" {
		t.Errorf("Expected UID 'testuser', got '%s'", profile.UID)
	}
	if profile.DisplayName != "Dev User testuser" {
		t.Errorf("Expected DisplayName 'Dev User testuser', got '%s'", profile.DisplayName)
	}

	_, err = auth.VerifyToken(ctx, "invalid-token")
	if err == nil {
		t.Error("Expected error for invalid dev token, got nil")
	}
}
