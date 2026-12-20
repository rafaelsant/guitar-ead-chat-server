package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
)

// testClient is a minimal Pion-based stand-in for the Flutter client: it
// joins an SFU room over the real WebSocket protocol and answers renegotiations.
type testClient struct {
	t      *testing.T
	uid    string
	conn   *websocket.Conn
	sendMu sync.Mutex
	pc     *webrtc.PeerConnection

	joined   chan JoinedPayload
	gotTrack chan *webrtc.TrackRemote
	// onNewPC lets a test add tracks before the first offer is sent.
	onNewPC func(pc *webrtc.PeerConnection)
}

func (c *testClient) send(msgType string, payload interface{}) {
	data, _ := json.Marshal(payload)
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if err := c.conn.WriteJSON(SignalMessage{Type: msgType, Payload: data}); err != nil {
		c.t.Logf("[%s] send %s: %v", c.uid, msgType, err)
	}
}

func dialTestClient(t *testing.T, serverURL, roomID, uid string, onNewPC func(*webrtc.PeerConnection)) *testClient {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := &testClient{
		t: t, uid: uid, conn: conn,
		joined:   make(chan JoinedPayload, 1),
		gotTrack: make(chan *webrtc.TrackRemote, 4),
		onNewPC:  onNewPC,
	}
	go c.readLoop()
	c.send("join", JoinPayload{RoomID: roomID, Token: "dev-token-" + uid, Username: uid, CallType: "sfu"})
	return c
}

func (c *testClient) readLoop() {
	for {
		var msg SignalMessage
		if err := c.conn.ReadJSON(&msg); err != nil {
			return
		}
		switch msg.Type {
		case "joined":
			var jp JoinedPayload
			_ = json.Unmarshal(msg.Payload, &jp)
			c.startPeerConnection()
			c.joined <- jp
		case "offer":
			var sdp SDPPayload
			_ = json.Unmarshal(msg.Payload, &sdp)
			if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: sdp.SDP}); err != nil {
				c.t.Logf("[%s] set offer: %v", c.uid, err)
				continue
			}
			answer, _ := c.pc.CreateAnswer(nil)
			_ = c.pc.SetLocalDescription(answer)
			c.send("answer", SDPPayload{SDP: answer.SDP})
		case "answer":
			var sdp SDPPayload
			_ = json.Unmarshal(msg.Payload, &sdp)
			if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp.SDP}); err != nil {
				c.t.Logf("[%s] set answer: %v", c.uid, err)
			}
		case "candidate":
			var cand CandidatePayload
			_ = json.Unmarshal(msg.Payload, &cand)
			_ = c.pc.AddICECandidate(cand.Candidate)
		}
	}
}

func (c *testClient) startPeerConnection() {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		c.t.Errorf("new pc: %v", err)
		return
	}
	c.pc = pc
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand != nil {
			c.send("candidate", CandidatePayload{Candidate: cand.ToJSON()})
		}
	})
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { c.gotTrack <- tr })
	if c.onNewPC != nil {
		c.onNewPC(pc)
	}
	offer, _ := pc.CreateOffer(nil)
	_ = pc.SetLocalDescription(offer)
	c.send("offer", SDPPayload{SDP: offer.SDP})
}

func (c *testClient) close() {
	_ = c.conn.Close()
	if c.pc != nil {
		_ = c.pc.Close()
	}
}

// TestSFUForwardsVideoAndKeyframeRequests checks the path that makes a
// second participant see the first one's camera: the SFU forwards RTP, asks
// the publisher for a keyframe when the subscriber connects, and passes on the
// subscriber's own PLIs.
func TestSFUForwardsVideoAndKeyframeRequests(t *testing.T) {
	if err := initWebRTC(ICEConfig{}); err != nil {
		t.Fatalf("initWebRTC: %v", err)
	}
	cfg, _ := LoadICEConfig(envMap(map[string]string{"STUN_URLS": "none"}))
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", NewSignalingServer(&Authenticator{useDevMode: true}, nil, cfg).HandleConnection)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Publisher: sends a VP8 video track and counts PLIs it receives.
	videoTrack, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "teacher-cam", "teacher-stream")
	if err != nil {
		t.Fatal(err)
	}
	plis := make(chan struct{}, 16)
	teacher := dialTestClient(t, srv.URL, "lesson-1", "teacher", func(pc *webrtc.PeerConnection) {
		sender, err := pc.AddTrack(videoTrack)
		if err != nil {
			t.Errorf("add track: %v", err)
			return
		}
		go func() {
			for {
				pkts, _, err := sender.ReadRTCP()
				if err != nil {
					return
				}
				for _, p := range pkts {
					if _, ok := p.(*rtcp.PictureLossIndication); ok {
						plis <- struct{}{}
					}
				}
			}
		}()
	})
	defer teacher.close()

	jp := waitFor(t, teacher.joined, "teacher joined")
	if jp.IceTransportPolicy != "all" {
		t.Errorf("unexpected policy %q", jp.IceTransportPolicy)
	}

	// Keep sending fake VP8 packets, as a camera would.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		seq := uint16(0)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				seq++
				_ = videoTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(seq) * 3000, Marker: true},
					Payload: []byte{0x10, 0x00, 0x00, 0x00},
				})
			}
		}
	}()

	// Wait until the SFU has the teacher's track before the student joins,
	// so the student goes through SubscribeToExistingTracks.
	deadline := time.Now().Add(10 * time.Second)
	for {
		roomsMu.Lock()
		r := rooms["lesson-1"]
		roomsMu.Unlock()
		if r != nil {
			r.mu.RLock()
			n := len(r.Tracks)
			r.mu.RUnlock()
			if n > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("SFU never received the teacher's track")
		}
		time.Sleep(50 * time.Millisecond)
	}
	drain(plis)

	// Student: like the real app, offers its own camera track on join.
	studentCam, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, "student-cam", "student-stream")
	student := dialTestClient(t, srv.URL, "lesson-1", "student", func(pc *webrtc.PeerConnection) {
		if _, err := pc.AddTrack(studentCam); err != nil {
			t.Errorf("student add track: %v", err)
		}
	})
	defer student.close()
	waitFor(t, student.joined, "student joined")

	// 1. The student receives the teacher's video, with RTP flowing.
	track := waitFor(t, student.gotTrack, "student receives teacher track")
	if track.Kind() != webrtc.RTPCodecTypeVideo {
		t.Fatalf("expected video track, got %s", track.Kind())
	}
	if err := track.SetReadDeadline(time.Now().Add(5 * time.Second)); err == nil {
		if _, _, err := track.ReadRTP(); err != nil {
			t.Fatalf("student got no RTP: %v", err)
		}
	}

	// 2. The SFU asked the teacher for a keyframe when the student connected.
	waitFor(t, plis, "keyframe request on student join")

	// 3. A PLI sent by the student is forwarded to the teacher.
	time.Sleep(keyframeRequestInterval + 100*time.Millisecond)
	drain(plis)
	if err := student.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}}); err != nil {
		t.Fatalf("student write PLI: %v", err)
	}
	waitFor(t, plis, "student's PLI forwarded to teacher")
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

func drain[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
