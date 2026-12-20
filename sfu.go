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
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v3"
)

// keyframeRequestInterval caps how often the SFU asks a publisher for a new
// keyframe on the same track, so several subscribers asking at once (or a
// lossy link) don't make the publisher send keyframes back to back.
const keyframeRequestInterval = 500 * time.Millisecond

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
	// Source says what a track shows when it is not the main camera or mic,
	// e.g. "camera2" for the picking-hand camera. Empty for the main camera.
	Source string `json:"source,omitempty"`
	// StreamID is the forwarded track's stream id. Browsers give received
	// tracks their own random ids, so clients match track_info to an
	// incoming track by stream id.
	StreamID string `json:"streamId,omitempty"`
}

// TrackSourcePayload is sent by a client to label one of its own tracks
// ("track_source", before the offer that carries the track) or to say it
// stopped publishing a track ("track_ended").
type TrackSourcePayload struct {
	TrackID      string `json:"trackId"`
	StreamID     string `json:"streamId,omitempty"` // lets a P2P partner match the track
	Source       string `json:"source,omitempty"`
	TargetUserID string `json:"targetUserId,omitempty"` // P2P only
}

type Participant struct {
	ID             string
	Username       string
	Room           *Room
	Conn           *websocket.Conn
	PeerConnection *webrtc.PeerConnection
	OutputTracks   map[string]*webrtc.TrackLocalStaticRTP // Tracks this participant publishes
	InputSenders   map[string]*webrtc.RTPSender           // Senders to receive others' tracks
	// TrackSources are labels this participant gave its own tracks (TrackID ->
	// source), sent with track_source before the offer carrying the track.
	TrackSources map[string]string
	// RemoteTracks are the incoming tracks this participant publishes, keyed by
	// track ID. Their SSRCs are the target of keyframe requests (PLI).
	RemoteTracks map[string]*webrtc.TrackRemote
	// lastKeyframeRequest throttles PLIs per published track.
	lastKeyframeRequest map[string]time.Time
	// initialNegotiationDone is set once the client's first offer is answered;
	// the SFU never sends its own offer before that.
	initialNegotiationDone bool
	// pendingRenegotiation records that tracks changed while a negotiation
	// was in flight, so another offer must follow once it completes.
	pendingRenegotiation bool
	mu                   sync.Mutex
	// sendMu serializes WebSocket writes. It is separate from mu because
	// methods that hold mu (Renegotiate, AddTrack, SubscribeToExistingTracks)
	// also send messages; sharing one non-reentrant mutex deadlocked them.
	sendMu sync.Mutex
}

// NewParticipant creates a participant with all maps initialized.
func NewParticipant(id, username string, room *Room, conn *websocket.Conn, pc *webrtc.PeerConnection) *Participant {
	return &Participant{
		ID:                  id,
		Username:            username,
		Room:                room,
		Conn:                conn,
		PeerConnection:      pc,
		OutputTracks:        make(map[string]*webrtc.TrackLocalStaticRTP),
		InputSenders:        make(map[string]*webrtc.RTPSender),
		RemoteTracks:        make(map[string]*webrtc.TrackRemote),
		TrackSources:        make(map[string]string),
		lastKeyframeRequest: make(map[string]time.Time),
	}
}

type Room struct {
	ID               string
	Participants     map[string]*Participant
	Tracks           map[string]*webrtc.TrackLocalStaticRTP // TrackID -> Track
	TrackOwner       map[string]string                      // TrackID -> UserID
	TrackSource      map[string]string                      // TrackID -> source label ("" = main camera/mic)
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

func initWebRTC(iceConfig ICEConfig) error {
	m := &webrtc.MediaEngine{}
	if err := registerCodecs(m); err != nil {
		return err
	}

	// Default interceptors add NACK (retransmission of lost packets), RTCP
	// sender/receiver reports and TWCC. Without them the SFU sends no RTCP
	// feedback at all, so lost video packets are never recovered.
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return fmt.Errorf("registering interceptors: %w", err)
	}

	settingEngine := webrtc.SettingEngine{}
	if err := iceConfig.ApplyToSettingEngine(&settingEngine); err != nil {
		return err
	}

	webrtcAPI = webrtc.NewAPI(
		webrtc.WithMediaEngine(m),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(settingEngine),
	)
	log.Println("[WebRTC] API initialized.")
	return nil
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
			TrackSource:      make(map[string]string),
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
		p.sendMu.Lock()
		_ = p.Conn.WriteMessage(websocket.TextMessage, data)
		_ = p.Conn.Close()
		p.sendMu.Unlock()
		if p.PeerConnection != nil {
			_ = p.PeerConnection.Close()
		}
	}

	r.Participants = make(map[string]*Participant)
	r.Tracks = make(map[string]*webrtc.TrackLocalStaticRTP)
	r.TrackOwner = make(map[string]string)
	r.TrackSource = make(map[string]string)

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
			delete(r.TrackSource, trackId)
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
		p.sendMu.Lock()
		err := p.Conn.WriteMessage(websocket.TextMessage, data)
		p.sendMu.Unlock()
		if err != nil {
			log.Printf("[SFU] Failed to send broadcast message to participant %s: %v", p.ID, err)
		}
	}
}

func (p *Participant) Send(msg SignalMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("[SFU] Error encoding message for %s: %v", p.ID, err)
		return
	}
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	_ = p.Conn.WriteMessage(websocket.TextMessage, data)
}

// Renegotiate sends the participant a new offer so it starts receiving tracks
// added since the last negotiation. If a negotiation is already in flight (the
// client's first offer has not been answered yet, or the client has not
// answered our previous offer), the renegotiation is queued and runs as soon
// as the signaling state is stable again. Sending an offer mid-negotiation
// causes glare and the client drops it, leaving the newcomer with no video.
func (p *Participant) Renegotiate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.renegotiateLocked()
}

func (p *Participant) renegotiateLocked() {
	if p.PeerConnection == nil {
		return
	}
	if !p.initialNegotiationDone || p.PeerConnection.SignalingState() != webrtc.SignalingStateStable {
		p.pendingRenegotiation = true
		return
	}
	p.pendingRenegotiation = false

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

// errOfferCollision means the client offered while the SFU's own offer was
// still waiting for an answer.
var errOfferCollision = errors.New("offer collision: SFU offer pending, client offer ignored")

// HandleOffer applies an offer from the client and returns the SFU's answer,
// and whether this was the client's first offer (the caller then sends it the
// room's existing tracks).
//
// On an offer collision the SFU keeps its own offer and ignores the client's:
// Pion v3 refuses SetLocalDescription(rollback). The client is the polite
// side: when it receives our offer while its own is pending, the browser
// rolls its offer back, answers, and then offers again.
func (p *Participant) HandleOffer(sdp string) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pc := p.PeerConnection

	if pc.SignalingState() == webrtc.SignalingStateHaveLocalOffer {
		return "", false, errOfferCollision
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp}); err != nil {
		return "", false, fmt.Errorf("setting remote offer: %w", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", false, fmt.Errorf("creating answer: %w", err)
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", false, fmt.Errorf("setting local answer: %w", err)
	}

	answerBytes, _ := json.Marshal(SDPPayload{SDP: answer.SDP})
	p.Send(SignalMessage{Type: "answer", Payload: answerBytes})
	first := !p.initialNegotiationDone
	p.initialNegotiationDone = true
	if p.pendingRenegotiation {
		p.renegotiateLocked()
	}
	return answer.SDP, first, nil
}

// HandleAnswer applies the client's answer to an SFU renegotiation offer.
func (p *Participant) HandleAnswer(sdp string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.PeerConnection.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
		return fmt.Errorf("setting remote answer: %w", err)
	}
	if p.pendingRenegotiation {
		p.renegotiateLocked()
	}
	return nil
}

func (r *Room) AddTrack(track *webrtc.TrackLocalStaticRTP, ownerID string, source string) {
	r.mu.Lock()
	r.Tracks[track.ID()] = track
	r.TrackOwner[track.ID()] = ownerID
	r.TrackSource[track.ID()] = source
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
			if p.PeerConnection == nil || !p.initialNegotiationDone {
				// Not negotiated yet: SubscribeToExistingTracks picks this
				// track up once the client's first offer is answered.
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
				Source:   source,
				StreamID: track.StreamID(),
			})
			p.Send(SignalMessage{
				Type:    "track_info",
				Payload: infoPayload,
			})

			sender, err := addSendOnlyTrack(p.PeerConnection, track)
			if err != nil {
				log.Printf("[SFU] Failed to add track %s to participant %s: %v", track.ID(), p.ID, err)
				p.mu.Unlock()
				return
			}
			p.InputSenders[track.ID()] = sender
			p.mu.Unlock()
			go r.forwardRTCP(sender, track.ID())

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
		if _, already := p.InputSenders[trackID]; already || p.PeerConnection == nil {
			p.mu.Unlock()
			continue
		}
		owner, exists := r.Participants[ownerID]
		username := "Unknown"
		if exists {
			username = owner.Username
		}

		infoPayload, _ := json.Marshal(TrackInfoPayload{
			TrackID:  track.ID(),
			UserID:   ownerID,
			Username: username,
			Source:   r.TrackSource[trackID],
			StreamID: track.StreamID(),
		})
		p.Send(SignalMessage{
			Type:    "track_info",
			Payload: infoPayload,
		})

		sender, err := addSendOnlyTrack(p.PeerConnection, track)
		if err != nil {
			log.Printf("[SFU] Failed to add existing track %s to new participant %s: %v", trackID, p.ID, err)
			p.mu.Unlock()
			continue
		}
		p.InputSenders[trackID] = sender
		p.mu.Unlock()
		go r.forwardRTCP(sender, trackID)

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
	p.RemoteTracks[remoteTrack.ID()] = remoteTrack
	source := p.TrackSources[remoteTrack.ID()]
	p.mu.Unlock()

	// Broadcast this new track to everyone else in the room
	p.Room.AddTrack(localTrack, p.ID, source)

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

// forwardRTCP reads RTCP that a subscriber sends back for one forwarded track.
// Reading is required for the NACK interceptor to work, and keyframe requests
// (PLI/FIR) are passed on to the publisher: a subscriber's decoder can only
// start (or recover after loss) on a keyframe, and browsers otherwise send one
// only every few seconds or minutes.
func (r *Room) forwardRTCP(sender *webrtc.RTPSender, trackID string) {
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			return // sender stopped or peer connection closed
		}
		for _, pkt := range packets {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				r.RequestKeyframe(trackID)
			}
		}
	}
}

// RequestKeyframe asks the publisher of trackID to send a new keyframe.
// It returns true if a PLI was sent.
func (r *Room) RequestKeyframe(trackID string) bool {
	r.mu.RLock()
	owner := r.Participants[r.TrackOwner[trackID]]
	r.mu.RUnlock()
	if owner == nil {
		return false
	}
	return owner.requestKeyframe(trackID, time.Now())
}

func (p *Participant) requestKeyframe(trackID string, now time.Time) bool {
	p.mu.Lock()
	remote := p.RemoteTracks[trackID]
	pc := p.PeerConnection
	if remote == nil || pc == nil || remote.Kind() != webrtc.RTPCodecTypeVideo {
		p.mu.Unlock()
		return false
	}
	if last, ok := p.lastKeyframeRequest[trackID]; ok && now.Sub(last) < keyframeRequestInterval {
		p.mu.Unlock()
		return false
	}
	p.lastKeyframeRequest[trackID] = now
	p.mu.Unlock()

	err := pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(remote.SSRC())}})
	if err != nil {
		log.Printf("[SFU] Failed to send keyframe request for track %s to %s: %v", trackID, p.ID, err)
		return false
	}
	log.Printf("[SFU] Requested keyframe for track %s from %s", trackID, p.ID)
	return true
}

// RequestKeyframesForSubscriber asks the publishers of every track p receives
// for a keyframe, so a participant who just joined (or just finished
// renegotiating) sees video right away instead of a black tile.
func (r *Room) RequestKeyframesForSubscriber(p *Participant) {
	p.mu.Lock()
	trackIDs := make([]string, 0, len(p.InputSenders))
	for id := range p.InputSenders {
		trackIDs = append(trackIDs, id)
	}
	p.mu.Unlock()

	for _, id := range trackIDs {
		r.RequestKeyframe(id)
	}
}

// addSendOnlyTrack gives a forwarded track its own new m-line.
// PeerConnection.AddTrack would reuse any video transceiver that has no sender
// yet, including one the client opened as send-only (e.g. its second camera);
// the browser would then never play the forwarded track.
func addSendOnlyTrack(pc *webrtc.PeerConnection, track webrtc.TrackLocal) (*webrtc.RTPSender, error) {
	transceiver, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		return nil, fmt.Errorf("add transceiver: %w", err)
	}
	return transceiver.Sender(), nil
}

// RemoveTrack stops forwarding one published track (e.g. the picking-hand
// camera being turned off) without the publisher leaving the room.
func (r *Room) RemoveTrack(trackID string, ownerID string) {
	r.mu.Lock()
	if r.TrackOwner[trackID] != ownerID {
		r.mu.Unlock()
		return
	}
	source := r.TrackSource[trackID]
	delete(r.Tracks, trackID)
	delete(r.TrackOwner, trackID)
	delete(r.TrackSource, trackID)
	participants := make([]*Participant, 0, len(r.Participants))
	for _, p := range r.Participants {
		participants = append(participants, p)
	}
	r.mu.Unlock()

	for _, p := range participants {
		p.mu.Lock()
		if p.ID == ownerID {
			delete(p.OutputTracks, trackID)
			delete(p.RemoteTracks, trackID)
			delete(p.TrackSources, trackID)
			p.mu.Unlock()
			continue
		}
		sender, ok := p.InputSenders[trackID]
		delete(p.InputSenders, trackID)
		removed := false
		if ok && p.PeerConnection != nil {
			if err := p.PeerConnection.RemoveTrack(sender); err != nil {
				log.Printf("[SFU] Failed to remove track %s from participant %s: %v", trackID, p.ID, err)
			} else {
				removed = true
			}
		}
		if removed {
			p.renegotiateLocked()
		}
		p.mu.Unlock()
	}

	payload, _ := json.Marshal(TrackInfoPayload{TrackID: trackID, UserID: ownerID, Source: source})
	r.Broadcast(SignalMessage{Type: "track_removed", Payload: payload}, ownerID)
	log.Printf("[SFU] Track %s (%q) from participant %s removed", trackID, source, ownerID)
}
