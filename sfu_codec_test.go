package main

import (
	"strings"
	"testing"

	"github.com/pion/webrtc/v3"
)

func TestOfferAdvertisesStereoHighBitrateOpus(t *testing.T) {
	m := &webrtc.MediaEngine{}
	if err := registerCodecs(m); err != nil {
		t.Fatalf("registerCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	defer pc.Close()

	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("AddTransceiverFromKind: %v", err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}

	want := "a=fmtp:111 " + opusFmtp
	if !strings.Contains(offer.SDP, want) {
		t.Fatalf("offer missing %q:\n%s", want, offer.SDP)
	}
	if strings.Count(offer.SDP, "opus/48000/2") != 1 {
		t.Fatalf("expected exactly one Opus rtpmap:\n%s", offer.SDP)
	}
}

func TestAnswerKeepsStereoForTunedClientOffer(t *testing.T) {
	// The client (tuneOpusSdp) offers Opus with the same fmtp; the SFU answer
	// must echo stereo and the bitrate so the browser encodes at that level.
	m := &webrtc.MediaEngine{}
	if err := registerCodecs(m); err != nil {
		t.Fatalf("registerCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m))

	client, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.SetRemoteDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, err := server.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(answer.SDP, "stereo=1") || !strings.Contains(answer.SDP, "maxaveragebitrate=128000") {
		t.Fatalf("answer lost Opus tuning:\n%s", answer.SDP)
	}
}
