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
	if useDevMode {
		return &Authenticator{useDevMode: true}, nil
	}

	var app *firebase.App
	var err error

	if serviceAccountKeyPath != "" {
		opt := option.WithCredentialsFile(serviceAccountKeyPath)
		app, err = firebase.NewApp(ctx, nil, opt)
	} else {
		app, err = firebase.NewApp(ctx, nil)
	}

	if err != nil {
		return nil, err
	}

	client, err := app.Auth(ctx)
	if err != nil {
		return nil, err
	}

	return &Authenticator{
		firebaseApp: app,
		authClient:  client,
		useDevMode:  false,
	}, nil
}

func (a *Authenticator) VerifyToken(ctx context.Context, idToken string) (*UserProfile, error) {
	if a.useDevMode {
		if strings.HasPrefix(idToken, "dev-token-") {
			userId := strings.TrimPrefix(idToken, "dev-token-")
			return &UserProfile{
				UID:         userId,
				DisplayName: "Dev User " + userId,
				Email:       userId + "@example.com",
			}, nil
		}
		return nil, errors.New("invalid dev token: must start with dev-token-")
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
