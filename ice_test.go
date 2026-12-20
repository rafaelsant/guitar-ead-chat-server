package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v3"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadICEConfigDefaults(t *testing.T) {
	cfg, err := LoadICEConfig(envMap(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.STUNURLs) != 1 || cfg.STUNURLs[0] != defaultSTUNURL {
		t.Errorf("expected default STUN, got %v", cfg.STUNURLs)
	}
	if cfg.HasTURN() {
		t.Error("expected no TURN by default")
	}
	if cfg.ICETransportPolicy != "all" {
		t.Errorf("expected policy all, got %q", cfg.ICETransportPolicy)
	}
	servers := cfg.ClientICEServers("u1", time.Now())
	if len(servers) != 1 || servers[0].Username != "" {
		t.Errorf("expected STUN-only client servers, got %+v", servers)
	}
}

func TestLoadICEConfigValidation(t *testing.T) {
	cases := map[string]map[string]string{
		"turn without credentials": {"TURN_URLS": "turn:t.example.com:3478"},
		"bad turn scheme":          {"TURN_URLS": "stun:t.example.com", "TURN_SECRET": "s"},
		"relay without turn":       {"ICE_TRANSPORT_POLICY": "relay"},
		"bad policy":               {"ICE_TRANSPORT_POLICY": "maybe"},
		"bad ttl":                  {"TURN_TTL": "soon"},
		"bad public ip":            {"PUBLIC_IP": "not-an-ip"},
		"port min only":            {"ICE_UDP_PORT_MIN": "50000"},
		"port range reversed":      {"ICE_UDP_PORT_MIN": "50100", "ICE_UDP_PORT_MAX": "50000"},
	}
	for name, env := range cases {
		if _, err := LoadICEConfig(envMap(env)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestClientICEServersStaticCredentials(t *testing.T) {
	cfg, err := LoadICEConfig(envMap(map[string]string{
		"TURN_URLS":       "turn:t.example.com:3478?transport=udp, turns:t.example.com:443?transport=tcp",
		"TURN_USERNAME":   "guitar",
		"TURN_CREDENTIAL": "pw",
		"STUN_URLS":       "none",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	servers := cfg.ClientICEServers("u1", time.Now())
	if len(servers) != 1 {
		t.Fatalf("expected only the TURN entry, got %+v", servers)
	}
	if len(servers[0].URLs) != 2 || servers[0].Username != "guitar" || servers[0].Credential != "pw" {
		t.Errorf("unexpected TURN entry: %+v", servers[0])
	}
	if got := cfg.ServerICEServers(time.Now()); got != nil {
		t.Errorf("expected no server ICE servers with STUN disabled, got %+v", got)
	}
}

func TestClientICEServersSharedSecret(t *testing.T) {
	cfg, err := LoadICEConfig(envMap(map[string]string{
		"TURN_URLS":            "turn:t.example.com:3478",
		"TURN_SECRET":          "north-star",
		"TURN_TTL":             "1h",
		"ICE_TRANSPORT_POLICY": "relay",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	servers := cfg.ClientICEServers("student42", now)
	if len(servers) != 2 {
		t.Fatalf("expected STUN + TURN, got %+v", servers)
	}
	turn := servers[1]

	wantUser := "1700003600:student42"
	if turn.Username != wantUser {
		t.Errorf("username = %q, want %q", turn.Username, wantUser)
	}
	mac := hmac.New(sha1.New, []byte("north-star"))
	mac.Write([]byte(wantUser))
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if turn.Credential != want {
		t.Errorf("credential = %v, want %v", turn.Credential, want)
	}
}

func TestJoinedPayloadJSON(t *testing.T) {
	cfg, err := LoadICEConfig(envMap(map[string]string{
		"TURN_URLS":       "turns:t.example.com:443?transport=tcp",
		"TURN_USERNAME":   "guitar",
		"TURN_CREDENTIAL": "pw",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := NewSignalingServer(nil, nil, cfg)
	data, _ := json.Marshal(s.joinedPayload("u1", "sfu", time.Now()))
	got := string(data)
	for _, want := range []string{
		`"userId":"u1"`, `"callType":"sfu"`, `"iceTransportPolicy":"all"`,
		`{"urls":["stun:stun.l.google.com:19302"]}`,
		`{"urls":["turns:t.example.com:443?transport=tcp"],"username":"guitar","credential":"pw"}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("joined payload %s\nmissing %s", got, want)
		}
	}
}

func TestCloudflareTURN(t *testing.T) {
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/key123/credentials/generate-ice-servers" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		calls++
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("unexpected auth header %q", got)
		}
		var body map[string]int
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["ttl"] != 7200 {
			t.Errorf("unexpected ttl %v", body["ttl"])
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"iceServers":[{"urls":["stun:stun.cloudflare.com:3478"]},{"urls":["turn:turn.cloudflare.com:3478?transport=udp","turns:turn.cloudflare.com:443?transport=tcp"],"username":"opaque","credential":"secret"}]}`))
	}))
	defer api.Close()

	cfg, err := LoadICEConfig(envMap(map[string]string{
		"TURN_PROVIDER":             "cloudflare",
		"CLOUDFLARE_TURN_KEY_ID":    "key123",
		"CLOUDFLARE_TURN_API_TOKEN": "tok",
		"TURN_TTL":                  "2h",
		"ICE_TRANSPORT_POLICY":      "relay",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cf, ok := cfg.TURN.(*CloudflareTURN)
	if !ok {
		t.Fatalf("expected the Cloudflare provider, got %T", cfg.TURN)
	}
	cf.baseURL = api.URL

	now := time.Now()
	servers := cfg.ClientICEServers("u1", now)
	if len(servers) != 2 || servers[1].Username != "opaque" || servers[1].Credential != "secret" {
		t.Fatalf("unexpected servers: %+v", servers)
	}
	// Cached until half the TTL has passed.
	cfg.ClientICEServers("u2", now.Add(30*time.Minute))
	if calls != 1 {
		t.Errorf("expected 1 API call while cached, got %d", calls)
	}
	cfg.ClientICEServers("u3", now.Add(61*time.Minute))
	if calls != 2 {
		t.Errorf("expected a refresh after half the TTL, got %d calls", calls)
	}

	// API failure falls back to STUN only.
	cf.baseURL = api.URL + "/broken"
	cf.cached = nil
	servers = cfg.ClientICEServers("u4", now)
	if len(servers) != 1 || servers[0].URLs[0] != defaultSTUNURL {
		t.Errorf("expected STUN fallback, got %+v", servers)
	}
}

func TestCloudflareConfigValidation(t *testing.T) {
	if _, err := LoadICEConfig(envMap(map[string]string{"TURN_PROVIDER": "cloudflare"})); err == nil {
		t.Error("expected an error without Cloudflare key")
	}
	if _, err := LoadICEConfig(envMap(map[string]string{"TURN_PROVIDER": "twilio"})); err == nil {
		t.Error("expected an error for an unknown provider")
	}
}

func TestSFURelayOnly(t *testing.T) {
	cfg, err := LoadICEConfig(envMap(map[string]string{
		"TURN_URLS":                "turn:t.example.com:3478",
		"TURN_USERNAME":            "guitar",
		"TURN_CREDENTIAL":          "pw",
		"SFU_ICE_TRANSPORT_POLICY": "relay",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ServerTransportPolicy() != webrtc.ICETransportPolicyRelay {
		t.Errorf("expected relay policy for the SFU")
	}
	servers := cfg.ServerICEServers(time.Now())
	hasTURN := false
	for _, s := range servers {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") && s.Username == "guitar" {
				hasTURN = true
			}
		}
	}
	if !hasTURN {
		t.Errorf("expected the SFU to get the TURN server, got %+v", servers)
	}
}

func TestSFURelayOnlyNeedsTURN(t *testing.T) {
	if _, err := LoadICEConfig(envMap(map[string]string{"SFU_ICE_TRANSPORT_POLICY": "relay"})); err == nil {
		t.Error("expected an error without TURN configured")
	}
	if _, err := LoadICEConfig(envMap(map[string]string{"SFU_ICE_TRANSPORT_POLICY": "bogus"})); err == nil {
		t.Error("expected an error for an invalid policy")
	}
}

// fakeTURN stands in for any relay provider.
type fakeTURN struct{ err error }

func (f fakeTURN) ICEServers(userID string, now time.Time) ([]webrtc.ICEServer, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []webrtc.ICEServer{{URLs: []string{"turn:fake.example.com"}, Username: userID, Credential: "x"}}, nil
}

func (f fakeTURN) Describe() string { return "fake" }

func TestICEConfigUsesAnyTURNProvider(t *testing.T) {
	cfg := ICEConfig{STUNURLs: []string{defaultSTUNURL}, TURN: fakeTURN{}, SFURelayOnly: true}
	servers := cfg.ClientICEServers("u1", time.Now())
	if len(servers) != 1 || servers[0].Username != "u1" {
		t.Errorf("expected the provider's servers, got %+v", servers)
	}
	if got := cfg.ServerICEServers(time.Now()); len(got) != 1 || got[0].Username != "sfu" {
		t.Errorf("relay-only SFU should get the provider's servers, got %+v", got)
	}

	cfg.TURN = fakeTURN{err: errors.New("down")}
	servers = cfg.ClientICEServers("u1", time.Now())
	if len(servers) != 1 || servers[0].URLs[0] != defaultSTUNURL {
		t.Errorf("expected STUN fallback when the provider fails, got %+v", servers)
	}
}
