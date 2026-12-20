package main

import (
	"context"
	"errors"
	"strings"
)

// TokenVerifier is the identity port: it turns the token a client sends in
// "join" into a verified user. Adapters: FirebaseTokenVerifier (firebase.go)
// and DevTokenVerifier (below), which wraps another verifier.
type TokenVerifier interface {
	VerifyToken(ctx context.Context, token string) (*UserProfile, error)
}

type UserProfile struct {
	UID         string
	DisplayName string
	Email       string
	// IsDevUser is true for dev-token-{uid} logins, which skip room membership checks.
	IsDevUser bool
}

// DevTokenVerifier handles the local development bypass: in dev mode a token
// of the form dev-token-{uid} logs in as {uid}. Any other token goes to Next,
// the real identity provider (nil when none could be set up).
type DevTokenVerifier struct {
	DevMode bool
	Next    TokenVerifier
}

func NewDevTokenVerifier(devMode bool, next TokenVerifier) *DevTokenVerifier {
	return &DevTokenVerifier{DevMode: devMode, Next: next}
}

func (d *DevTokenVerifier) VerifyToken(ctx context.Context, token string) (*UserProfile, error) {
	if strings.HasPrefix(token, "dev-token-") {
		if d.DevMode {
			userId := strings.TrimPrefix(token, "dev-token-")
			if userId == "" {
				return nil, errors.New("dev token is missing a uid")
			}
			return &UserProfile{
				UID:         userId,
				DisplayName: "Dev User " + userId,
				Email:       userId + "@example.com",
				IsDevUser:   true,
			}, nil
		}
		return nil, errors.New("dev tokens are only allowed in dev mode")
	}

	if d.Next == nil {
		return nil, errors.New("firebase authentication client is not initialized")
	}
	return d.Next.VerifyToken(ctx, token)
}
