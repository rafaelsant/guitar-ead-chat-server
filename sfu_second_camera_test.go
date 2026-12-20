package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v3"
	"github.com/pion/webrtc/v3/pkg/media"
)

// camClient is a minimal stand-in for the Flutter client: it joins over the
// WebSocket, answers the SFU's renegotiation offers and records what it sees.
type camClient struct {
	t      *testing.T
	uid    string
	conn   *websocket.Conn
	wsMu   sync.Mutex
	pc     *webrtc.PeerConnection
	pcMu   sync.Mutex
	events chan SignalMessage

	// Pion gathers candidates in the background, so one can be ready before
	// the offer is on the wire. Browsers send the offer first; so do we.
	offerSent     chan struct{}
	offerSentOnce sync.Once

	mu         sync.Mutex
	trackInfo  map[string]TrackInfoPayload // trackId -> info
	gotTracks  map[string]*webrtc.TrackRemote
	rtpPackets map[string]int
}

func newCamClient(t *testing.T, srvURL, uid string) *camClient {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(srvURL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("pc: %v", err)
	}
	c := &camClient{
		t: t, uid: uid, conn: conn, pc: pc,
		events:     make(chan SignalMessage, 100),
		offerSent:  make(chan struct{}),
		trackInfo:  map[string]TrackInfoPayload{},
		gotTracks:  map[string]*webrtc.TrackRemote{},
		rtpPackets: map[string]int{},
	}
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand == nil {
			return
		}
		go func() {
			<-c.offerSent
			c.send("candidate", CandidatePayload{Candidate: cand.ToJSON()})
		}()
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		c.mu.Lock()
		c.gotTracks[tr.ID()] = tr
		c.mu.Unlock()
		go func() {
			buf := make([]byte, 1500)
			for {
				if _, _, err := tr.Read(buf); err != nil {
					return
				}
				c.mu.Lock()
				c.rtpPackets[tr.ID()]++
				c.mu.Unlock()
			}
		}()
	})
	go c.readLoop()
	t.Cleanup(func() {
		_ = conn.Close()
		_ = pc.Close()
	})
	return c
}

func (c *camClient) send(typ string, payload interface{}) {
	b, _ := json.Marshal(payload)
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	_ = c.conn.WriteJSON(SignalMessage{Type: typ, Payload: b})
}

func (c *camClient) readLoop() {
	for {
		var msg SignalMessage
		if err := c.conn.ReadJSON(&msg); err != nil {
			close(c.events)
			return
		}
		switch msg.Type {
		case "offer":
			var p SDPPayload
			_ = json.Unmarshal(msg.Payload, &p)
			c.pcMu.Lock()
			if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: p.SDP}); err != nil {
				c.pcMu.Unlock()
				c.t.Errorf("[%s] set remote offer: %v", c.uid, err)
				continue
			}
			ans, _ := c.pc.CreateAnswer(nil)
			_ = c.pc.SetLocalDescription(ans)
			c.pcMu.Unlock()
			c.send("answer", SDPPayload{SDP: ans.SDP})
		case "answer":
			var p SDPPayload
			_ = json.Unmarshal(msg.Payload, &p)
			c.pcMu.Lock()
			if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: p.SDP}); err != nil {
				c.t.Errorf("[%s] set remote answer: %v", c.uid, err)
			}
			c.pcMu.Unlock()
		case "candidate":
			var p CandidatePayload
			_ = json.Unmarshal(msg.Payload, &p)
			_ = c.pc.AddICECandidate(p.Candidate)
		case "track_info":
			var p TrackInfoPayload
			_ = json.Unmarshal(msg.Payload, &p)
			c.mu.Lock()
			c.trackInfo[p.TrackID] = p
			c.mu.Unlock()
		}
		c.events <- msg
	}
}

func (c *camClient) join(room string) {
	// Unique per run so -count=N runs never share a room.
	room = fmt.Sprintf("%s-%p", room, c.t)
	c.send("join", JoinPayload{RoomID: room, Token: "dev-token-" + c.uid, Username: c.uid, CallType: "sfu"})
	c.waitFor("joined", 5*time.Second)
}

// offer sends a fresh offer from the client (like the Flutter client does after addTrack).
func (c *camClient) offer() {
	c.pcMu.Lock()
	o, err := c.pc.CreateOffer(nil)
	if err == nil {
		err = c.pc.SetLocalDescription(o)
	}
	c.pcMu.Unlock()
	if err != nil {
		c.t.Fatalf("[%s] offer: %v", c.uid, err)
	}
	c.send("offer", SDPPayload{SDP: o.SDP})
	c.offerSentOnce.Do(func() { close(c.offerSent) })
}

// recvOnlyOffer opens the negotiation for a client that only watches.
func (c *camClient) recvOnlyOffer() {
	c.pcMu.Lock()
	_, err := c.pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	c.pcMu.Unlock()
	if err != nil {
		c.t.Fatal(err)
	}
	c.offer()
}

func (c *camClient) waitFor(typ string, d time.Duration) SignalMessage {
	deadline := time.After(d)
	for {
		select {
		case m, ok := <-c.events:
			if !ok {
				c.t.Fatalf("[%s] socket closed waiting for %s", c.uid, typ)
			}
			if m.Type == typ {
				return m
			}
		case <-deadline:
			c.t.Fatalf("[%s] timed out waiting for %s", c.uid, typ)
		}
	}
}

func (c *camClient) addVideo(trackID, streamID string) *webrtc.TrackLocalStaticSample {
	tr, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, trackID, streamID)
	if err != nil {
		c.t.Fatal(err)
	}
	c.pcMu.Lock()
	_, err = c.pc.AddTrack(tr)
	c.pcMu.Unlock()
	if err != nil {
		c.t.Fatal(err)
	}
	return tr
}

func pumpSamples(ctx context.Context, tracks ...*webrtc.TrackLocalStaticSample) {
	frame := make([]byte, 200)
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for _, tr := range tracks {
				_ = tr.WriteSample(media.Sample{Data: frame, Duration: 30 * time.Millisecond})
			}
		}
	}
}

func eventuallyTrue(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func startCamTestServer(t *testing.T) *httptest.Server {
	if err := initWebRTC(ICEConfig{}); err != nil {
		t.Fatalf("initWebRTC: %v", err)
	}
	cfg, _ := LoadICEConfig(envMap(map[string]string{"STUN_URLS": "none"}))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", NewSignalingServer(&Authenticator{useDevMode: true}, nil, cfg).HandleConnection)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// A teacher publishes a fretting-hand camera and a picking-hand camera; a student
// in the same SFU room must receive both, labelled, and lose the second one when
// the teacher turns it off.
func TestSFUForwardsSecondCameraWithSource(t *testing.T) {
	srv := startCamTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	teacher := newCamClient(t, srv.URL, "teacher")
	student := newCamClient(t, srv.URL, "student")

	teacher.join("room-cam2")
	cam1 := teacher.addVideo("cam1-track", "cam1-stream")
	teacher.offer()
	teacher.waitFor("answer", 5*time.Second)
	go pumpSamples(ctx, cam1)

	// The student only receives here. Like the real client it opens the
	// negotiation itself; the SFU then offers the teacher's tracks.
	student.join("room-cam2")
	student.recvOnlyOffer()

	eventuallyTrue(t, 10*time.Second, "student receives camera 1", func() bool {
		student.mu.Lock()
		defer student.mu.Unlock()
		return student.rtpPackets["cam1-track"] > 5
	})

	// Teacher turns on the picking-hand camera mid-call.
	teacher.send("track_source", TrackSourcePayload{TrackID: "cam2-track", Source: "camera2"})
	cam2 := teacher.addVideo("cam2-track", "cam2-stream")
	teacher.offer()
	go pumpSamples(ctx, cam2)

	eventuallyTrue(t, 10*time.Second, "student receives camera 2", func() bool {
		student.mu.Lock()
		defer student.mu.Unlock()
		return student.rtpPackets["cam2-track"] > 5
	})
	student.mu.Lock()
	info := student.trackInfo["cam2-track"]
	cam1Info := student.trackInfo["cam1-track"]
	student.mu.Unlock()
	if info.Source != "camera2" || info.UserID != "teacher" {
		t.Fatalf("camera 2 track_info = %+v, want source camera2 from teacher", info)
	}
	if cam1Info.Source != "" {
		t.Fatalf("camera 1 should have no source label, got %q", cam1Info.Source)
	}

	// Teacher turns the picking-hand camera off.
	teacher.send("track_ended", TrackSourcePayload{TrackID: "cam2-track"})
	m := student.waitFor("track_removed", 5*time.Second)
	var removed TrackInfoPayload
	_ = json.Unmarshal(m.Payload, &removed)
	if removed.TrackID != "cam2-track" || removed.UserID != "teacher" || removed.Source != "camera2" {
		t.Fatalf("track_removed = %+v", removed)
	}

	// Camera 1 keeps flowing afterwards.
	student.mu.Lock()
	before := student.rtpPackets["cam1-track"]
	student.mu.Unlock()
	eventuallyTrue(t, 5*time.Second, "camera 1 still flowing", func() bool {
		student.mu.Lock()
		defer student.mu.Unlock()
		return student.rtpPackets["cam1-track"] > before+5
	})
}

// A student who joins after the second camera is already on gets both cameras.
func TestSFULateJoinerGetsSecondCamera(t *testing.T) {
	srv := startCamTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	teacher := newCamClient(t, srv.URL, "teacher2")
	teacher.join("room-late")
	teacher.send("track_source", TrackSourcePayload{TrackID: "t2-cam2", Source: "camera2"})
	c1 := teacher.addVideo("t2-cam1", "s1")
	c2 := teacher.addVideo("t2-cam2", "s2")
	teacher.offer()
	teacher.waitFor("answer", 5*time.Second)
	go pumpSamples(ctx, c1, c2)
	time.Sleep(500 * time.Millisecond)

	student := newCamClient(t, srv.URL, "student2")
	student.join("room-late")
	student.recvOnlyOffer()

	eventuallyTrue(t, 10*time.Second, "late joiner receives both cameras", func() bool {
		student.mu.Lock()
		defer student.mu.Unlock()
		return student.rtpPackets["t2-cam1"] > 5 && student.rtpPackets["t2-cam2"] > 5
	})
	student.mu.Lock()
	defer student.mu.Unlock()
	if student.trackInfo["t2-cam2"].Source != "camera2" {
		t.Fatalf("late joiner track_info for cam2 = %+v", student.trackInfo["t2-cam2"])
	}
}
