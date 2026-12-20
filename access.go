package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// ErrInvalidRoomID is returned for room IDs that can't be a Firestore document ID.
	ErrInvalidRoomID = errors.New("invalid room id")
	// ErrRoomNotFound is returned when rooms/{roomId} does not exist in Firestore.
	ErrRoomNotFound = errors.New("room not found")
	// ErrNotAllowed is returned when the user is neither the host nor in allowedUserIds.
	ErrNotAllowed = errors.New("user is not approved for this room")
	// ErrAccessCheckUnavailable is returned when the server can't verify membership.
	ErrAccessCheckUnavailable = errors.New("room access checks are unavailable on this server")
)

// RoomPolicy is the server-trusted view of a room, read from Firestore.
// Its values replace the call type and limits the client sends in "join".
type RoomPolicy struct {
	HostID           string
	CallType         string
	MaxParticipants  int
	TimeLimitMinutes int
}

// RoomAccessChecker decides whether a verified user may join a room's call.
type RoomAccessChecker interface {
	CheckRoomAccess(ctx context.Context, roomID, uid string) (*RoomPolicy, error)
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

// validateRoomID rejects IDs Firestore can't address as a single document.
func validateRoomID(roomID string) error {
	if roomID == "" || roomID == "." || roomID == ".." ||
		strings.Contains(roomID, "/") || len(roomID) > 1500 ||
		(strings.HasPrefix(roomID, "__") && strings.HasSuffix(roomID, "__")) {
		return ErrInvalidRoomID
	}
	return nil
}

// evaluateRoomAccess applies the membership rule to a room document's fields.
// Kept free of Firestore types so it can be unit-tested.
func evaluateRoomAccess(data map[string]interface{}, uid string) (*RoomPolicy, error) {
	if data == nil {
		return nil, ErrRoomNotFound
	}
	if uid == "" {
		return nil, ErrNotAllowed
	}

	hostID, _ := data["hostId"].(string)
	allowed := hostID != "" && hostID == uid
	if !allowed {
		if ids, ok := data["allowedUserIds"].([]interface{}); ok {
			for _, v := range ids {
				if s, ok := v.(string); ok && s == uid {
					allowed = true
					break
				}
			}
		}
	}
	if !allowed {
		return nil, ErrNotAllowed
	}

	callType, _ := data["callType"].(string)
	if callType != "p2p" && callType != "sfu" {
		callType = "sfu"
	}
	maxParticipants := toInt(data["maxParticipants"])
	if callType == "p2p" && (maxParticipants <= 0 || maxParticipants > 2) {
		maxParticipants = 2
	}

	return &RoomPolicy{
		HostID:           hostID,
		CallType:         callType,
		MaxParticipants:  maxParticipants,
		TimeLimitMinutes: toInt(data["timeLimitMinutes"]),
	}, nil
}

// toInt reads a Firestore number (int64 or float64) as an int; anything else is 0.
func toInt(v interface{}) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case int:
		return n
	case float64:
		return int(n)
	default:
		return 0
	}
}
