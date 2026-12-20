package main

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/pion/ice/v2"
	"github.com/pion/transport/v2/stdnet"
	"github.com/pion/turn/v2"
	"github.com/pion/webrtc/v3"
)

func TestICENetKeepsWorkingNetwork(t *testing.T) {
	if _, ok := iceNet(stdnet.NewNet); ok {
		t.Skip("this machine cannot list interfaces either")
	}
}

// Simulates Android 11+, where listing interfaces fails: the SFU must still
// connect through a TURN relay.
func TestRelayOnlySFUWithoutInterfaceList(t *testing.T) {
	failing := func() (*stdnet.Net, error) {
		return nil, errors.New("route ip+net: netlinkrib: permission denied")
	}
	n, ok := iceNet(failing)
	if !ok {
		t.Fatal("expected a fallback network when listing interfaces fails")
	}

	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	key := turn.GenerateAuthKey("u", "test", "p")
	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:       "test",
		AuthHandler: func(user, _ string, _ net.Addr) ([]byte, bool) { return key, user == "u" },
		PacketConnConfigs: []turn.PacketConnConfig{{
			PacketConn:            udp,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	turnURL := "turn:" + udp.LocalAddr().String() + "?transport=udp"
	servers := []webrtc.ICEServer{{URLs: []string{turnURL}, Username: "u", Credential: "p"}}

	se := webrtc.SettingEngine{}
	se.SetNet(n)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	sfu, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{
		ICEServers: servers, ICETransportPolicy: webrtc.ICETransportPolicyRelay,
	})
	if err != nil {
		t.Fatalf("SFU peer connection without interface list: %v", err)
	}
	defer sfu.Close()
	cli, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: servers, ICETransportPolicy: webrtc.ICETransportPolicyRelay})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	connected := make(chan struct{})
	sfu.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		if s == webrtc.ICEConnectionStateConnected {
			close(connected)
		}
	})
	if _, err := cli.CreateDataChannel("x", nil); err != nil {
		t.Fatal(err)
	}
	offer, _ := cli.CreateOffer(nil)
	g := webrtc.GatheringCompletePromise(cli)
	_ = cli.SetLocalDescription(offer)
	<-g
	if err := sfu.SetRemoteDescription(*cli.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := sfu.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("creating answer: %v", err)
	}
	g = webrtc.GatheringCompletePromise(sfu)
	_ = sfu.SetLocalDescription(answer)
	<-g
	_ = cli.SetRemoteDescription(*sfu.LocalDescription())
	select {
	case <-connected:
	case <-time.After(15 * time.Second):
		t.Fatal("SFU never connected through the relay")
	}
}
