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

func TestDevTokenRejectedOutsideDevMode(t *testing.T) {
	ctx := context.Background()
	// Build the authenticator directly so the test needs no Firebase credentials.
	a := &Authenticator{useDevMode: false}
	if _, err := a.VerifyToken(ctx, "dev-token-teacher"); err == nil {
		t.Fatal("dev tokens must be refused when dev mode is off")
	}
}

func TestDevTokenMarksDevUserAndNeedsUID(t *testing.T) {
	ctx := context.Background()
	a := &Authenticator{useDevMode: true}
	profile, err := a.VerifyToken(ctx, "dev-token-teacher")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !profile.IsDevUser {
		t.Error("dev-token login should be marked IsDevUser")
	}
	if _, err := a.VerifyToken(ctx, "dev-token-"); err == nil {
		t.Error("dev token with empty uid should be refused")
	}
}

func TestNoRoomAccessCheckerWithoutCredentials(t *testing.T) {
	a := &Authenticator{useDevMode: true}
	if _, err := a.NewRoomAccessChecker(context.Background()); err == nil {
		t.Fatal("expected an error when there are no Firebase credentials")
	}
}
