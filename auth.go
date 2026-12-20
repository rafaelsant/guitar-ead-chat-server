package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

type Authenticator struct {
	firebaseApp *firebase.App
	authClient  *auth.Client
	useDevMode  bool
	// credentialed is false when the app fell back to option.WithoutAuthentication.
	// ID tokens can still be verified, but Firestore can't be read.
	credentialed bool
}

type UserProfile struct {
	UID         string
	DisplayName string
	Email       string
	// IsDevUser is true for dev-token-{uid} logins, which skip room membership checks.
	IsDevUser bool
}

func NewAuthenticator(ctx context.Context, serviceAccountKeyPath string, useDevMode bool) (*Authenticator, error) {
	var app *firebase.App
	var err error
	config := &firebase.Config{ProjectID: "guitar-ead-chat"}

	if serviceAccountKeyPath != "" {
		opt := option.WithCredentialsFile(serviceAccountKeyPath)
		app, err = firebase.NewApp(ctx, config, opt)
	} else {
		// Try initializing with Application Default Credentials first
		app, err = firebase.NewApp(ctx, config)
	}

	credentialed := err == nil
	var client *auth.Client
	if err == nil {
		client, err = app.Auth(ctx)
	}

	// If initialization failed (e.g. no default credentials found when creating Auth client)
	if err != nil {
		// Fallback to unauthenticated app (sufficient for locally verifying ID tokens via public keys)
		credentialed = false
		app, err = firebase.NewApp(ctx, config, option.WithoutAuthentication())
		if err == nil {
			client, err = app.Auth(ctx)
		}
	}

	if err != nil {
		if useDevMode {
			return &Authenticator{useDevMode: true}, nil
		}
		return nil, err
	}

	return &Authenticator{
		firebaseApp:  app,
		authClient:   client,
		useDevMode:   useDevMode,
		credentialed: credentialed,
	}, nil
}

// NewRoomAccessChecker returns a Firestore-backed membership checker, or an
// error when the server has no credentials that can read Firestore.
func (a *Authenticator) NewRoomAccessChecker(ctx context.Context) (RoomAccessChecker, error) {
	if a.firebaseApp == nil || !a.credentialed {
		return nil, errors.New("no Firebase credentials: pass -firebase-credentials or set FIREBASE_CREDENTIALS / GOOGLE_APPLICATION_CREDENTIALS")
	}
	client, err := a.firebaseApp.Firestore(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating firestore client: %w", err)
	}
	return NewFirestoreRoomAccess(client), nil
}

func (a *Authenticator) VerifyToken(ctx context.Context, idToken string) (*UserProfile, error) {
	if strings.HasPrefix(idToken, "dev-token-") {
		if a.useDevMode {
			userId := strings.TrimPrefix(idToken, "dev-token-")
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

	if a.authClient == nil {
		return nil, errors.New("firebase authentication client is not initialized")
	}

	token, err := a.authClient.VerifyIDToken(ctx, idToken)
	if err != nil {
		return nil, err
	}

	email, _ := token.Claims["email"].(string)
	name, _ := token.Claims["name"].(string)

	return &UserProfile{
		UID:         token.UID,
		DisplayName: name,
		Email:       email,
	}, nil
}
