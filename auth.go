package main

import (
	"context"
	"errors"
	"strings"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

type Authenticator struct {
	firebaseApp *firebase.App
	authClient  *auth.Client
	useDevMode  bool
}

type UserProfile struct {
	UID         string
	DisplayName string
	Email       string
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

	var client *auth.Client
	if err == nil {
		client, err = app.Auth(ctx)
	}

	// If initialization failed (e.g. no default credentials found when creating Auth client)
	if err != nil {
		// Fallback to unauthenticated app (sufficient for locally verifying ID tokens via public keys)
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
		firebaseApp: app,
		authClient:  client,
		useDevMode:  useDevMode,
	}, nil
}

func (a *Authenticator) VerifyToken(ctx context.Context, idToken string) (*UserProfile, error) {
	if strings.HasPrefix(idToken, "dev-token-") {
		if a.useDevMode {
			userId := strings.TrimPrefix(idToken, "dev-token-")
			return &UserProfile{
				UID:         userId,
				DisplayName: "Dev User " + userId,
				Email:       userId + "@example.com",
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
