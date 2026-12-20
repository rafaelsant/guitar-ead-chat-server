package main

// Firebase adapters for the server's ports: identity (TokenVerifier), room
// access (RoomAccessChecker) and server discovery (ServerURLPublisher).
// This is the only file that imports the Firebase and Firestore SDKs, so
// another provider can replace it without touching signaling or the SFU.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const firebaseProjectID = "guitar-ead-chat"

var errNoFirebaseCredentials = errors.New("no Firebase credentials: pass -firebase-credentials or set FIREBASE_CREDENTIALS / GOOGLE_APPLICATION_CREDENTIALS")

// FirebaseBackend holds the Firebase app and builds the adapters from it.
type FirebaseBackend struct {
	app        *firebase.App
	authClient *auth.Client
	// credentialed is false when the app fell back to option.WithoutAuthentication.
	// ID tokens can still be verified, but Firestore can't be read.
	credentialed bool

	firestoreClient *firestore.Client
}

// NewFirebaseBackend starts the Firebase app from a service account file, or
// from Application Default Credentials when the path is empty. Without any
// credentials it falls back to an unauthenticated app, which can still verify
// ID tokens with Google's public keys.
func NewFirebaseBackend(ctx context.Context, serviceAccountKeyPath string) (*FirebaseBackend, error) {
	var app *firebase.App
	var err error
	config := &firebase.Config{ProjectID: firebaseProjectID}

	if serviceAccountKeyPath != "" {
		app, err = firebase.NewApp(ctx, config, option.WithCredentialsFile(serviceAccountKeyPath))
	} else {
		app, err = firebase.NewApp(ctx, config)
	}

	credentialed := err == nil
	var client *auth.Client
	if err == nil {
		client, err = app.Auth(ctx)
	}

	if err != nil {
		credentialed = false
		app, err = firebase.NewApp(ctx, config, option.WithoutAuthentication())
		if err == nil {
			client, err = app.Auth(ctx)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("starting Firebase: %w", err)
	}
	return &FirebaseBackend{app: app, authClient: client, credentialed: credentialed}, nil
}

// TokenVerifier returns the Firebase ID token verifier.
func (b *FirebaseBackend) TokenVerifier() TokenVerifier {
	return &FirebaseTokenVerifier{client: b.authClient}
}

// RoomAccessChecker returns the Firestore membership checker, or an error
// when the server has no credentials that can read Firestore.
func (b *FirebaseBackend) RoomAccessChecker(ctx context.Context) (RoomAccessChecker, error) {
	client, err := b.firestore(ctx)
	if err != nil {
		return nil, err
	}
	return NewFirestoreRoomAccess(client), nil
}

// ServerURLPublisher returns the Firestore config/server writer, or an error
// when the server has no credentials that can write Firestore.
func (b *FirebaseBackend) ServerURLPublisher(ctx context.Context) (ServerURLPublisher, error) {
	client, err := b.firestore(ctx)
	if err != nil {
		return nil, err
	}
	return &FirestoreServerURLPublisher{client: client}, nil
}

func (b *FirebaseBackend) firestore(ctx context.Context) (*firestore.Client, error) {
	if b == nil || b.app == nil || !b.credentialed {
		return nil, errNoFirebaseCredentials
	}
	if b.firestoreClient == nil {
		client, err := b.app.Firestore(ctx)
		if err != nil {
			return nil, fmt.Errorf("creating firestore client: %w", err)
		}
		b.firestoreClient = client
	}
	return b.firestoreClient, nil
}

// FirebaseTokenVerifier verifies Firebase Auth ID tokens.
type FirebaseTokenVerifier struct {
	client *auth.Client
}

func (f *FirebaseTokenVerifier) VerifyToken(ctx context.Context, idToken string) (*UserProfile, error) {
	if f.client == nil {
		return nil, errors.New("firebase authentication client is not initialized")
	}
	token, err := f.client.VerifyIDToken(ctx, idToken)
	if err != nil {
		return nil, err
	}
	email, _ := token.Claims["email"].(string)
	name, _ := token.Claims["name"].(string)
	return &UserProfile{UID: token.UID, DisplayName: name, Email: email}, nil
}

// FirestoreRoomAccess checks the rooms/{roomId} document that the Flutter
// client writes: the host (hostId) and approved guests (allowedUserIds) may join.
type FirestoreRoomAccess struct {
	client *firestore.Client
}

func NewFirestoreRoomAccess(client *firestore.Client) *FirestoreRoomAccess {
	return &FirestoreRoomAccess{client: client}
}

func (f *FirestoreRoomAccess) CheckRoomAccess(ctx context.Context, roomID, uid string) (*RoomPolicy, error) {
	if err := validateRoomID(roomID); err != nil {
		return nil, err
	}
	snap, err := f.client.Collection("rooms").Doc(roomID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrRoomNotFound
		}
		return nil, fmt.Errorf("reading room %q from firestore: %w", roomID, err)
	}
	return evaluateRoomAccess(snap.Data(), uid)
}

// FirestoreServerURLPublisher writes the server's public WebSocket URL to
// config/server.wsUrl, which the web app reads to find the server.
type FirestoreServerURLPublisher struct {
	client *firestore.Client
}

func (f *FirestoreServerURLPublisher) PublishServerURL(ctx context.Context, wsURL string) error {
	_, err := f.client.Collection("config").Doc("server").Set(ctx, map[string]interface{}{
		"wsUrl":     wsURL,
		"updatedAt": time.Now(),
	}, firestore.MergeAll)
	if err != nil {
		return fmt.Errorf("writing config/server: %w", err)
	}
	return nil
}
