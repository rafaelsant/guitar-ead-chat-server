package main

import (
	"context"
	"errors"
	"testing"
)

// fakeVerifier stands in for a real identity provider (Firebase or another).
type fakeVerifier struct {
	profile *UserProfile
	err     error
	tokens  []string
}

func (f *fakeVerifier) VerifyToken(ctx context.Context, token string) (*UserProfile, error) {
	f.tokens = append(f.tokens, token)
	return f.profile, f.err
}

func TestDevAuthenticator(t *testing.T) {
	ctx := context.Background()
	auth := NewDevTokenVerifier(true, nil)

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
	next := &fakeVerifier{profile: &UserProfile{UID: "teacher"}}
	a := NewDevTokenVerifier(false, next)
	if _, err := a.VerifyToken(ctx, "dev-token-teacher"); err == nil {
		t.Fatal("dev tokens must be refused when dev mode is off")
	}
	if len(next.tokens) != 0 {
		t.Error("a dev token must never reach the real identity provider")
	}
}

func TestDevTokenMarksDevUserAndNeedsUID(t *testing.T) {
	ctx := context.Background()
	a := NewDevTokenVerifier(true, nil)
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

func TestRealTokensGoToIdentityProvider(t *testing.T) {
	ctx := context.Background()
	next := &fakeVerifier{profile: &UserProfile{UID: "student", Email: "s@example.com"}}
	for _, devMode := range []bool{true, false} {
		profile, err := NewDevTokenVerifier(devMode, next).VerifyToken(ctx, "real-id-token")
		if err != nil || profile.UID != "student" || profile.IsDevUser {
			t.Errorf("devMode=%v: got %+v, %v", devMode, profile, err)
		}
	}
	next.err = errors.New("token expired")
	if _, err := NewDevTokenVerifier(false, next).VerifyToken(ctx, "old-token"); err == nil {
		t.Error("expected the provider's error")
	}
}

func TestNoRoomAccessCheckerWithoutCredentials(t *testing.T) {
	var noBackend *FirebaseBackend
	if _, err := noBackend.RoomAccessChecker(context.Background()); err == nil {
		t.Fatal("expected an error when there are no Firebase credentials")
	}
	if _, err := (&FirebaseBackend{}).ServerURLPublisher(context.Background()); err == nil {
		t.Fatal("expected an error when there are no Firebase credentials")
	}
}
