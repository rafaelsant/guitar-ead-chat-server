package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeAccess struct {
	policy *RoomPolicy
	err    error
	calls  int
}

func (f *fakeAccess) CheckRoomAccess(ctx context.Context, roomID, uid string) (*RoomPolicy, error) {
	f.calls++
	return f.policy, f.err
}

func TestAuthorizeJoinRealUserUsesFirestorePolicy(t *testing.T) {
	access := &fakeAccess{policy: &RoomPolicy{CallType: "p2p", MaxParticipants: 2, TimeLimitMinutes: 120}}
	s := NewSignalingServer(nil, access, ICEConfig{})

	// The client asks for a bigger room than the teacher set up; the server ignores that.
	policy, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "student"},
		JoinPayload{RoomID: "lesson", CallType: "sfu", MaxParticipants: 50, TimeLimitMinutes: 999})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if access.calls != 1 {
		t.Fatalf("expected one membership check, got %d", access.calls)
	}
	if policy.CallType != "p2p" || policy.MaxParticipants != 2 || policy.TimeLimitMinutes != 120 {
		t.Fatalf("expected Firestore policy, got %+v", policy)
	}
}

func TestAuthorizeJoinRefusesUnapprovedUser(t *testing.T) {
	s := NewSignalingServer(nil, &fakeAccess{err: ErrNotAllowed}, ICEConfig{})
	_, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "stranger"}, JoinPayload{RoomID: "lesson"})
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("expected ErrNotAllowed, got %v", err)
	}
	if msg := joinErrorMessage(err); msg != "Forbidden: you are not approved for this room" {
		t.Fatalf("unexpected client message %q", msg)
	}
}

func TestAuthorizeJoinFailsClosedWithoutChecker(t *testing.T) {
	s := NewSignalingServer(nil, nil, ICEConfig{})
	_, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "student"}, JoinPayload{RoomID: "lesson"})
	if !errors.Is(err, ErrAccessCheckUnavailable) {
		t.Fatalf("expected ErrAccessCheckUnavailable, got %v", err)
	}
}

func TestAuthorizeJoinHidesInternalErrors(t *testing.T) {
	s := NewSignalingServer(nil, &fakeAccess{err: errors.New("firestore: deadline exceeded")}, ICEConfig{})
	_, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "student"}, JoinPayload{RoomID: "lesson"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if msg := joinErrorMessage(err); msg != "Could not verify room access" {
		t.Fatalf("internal error leaked to client: %q", msg)
	}
}

func TestAuthorizeJoinDevUserSkipsFirestore(t *testing.T) {
	access := &fakeAccess{err: ErrNotAllowed}
	s := NewSignalingServer(nil, access, ICEConfig{})
	policy, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "dev", IsDevUser: true},
		JoinPayload{RoomID: "lesson", CallType: "sfu", MaxParticipants: 4})
	if err != nil {
		t.Fatalf("dev user should be allowed, got %v", err)
	}
	if access.calls != 0 {
		t.Fatalf("dev user should not hit Firestore, got %d calls", access.calls)
	}
	if policy.CallType != "sfu" || policy.MaxParticipants != 4 {
		t.Fatalf("dev user should keep client values, got %+v", policy)
	}

	if _, err := s.authorizeJoin(context.Background(), &UserProfile{UID: "dev", IsDevUser: true}, JoinPayload{}); !errors.Is(err, ErrInvalidRoomID) {
		t.Fatalf("dev user with empty room should be refused, got %v", err)
	}
}

// dialAndJoin opens a WebSocket to a test server and sends one join message.
func dialAndJoin(t *testing.T, s *SignalingServer, join JoinPayload) SignalMessage {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.HandleConnection))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	payload, _ := json.Marshal(join)
	if err := conn.WriteJSON(SignalMessage{Type: "join", Payload: payload}); err != nil {
		t.Fatalf("write join: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var reply SignalMessage
	if err := conn.ReadJSON(&reply); err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return reply
}

func TestJoinOverWebSocketDevMode(t *testing.T) {
	s := NewSignalingServer(&Authenticator{useDevMode: true}, nil, ICEConfig{})
	reply := dialAndJoin(t, s, JoinPayload{RoomID: "ws-dev-room", Token: "dev-token-teacher", CallType: "p2p", MaxParticipants: 2})
	if reply.Type != "joined" {
		t.Fatalf("expected joined, got %s: %s", reply.Type, reply.Payload)
	}
}

func TestJoinOverWebSocketRefusesDevTokenInProduction(t *testing.T) {
	s := NewSignalingServer(&Authenticator{useDevMode: false}, &fakeAccess{err: ErrNotAllowed}, ICEConfig{})
	reply := dialAndJoin(t, s, JoinPayload{RoomID: "ws-prod-room", Token: "dev-token-teacher", CallType: "p2p"})
	if reply.Type != "error" {
		t.Fatalf("expected error, got %s: %s", reply.Type, reply.Payload)
	}
}
