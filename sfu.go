package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v3"
)

type SignalMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type JoinPayload struct {
	RoomID           string `json:"roomId"`
	Token            string `json:"token"`
	Username         string `json:"username"`
	CallType         string `json:"callType"` // "p2p" or "sfu"
	MaxParticipants  int    `json:"maxParticipants"`
	TimeLimitMinutes int    `json:"timeLimitMinutes"`
}

type SDPPayload struct {
	SDP          string `json:"sdp"`
	TargetUserID string `json:"targetUserId,omitempty"`
}

type CandidatePayload struct {
	Candidate    webrtc.ICECandidateInit `json:"candidate"`
	TargetUserID string                  `json:"targetUserId,omitempty"`
}

type TrackInfoPayload struct {
	TrackID  string `json:"trackId"`
	UserID   string `json:"userId"`
	Username string `json:"username"`
}

type Participant struct {
	ID             string
	Username       string
	Room           *Room
	Conn           *websocket.Conn
	PeerConnection *webrtc.PeerConnection
	OutputTracks   map[string]*webrtc.TrackLocalStaticRTP // Tracks this participant publishes
	InputSenders   map[string]*webrtc.RTPSender           // Senders to receive others' tracks
	mu             sync.Mutex
}

type Room struct {
	ID               string
	Participants     map[string]*Participant
	Tracks           map[string]*webrtc.TrackLocalStaticRTP // TrackID -> Track
	TrackOwner       map[string]string                      // TrackID -> UserID
	CallType         string                                 // "p2p" or "sfu"
	MaxParticipants  int
	TimeLimitMinutes int
	CloseChan        chan struct{}
	mu               sync.RWMutex
}

var (
	rooms     = make(map[string]*Room)
	roomsMu   sync.Mutex
	webrtcAPI *webrtc.API
)

// opusFmtp asks for instrument-quality lesson audio: stereo, 128 kbps
// average and in-band FEC. It must match the Flutter client's tuneOpusSdp
// so Pion's fmtp matching pairs the codecs exactly.
const opusFmtp = "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1;maxaveragebitrate=128000"

// registerCodecs registers stereo high-bitrate Opus first, then Pion's
// defaults. RegisterDefaultCodecs skips payload types already registered,
// so the tuned Opus entry wins.
func registerCodecs(m *webrtc.MediaEngine) error {
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: opusFmtp,
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return fmt.Errorf("register opus: %w", err)
	}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return fmt.Errorf("register default codecs: %w", err)
	}
	return nil
}

func initWebRTC() {
	m := &webrtc.MediaEngine{}
	if err := registerCodecs(m); err != nil {
		panic(err)
	}

	settingEngine := webrtc.SettingEngine{}
	webrtcAPI = webrtc.NewAPI(
		webrtc.WithMediaEngine(m),
		webrtc.WithSettingEngine(settingEngine),
	)
	log.Println("WebRTC API Initialized successfully.")
}

func GetOrCreateRoom(id string, callType string, maxParticipants int, timeLimitMinutes int) *Room {
	roomsMu.Lock()
	defer roomsMu.Unlock()

	r, exists := rooms[id]
	if !exists {
		// Default constraints if not provided
		if maxParticipants <= 0 {
			maxParticipants = 4
		}
		if timeLimitMinutes <= 0 {
			timeLimitMinutes = 40
		}
		r = &Room{
			ID:               id,
			Participants:     make(map[string]*Participant),
			Tracks:           make(map[string]*webrtc.TrackLocalStaticRTP),
			TrackOwner:       make(map[string]string),
			CallType:         callType,
			MaxParticipants:  maxParticipants,
			TimeLimitMinutes: timeLimitMinutes,
			CloseChan:        make(chan struct{}),
		}
		rooms[id] = r
		log.Printf("[SFU] Created Room: %s (Type: %s, MaxUsers: %d, Timeout: %d mins)", id, callType, maxParticipants, timeLimitMinutes)

		if callType == "sfu" && timeLimitMinutes > 0 {
			go r.startTimeoutTimer(time.Duration(timeLimitMinutes) * time.Minute)
		}
	}
	return r
}

func (r *Room) startTimeoutTimer(duration time.Duration) {
	select {
	case <-time.After(duration):
		log.Printf("[SFU] Room %s reached session time limit of %v. Closing room.", r.ID, duration)
		r.CloseRoom("call_timeout")
	case <-r.CloseChan:
		return
	}
}

func (r *Room) CloseRoom(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	select {
	case <-r.CloseChan:
		return
	default:
		close(r.CloseChan)
	}

	closePayload, _ := json.Marshal(map[string]string{"reason": reason})
	msg := SignalMessage{
		Type:    "call_ended",
		Payload: closePayload,
	}
	data, _ := json.Marshal(msg)

	for _, p := range r.Participants {
		p.mu.Lock()
		_ = p.Conn.WriteMessage(websocket.TextMessage, data)
		_ = p.Conn.Close()
		if p.PeerConnection != nil {
			_ = p.PeerConnection.Close()
		}
		p.mu.Unlock()
	}

	r.Participants = make(map[string]*Participant)
	r.Tracks = make(map[string]*webrtc.TrackLocalStaticRTP)
	r.TrackOwner = make(map[string]string)

	roomsMu.Lock()
	delete(rooms, r.ID)
	roomsMu.Unlock()
}

func (r *Room) AddParticipant(p *Participant) {
	r.mu.Lock()
	r.Participants[p.ID] = p
	r.mu.Unlock()
	log.Printf("[SFU] Participant %s (%s) joined room %s", p.Username, p.ID, r.ID)
}

func (r *Room) RemoveParticipant(userId string) {
	r.mu.Lock()
	p, exists := r.Participants[userId]
	if !exists {
		r.mu.Unlock()
		return
	}
	delete(r.Participants, userId)

	for trackId, ownerId := range r.TrackOwner {
		if ownerId == userId {
			delete(r.Tracks, trackId)
			delete(r.TrackOwner, trackId)
		}
	}
	empty := len(r.Participants) == 0
	r.mu.Unlock()

	if p.PeerConnection != nil {
		_ = p.PeerConnection.Close()
	}
	log.Printf("[SFU] Participant %s (%s) left room %s", p.Username, p.ID, r.ID)

	if empty {
		r.CloseRoom("empty")
	}
}

func (r *Room) Broadcast(msg SignalMessage, excludeUserID string) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("[SFU] Failed to marshal broadcast message: %v", err)
		return
	}

	for _, p := range r.Participants {
		if p.ID == excludeUserID {
			continue
		}
		p.mu.Lock()
		err := p.Conn.WriteMessage(websocket.TextMessage, data)
		p.mu.Unlock()
		if err != nil {
			log.Printf("[SFU] Failed to send broadcast message to participant %s: %v", p.ID, err)
		}
	}
}

func (p *Participant) Send(msg SignalMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("[SFU] Error encoding message for %s: %v", p.ID, err)
		return
	}
	_ = p.Conn.WriteMessage(websocket.TextMessage, data)
}

func (p *Participant) Renegotiate() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.PeerConnection == nil {
		return
	}

	offer, err := p.PeerConnection.CreateOffer(nil)
	if err != nil {
		log.Printf("[SFU] Failed to create offer for participant %s: %v", p.ID, err)
		return
	}

	err = p.PeerConnection.SetLocalDescription(offer)
	if err != nil {
		log.Printf("[SFU] Failed to set local description for participant %s: %v", p.ID, err)
		return
	}

	payloadBytes, _ := json.Marshal(SDPPayload{SDP: offer.SDP})
	p.Send(SignalMessage{
		Type:    "offer",
		Payload: payloadBytes,
	})
	log.Printf("[SFU] Sent renegotiation Offer to participant %s", p.ID)
}

func (r *Room) AddTrack(track *webrtc.TrackLocalStaticRTP, ownerID string) {
	r.mu.Lock()
	r.Tracks[track.ID()] = track
	r.TrackOwner[track.ID()] = ownerID
	r.mu.Unlock()

	// Add track to all other participants
	r.mu.RLock()
	defer r.mu.RUnlock()

	var wg sync.WaitGroup
	for _, p := range r.Participants {
		if p.ID == ownerID {
			continue
		}

		wg.Add(1)
		go func(p *Participant) {
			defer wg.Done()
			p.mu.Lock()
			if p.PeerConnection == nil {
				p.mu.Unlock()
				return
			}

			// Send metadata information to client about this track owner
			owner, exists := r.Participants[ownerID]
			username := "Unknown"
			if exists {
				username = owner.Username
			}

			infoPayload, _ := json.Marshal(TrackInfoPayload{
				TrackID:  track.ID(),
				UserID:   ownerID,
				Username: username,
			})
			p.Send(SignalMessage{
				Type:    "track_info",
				Payload: infoPayload,
			})

			sender, err := p.PeerConnection.AddTrack(track)
			if err != nil {
				log.Printf("[SFU] Failed to add track %s to participant %s: %v", track.ID(), p.ID, err)
				p.mu.Unlock()
				return
			}
			p.InputSenders[track.ID()] = sender
			p.mu.Unlock()

			// Trigger renegotiation
			p.Renegotiate()
		}(p)
	}
	wg.Wait()
}

func (r *Room) SubscribeToExistingTracks(p *Participant) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	renegotiateNeeded := false

	for trackID, track := range r.Tracks {
		ownerID := r.TrackOwner[trackID]
		if ownerID == p.ID {
			continue
		}

		p.mu.Lock()
		owner, exists := r.Participants[ownerID]
		username := "Unknown"
		if exists {
			username = owner.Username
		}

		infoPayload, _ := json.Marshal(TrackInfoPayload{
			TrackID:  track.ID(),
			UserID:   ownerID,
			Username: username,
		})
		p.Send(SignalMessage{
			Type:    "track_info",
			Payload: infoPayload,
		})

		sender, err := p.PeerConnection.AddTrack(track)
		if err != nil {
			log.Printf("[SFU] Failed to add existing track %s to new participant %s: %v", trackID, p.ID, err)
			p.mu.Unlock()
			continue
		}
		p.InputSenders[trackID] = sender
		p.mu.Unlock()

		renegotiateNeeded = true
	}

	if renegotiateNeeded {
		p.Renegotiate()
	}
}

func (p *Participant) StartForwarding(remoteTrack *webrtc.TrackRemote) {
	// Create a local track to push/broadcast to other clients
	localTrack, err := webrtc.NewTrackLocalStaticRTP(
		remoteTrack.Codec().RTPCodecCapability,
		remoteTrack.ID(),
		remoteTrack.StreamID(),
	)
	if err != nil {
		log.Printf("[SFU] Error creating local track: %v", err)
		return
	}

	p.mu.Lock()
	p.OutputTracks[remoteTrack.ID()] = localTrack
	p.mu.Unlock()

	// Broadcast this new track to everyone else in the room
	p.Room.AddTrack(localTrack, p.ID)

	// Copy RTP packets from incoming remote track to local track
	buf := make([]byte, 1500)
	for {
		i, _, err := remoteTrack.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				log.Printf("[SFU] Stream EOF for track %s from participant %s", remoteTrack.ID(), p.ID)
			} else {
				log.Printf("[SFU] Error reading track %s from participant %s: %v", remoteTrack.ID(), p.ID, err)
			}
			break
		}

		// Write packet to local track which distributes to all subscribers
		if _, err = localTrack.Write(buf[:i]); err != nil {
			if !errors.Is(err, io.ErrClosedPipe) {
				log.Printf("[SFU] Error writing to local track %s: %v", localTrack.ID(), err)
			}
			break
		}
	}
}
