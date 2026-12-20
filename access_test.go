package main

import (
	"errors"
	"testing"
)

func TestEvaluateRoomAccess(t *testing.T) {
	room := map[string]interface{}{
		"hostId":           "teacher",
		"allowedUserIds":   []interface{}{"teacher", "student"},
		"pendingRequests":  []interface{}{map[string]interface{}{"uid": "waiting"}},
		"callType":         "sfu",
		"maxParticipants":  int64(4),
		"timeLimitMinutes": int64(60),
	}

	cases := []struct {
		name    string
		data    map[string]interface{}
		uid     string
		wantErr error
	}{
		{"host can join", room, "teacher", nil},
		{"approved student can join", room, "student", nil},
		{"pending student is refused", room, "waiting", ErrNotAllowed},
		{"stranger is refused", room, "stranger", ErrNotAllowed},
		{"empty uid is refused", room, "", ErrNotAllowed},
		{"missing room is refused", nil, "teacher", ErrRoomNotFound},
		{"host only via hostId", map[string]interface{}{"hostId": "teacher"}, "teacher", nil},
		{"empty hostId does not match empty uid", map[string]interface{}{"hostId": ""}, "", ErrNotAllowed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := evaluateRoomAccess(tc.data, tc.uid)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got error %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestEvaluateRoomAccessUsesFirestoreLimits(t *testing.T) {
	policy, err := evaluateRoomAccess(map[string]interface{}{
		"hostId":           "teacher",
		"callType":         "sfu",
		"maxParticipants":  int64(6),
		"timeLimitMinutes": float64(90),
	}, "teacher")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if policy.CallType != "sfu" || policy.MaxParticipants != 6 || policy.TimeLimitMinutes != 90 {
		t.Fatalf("unexpected policy: %+v", policy)
	}

	// DM / 1:1 rooms are capped at two people whatever the document says.
	policy, err = evaluateRoomAccess(map[string]interface{}{
		"hostId":          "teacher",
		"callType":        "p2p",
		"maxParticipants": int64(10),
	}, "teacher")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if policy.CallType != "p2p" || policy.MaxParticipants != 2 {
		t.Fatalf("p2p room should be capped at 2, got %+v", policy)
	}

	// An unknown call type falls back to sfu.
	policy, _ = evaluateRoomAccess(map[string]interface{}{"hostId": "teacher", "callType": "weird"}, "teacher")
	if policy.CallType != "sfu" {
		t.Fatalf("unknown call type should fall back to sfu, got %q", policy.CallType)
	}
}

func TestValidateRoomID(t *testing.T) {
	for _, id := range []string{"lesson-42", "abc_DEF.123"} {
		if err := validateRoomID(id); err != nil {
			t.Errorf("%q should be valid, got %v", id, err)
		}
	}
	for _, id := range []string{"", ".", "..", "rooms/other", "__reserved__"} {
		if err := validateRoomID(id); !errors.Is(err, ErrInvalidRoomID) {
			t.Errorf("%q should be invalid, got %v", id, err)
		}
	}
}
