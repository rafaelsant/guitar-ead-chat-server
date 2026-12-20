package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v3"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for PoC
	},
}

type SignalingServer struct {
	auth      TokenVerifier
	access    RoomAccessChecker // nil means real users can't be checked, so they are refused
	iceConfig ICEConfig
	keepalive Keepalive
}

func NewSignalingServer(auth TokenVerifier, access RoomAccessChecker, iceConfig ICEConfig) *SignalingServer {
	return &SignalingServer{auth: auth, access: access, iceConfig: iceConfig, keepalive: DefaultKeepalive()}
}

// authorizeJoin checks that a verified user may enter the room's call and
// returns the call type and limits to create the room with. Dev-token users
// skip the Firestore check and keep the client-supplied values.
func (s *SignalingServer) authorizeJoin(ctx context.Context, user *UserProfile, join JoinPayload) (*RoomPolicy, error) {
	if user.IsDevUser {
		if join.RoomID == "" {
			return nil, ErrInvalidRoomID
		}
		return &RoomPolicy{
			CallType:         join.CallType,
			MaxParticipants:  join.MaxParticipants,
			TimeLimitMinutes: join.TimeLimitMinutes,
		}, nil
	}
	if s.access == nil {
		return nil, ErrAccessCheckUnavailable
	}
	return s.access.CheckRoomAccess(ctx, join.RoomID, user.UID)
}

// joinErrorMessage maps an access error to the text sent to the client,
// without leaking internal details such as Firestore errors.
func joinErrorMessage(err error) string {
	switch {
	case errors.Is(err, ErrInvalidRoomID):
		return "Invalid room"
	case errors.Is(err, ErrRoomNotFound):
		return "Room not found"
	case errors.Is(err, ErrNotAllowed):
		return "Forbidden: you are not approved for this room"
	default:
		return "Could not verify room access"
	}
}

// clientICEServer is the browser RTCIceServer shape sent in the `joined` message.
type clientICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// JoinedPayload is sent to a client after a successful join. IceServers and
// IceTransportPolicy tell the client which STUN/TURN servers to use for its
// peer connection (SFU and P2P alike).
type JoinedPayload struct {
	Status             string            `json:"status"`
	UserID             string            `json:"userId"`
	CallType           string            `json:"callType"`
	IceServers         []clientICEServer `json:"iceServers"`
	IceTransportPolicy string            `json:"iceTransportPolicy"`
}

func (s *SignalingServer) joinedPayload(userID, callType string, now time.Time) JoinedPayload {
	servers := s.iceConfig.ClientICEServers(userID, now)
	out := make([]clientICEServer, 0, len(servers))
	for _, srv := range servers {
		cred, _ := srv.Credential.(string)
		out = append(out, clientICEServer{URLs: srv.URLs, Username: srv.Username, Credential: cred})
	}
	policy := s.iceConfig.ICETransportPolicy
	if policy == "" {
		policy = "all"
	}
	return JoinedPayload{
		Status:             "success",
		UserID:             userID,
		CallType:           callType,
		IceServers:         out,
		IceTransportPolicy: policy,
	}
}

func (s *SignalingServer) HandleConnection(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[Signaling] Failed to upgrade connection: %v", err)
		return
	}
	defer conn.Close()

	log.Println("[Signaling] New WebSocket client connected.")

	var participant *Participant
	var room *Room
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.keepalive.Start(ctx, conn)

	defer func() {
		if participant != nil && room != nil {
			room.RemoveParticipant(participant.ID)

			// Broadcast that the user has left
			leaveMsg, _ := json.Marshal(map[string]string{
				"userId": participant.ID,
			})
			room.Broadcast(SignalMessage{
				Type:    "leave",
				Payload: leaveMsg,
			}, participant.ID)
		}
		log.Println("[Signaling] WebSocket client disconnected and cleaned up.")
	}()

	for {
		_, messageBytes, err := conn.ReadMessage()
		if err != nil {
			log.Printf("[Signaling] Connection read error: %v", err)
			break
		}
		// Any message also proves the peer is alive.
		_ = s.keepalive.Extend(conn)

		var signalMsg SignalMessage
		if err := json.Unmarshal(messageBytes, &signalMsg); err != nil {
			log.Printf("[Signaling] Error parsing signal message: %v", err)
			continue
		}

		switch signalMsg.Type {
		case "join":
			var joinPayload JoinPayload
			if err := json.Unmarshal(signalMsg.Payload, &joinPayload); err != nil {
				log.Printf("[Signaling] Error parsing join payload: %v", err)
				return
			}

			// 1. Authenticate the User
			userProfile, err := s.auth.VerifyToken(ctx, joinPayload.Token)
			if err != nil {
				log.Printf("[Signaling] Auth failed: %v", err)
				errMsg, _ := json.Marshal(map[string]string{"error": "Unauthorized: " + err.Error()})
				_ = conn.WriteJSON(SignalMessage{Type: "error", Payload: errMsg})
				return
			}

			username := joinPayload.Username
			if username == "" {
				username = userProfile.DisplayName
			}
			if username == "" {
				username = userProfile.UID
			}

			log.Printf("[Signaling] Auth successful for user: %s (UID: %s)", username, userProfile.UID)

			// 2. Check the user is the host or an approved guest of this room
			policy, err := s.authorizeJoin(ctx, userProfile, joinPayload)
			if err != nil {
				log.Printf("[Signaling] Join refused for UID %s in room %q: %v", userProfile.UID, joinPayload.RoomID, err)
				errMsg, _ := json.Marshal(map[string]string{"error": joinErrorMessage(err)})
				_ = conn.WriteJSON(SignalMessage{Type: "error", Payload: errMsg})
				return
			}

			// 3. Get or create room with the server-trusted metadata
			room = GetOrCreateRoom(joinPayload.RoomID, policy.CallType, policy.MaxParticipants, policy.TimeLimitMinutes)

			// Enforce Participant Count Limit
			room.mu.Lock()
			if len(room.Participants) >= room.MaxParticipants {
				room.mu.Unlock()
				log.Printf("[Signaling] Room %s is full. Limit: %d", room.ID, room.MaxParticipants)
				errMsg, _ := json.Marshal(map[string]string{"error": "Room is full"})
				_ = conn.WriteJSON(SignalMessage{Type: "error", Payload: errMsg})
				return
			}
			room.mu.Unlock()

			// 4. Create WebRTC Peer Connection (SFU Only)
			var peerConnection *webrtc.PeerConnection
			if room.CallType == "sfu" {
				config := webrtc.Configuration{
					ICEServers:         s.iceConfig.ServerICEServers(time.Now()),
					ICETransportPolicy: s.iceConfig.ServerTransportPolicy(),
				}

				var err error
				peerConnection, err = webrtcAPI.NewPeerConnection(config)
				if err != nil {
					log.Printf("[Signaling] Failed to create peer connection: %v", err)
					return
				}
			}

			participant = NewParticipant(userProfile.UID, username, room, conn, peerConnection)

			// Add participant to the room
			room.AddParticipant(participant)

			if room.CallType == "sfu" && peerConnection != nil {
				// Setup WebRTC Handlers (SFU Only)
				peerConnection.OnICECandidate(func(c *webrtc.ICECandidate) {
					if c == nil {
						return
					}
					candidateBytes, _ := json.Marshal(CandidatePayload{
						Candidate: c.ToJSON(),
					})
					participant.Send(SignalMessage{
						Type:    "candidate",
						Payload: candidateBytes,
					})
				})

				peerConnection.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
					log.Printf("[WebRTC] Received remote track: ID=%s, StreamID=%s, Kind=%s from User=%s",
						track.ID(), track.StreamID(), track.Kind(), participant.ID)

					// Forward both Audio and Video tracks for SFU
					if track.Kind() == webrtc.RTPCodecTypeAudio || track.Kind() == webrtc.RTPCodecTypeVideo {
						go participant.StartForwarding(track)
					}
				})

				peerConnection.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
					log.Printf("[WebRTC] Peer connection state changed to: %s for user: %s", s.String(), participant.ID)
					if s == webrtc.PeerConnectionStateConnected {
						// The new participant can now receive media: ask every
						// publisher for a keyframe so video starts immediately.
						room.RequestKeyframesForSubscriber(participant)
					}
					if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
						cancel()
					}
				})
			}

			// 5. Send success join event to the client
			successBytes, _ := json.Marshal(s.joinedPayload(userProfile.UID, room.CallType, time.Now()))
			participant.Send(SignalMessage{
				Type:    "joined",
				Payload: successBytes,
			})

			// 6. (SFU) The room's existing tracks are added once the client's
			// first offer is answered; see the "offer" case. Added earlier,
			// Pion would pair the client's own camera/mic m-lines with the
			// SFU's send-only transceivers and never receive its media.

			// Notify others in room that a user joined
			joinedMsg, _ := json.Marshal(map[string]string{
				"userId":   participant.ID,
				"username": participant.Username,
			})
			room.Broadcast(SignalMessage{
				Type:    "user_joined",
				Payload: joinedMsg,
			}, participant.ID)

		case "offer":
			if participant == nil {
				log.Println("[Signaling] Offer received before join")
				continue
			}

			if room.CallType == "p2p" {
				// Route directly to target client in P2P mode
				var sdpPayload SDPPayload
				if err := json.Unmarshal(signalMsg.Payload, &sdpPayload); err != nil {
					log.Printf("[Signaling] Error parsing SDP payload: %v", err)
					continue
				}

				targetID := sdpPayload.TargetUserID
				room.mu.RLock()
				targetPeer, exists := room.Participants[targetID]
				room.mu.RUnlock()

				if exists {
					forwardPayload, _ := json.Marshal(map[string]string{
						"sdp":          sdpPayload.SDP,
						"senderUserId": participant.ID,
					})
					targetPeer.Send(SignalMessage{
						Type:    "offer",
						Payload: forwardPayload,
					})
					log.Printf("[Signaling] Forwarded P2P Offer from %s to %s", participant.ID, targetID)
				}
				continue
			}

			if participant.PeerConnection == nil {
				continue
			}

			var sdpPayload SDPPayload
			if err := json.Unmarshal(signalMsg.Payload, &sdpPayload); err != nil {
				log.Printf("[Signaling] Error parsing SDP payload: %v", err)
				continue
			}

			_, first, err := participant.HandleOffer(sdpPayload.SDP)
			if err != nil {
				log.Printf("[Signaling] Failed to handle offer from %s: %v", participant.ID, err)
				continue
			}
			log.Printf("[Signaling] Generated and sent SDP Answer to user: %s", participant.ID)
			if first {
				room.SubscribeToExistingTracks(participant)
			}

		case "answer":
			if participant == nil {
				log.Println("[Signaling] Answer received before join")
				continue
			}

			if room.CallType == "p2p" {
				// Route directly to target client in P2P mode
				var sdpPayload SDPPayload
				if err := json.Unmarshal(signalMsg.Payload, &sdpPayload); err != nil {
					log.Printf("[Signaling] Error parsing SDP payload: %v", err)
					continue
				}

				targetID := sdpPayload.TargetUserID
				room.mu.RLock()
				targetPeer, exists := room.Participants[targetID]
				room.mu.RUnlock()

				if exists {
					forwardPayload, _ := json.Marshal(map[string]string{
						"sdp":          sdpPayload.SDP,
						"senderUserId": participant.ID,
					})
					targetPeer.Send(SignalMessage{
						Type:    "answer",
						Payload: forwardPayload,
					})
					log.Printf("[Signaling] Forwarded P2P Answer from %s to %s", participant.ID, targetID)
				}
				continue
			}

			if participant.PeerConnection == nil {
				continue
			}

			var sdpPayload SDPPayload
			if err := json.Unmarshal(signalMsg.Payload, &sdpPayload); err != nil {
				log.Printf("[Signaling] Error parsing SDP payload: %v", err)
				continue
			}

			if err := participant.HandleAnswer(sdpPayload.SDP); err != nil {
				log.Printf("[Signaling] Failed to handle answer from %s: %v", participant.ID, err)
				continue
			}
			log.Printf("[Signaling] Remote Answer description set for user: %s", participant.ID)
			// Renegotiation finished, so newly added tracks are flowing to this
			// participant: get a keyframe for them.
			room.RequestKeyframesForSubscriber(participant)

		case "candidate":
			if participant == nil {
				log.Println("[Signaling] Candidate received before join")
				continue
			}

			if room.CallType == "p2p" {
				// Route directly to target client in P2P mode
				var candidatePayload CandidatePayload
				if err := json.Unmarshal(signalMsg.Payload, &candidatePayload); err != nil {
					log.Printf("[Signaling] Error parsing candidate payload: %v", err)
					continue
				}

				targetID := candidatePayload.TargetUserID
				room.mu.RLock()
				targetPeer, exists := room.Participants[targetID]
				room.mu.RUnlock()

				if exists {
					candidateBytes, _ := json.Marshal(candidatePayload.Candidate)
					forwardPayload, _ := json.Marshal(map[string]interface{}{
						"candidate":    json.RawMessage(candidateBytes),
						"senderUserId": participant.ID,
					})
					targetPeer.Send(SignalMessage{
						Type:    "candidate",
						Payload: forwardPayload,
					})
					log.Printf("[Signaling] Forwarded P2P Candidate from %s to %s", participant.ID, targetID)
				}
				continue
			}

			if participant.PeerConnection == nil {
				continue
			}

			var candidatePayload CandidatePayload
			if err := json.Unmarshal(signalMsg.Payload, &candidatePayload); err != nil {
				log.Printf("[Signaling] Error parsing candidate payload: %v", err)
				continue
			}

			err := participant.PeerConnection.AddICECandidate(candidatePayload.Candidate)
			if err != nil {
				log.Printf("[Signaling] Failed to add ICE candidate: %v", err)
				continue
			}
			log.Printf("[Signaling] Added ICE candidate for user: %s", participant.ID)

		case "track_source", "track_ended":
			// A client labels one of its tracks (e.g. the picking-hand camera)
			// before offering it, or says it stopped publishing a track.
			if participant == nil {
				continue
			}
			var trackPayload TrackSourcePayload
			if err := json.Unmarshal(signalMsg.Payload, &trackPayload); err != nil || trackPayload.TrackID == "" {
				log.Printf("[Signaling] Invalid %s payload from %s: %v", signalMsg.Type, participant.ID, err)
				continue
			}

			if room.CallType == "p2p" {
				room.mu.RLock()
				targetPeer, exists := room.Participants[trackPayload.TargetUserID]
				room.mu.RUnlock()
				if exists {
					forwardPayload, _ := json.Marshal(map[string]string{
						"trackId":      trackPayload.TrackID,
						"streamId":     trackPayload.StreamID,
						"source":       trackPayload.Source,
						"senderUserId": participant.ID,
					})
					targetPeer.Send(SignalMessage{Type: signalMsg.Type, Payload: forwardPayload})
				}
				continue
			}

			if signalMsg.Type == "track_source" {
				participant.mu.Lock()
				participant.TrackSources[trackPayload.TrackID] = trackPayload.Source
				participant.mu.Unlock()
				log.Printf("[Signaling] User %s labelled track %s as %q", participant.ID, trackPayload.TrackID, trackPayload.Source)
			} else {
				room.RemoveTrack(trackPayload.TrackID, participant.ID)
			}

		case "chat":
			if participant == nil {
				log.Println("[Signaling] Chat message received before join")
				continue
			}
			// Broadcast the chat message to all other participants in the room
			room.Broadcast(signalMsg, participant.ID)
		}
	}
}

// Simple health check endpoint
func HandleHealthCheck(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Server is healthy"))
}
