package main

import (
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/pion/ice/v2"
	"github.com/pion/transport/v2"
	"github.com/pion/transport/v2/stdnet"
	"github.com/pion/webrtc/v3"
)

const defaultSTUNURL = "stun:stun.l.google.com:19302"

// ICEConfig holds the STUN/TURN settings read from the environment.
//
// Clients behind strict NATs or firewalls (UDP blocked, symmetric NAT,
// corporate/school proxies) can only connect through a TURN relay. The relay
// list is sent to clients in the `joined` message so it can change without
// rebuilding the Flutter app.
//
// Environment variables:
//
//	STUN_URLS             comma-separated STUN URLs (default: Google STUN; "none" disables)
//	TURN_PROVIDER         "" (default: use TURN_URLS below) or "cloudflare"
//	CLOUDFLARE_TURN_KEY_ID     Cloudflare Realtime TURN key ID (TURN_PROVIDER=cloudflare)
//	CLOUDFLARE_TURN_API_TOKEN  that key's API token; stays on the server
//	TURN_URLS             comma-separated TURN URLs, e.g.
//	                      "turn:turn.example.com:3478?transport=udp,turns:turn.example.com:443?transport=tcp"
//	TURN_SECRET           shared secret (coturn `use-auth-secret` / `static-auth-secret`).
//	                      When set, short-lived credentials are minted per user.
//	TURN_USERNAME         static TURN username (used only when TURN_SECRET is empty)
//	TURN_CREDENTIAL       static TURN password (used only when TURN_SECRET is empty)
//	TURN_TTL              lifetime of minted credentials (Go duration, default 12h)
//	ICE_TRANSPORT_POLICY  "all" (default) or "relay" to force clients through TURN (testing)
//	PUBLIC_IP             public IP of this server, advertised as the SFU's host candidate
//	                      (needed when the server sits behind 1:1 NAT, e.g. a cloud VM)
//	ICE_UDP_PORT_MIN/MAX  restrict the SFU's UDP ports so a firewall can open a fixed range
//	SFU_ICE_TRANSPORT_POLICY  "all" (default) or "relay": the SFU itself sends and
//	                      receives media only through TURN. For a server with no public
//	                      IP or open ports (home PC behind CGNAT); also keeps the
//	                      host's own IP out of the candidates sent to clients.
type ICEConfig struct {
	STUNURLs []string
	// TURN supplies relay credentials (nil when no relay is configured).
	// Adapters: CloudflareTURN (cloudflare_turn.go) and CoturnTURN (turn.go).
	TURN               TURNProvider
	TURNTTL            time.Duration
	ICETransportPolicy string
	// SFURelayOnly makes the SFU's own peer connections gather only TURN relay
	// candidates (SFU_ICE_TRANSPORT_POLICY=relay).
	SFURelayOnly bool
	PublicIPs    []string
	UDPPortMin   uint16
	UDPPortMax   uint16
}

// LoadICEConfig reads the ICE configuration using the given lookup function
// (os.Getenv in production; a map in tests).
func LoadICEConfig(getenv func(string) string) (ICEConfig, error) {
	cfg := ICEConfig{
		STUNURLs:  []string{defaultSTUNURL},
		TURNTTL:   12 * time.Hour,
		PublicIPs: splitList(getenv("PUBLIC_IP")),
	}
	turnURLs := splitList(getenv("TURN_URLS"))

	if v := strings.TrimSpace(getenv("STUN_URLS")); v != "" {
		if strings.EqualFold(v, "none") {
			cfg.STUNURLs = nil
		} else {
			cfg.STUNURLs = splitList(v)
		}
	}

	if v := getenv("TURN_TTL"); v != "" {
		ttl, err := time.ParseDuration(v)
		if err != nil || ttl <= 0 {
			return cfg, fmt.Errorf("invalid TURN_TTL %q: must be a positive duration like 12h", v)
		}
		cfg.TURNTTL = ttl
	}

	switch policy := strings.ToLower(strings.TrimSpace(getenv("ICE_TRANSPORT_POLICY"))); policy {
	case "", "all":
		cfg.ICETransportPolicy = "all"
	case "relay":
		cfg.ICETransportPolicy = "relay"
	default:
		return cfg, fmt.Errorf("invalid ICE_TRANSPORT_POLICY %q: use \"all\" or \"relay\"", policy)
	}

	switch policy := strings.ToLower(strings.TrimSpace(getenv("SFU_ICE_TRANSPORT_POLICY"))); policy {
	case "", "all":
	case "relay":
		cfg.SFURelayOnly = true
	default:
		return cfg, fmt.Errorf("invalid SFU_ICE_TRANSPORT_POLICY %q: use \"all\" or \"relay\"", policy)
	}

	switch provider := strings.ToLower(strings.TrimSpace(getenv("TURN_PROVIDER"))); provider {
	case "":
	case "cloudflare":
		keyID, token := getenv("CLOUDFLARE_TURN_KEY_ID"), getenv("CLOUDFLARE_TURN_API_TOKEN")
		if keyID == "" || token == "" {
			return cfg, fmt.Errorf("TURN_PROVIDER=cloudflare needs CLOUDFLARE_TURN_KEY_ID and CLOUDFLARE_TURN_API_TOKEN")
		}
		if len(turnURLs) > 0 {
			return cfg, fmt.Errorf("set either TURN_PROVIDER=cloudflare or TURN_URLS, not both")
		}
		cfg.TURN = NewCloudflareTURN(keyID, token, cfg.TURNTTL)
	default:
		return cfg, fmt.Errorf("invalid TURN_PROVIDER %q: use \"cloudflare\" or leave it empty", provider)
	}

	if len(turnURLs) > 0 {
		coturn, err := NewCoturnTURN(cfg.STUNURLs, turnURLs, getenv("TURN_SECRET"),
			getenv("TURN_USERNAME"), getenv("TURN_CREDENTIAL"), cfg.TURNTTL)
		if err != nil {
			return cfg, err
		}
		cfg.TURN = coturn
	}
	if cfg.SFURelayOnly && !cfg.HasTURN() {
		return cfg, fmt.Errorf("SFU_ICE_TRANSPORT_POLICY=relay needs TURN_URLS or TURN_PROVIDER")
	}
	if cfg.ICETransportPolicy == "relay" && !cfg.HasTURN() {
		return cfg, fmt.Errorf("ICE_TRANSPORT_POLICY=relay needs TURN_URLS or TURN_PROVIDER")
	}

	for _, ip := range cfg.PublicIPs {
		if net.ParseIP(ip) == nil {
			return cfg, fmt.Errorf("invalid PUBLIC_IP entry %q", ip)
		}
	}

	minStr, maxStr := getenv("ICE_UDP_PORT_MIN"), getenv("ICE_UDP_PORT_MAX")
	if minStr != "" || maxStr != "" {
		lo, err1 := strconv.ParseUint(minStr, 10, 16)
		hi, err2 := strconv.ParseUint(maxStr, 10, 16)
		if err1 != nil || err2 != nil || lo == 0 || lo > hi {
			return cfg, fmt.Errorf("invalid ICE_UDP_PORT_MIN/MAX %q-%q: set both, with 0 < min <= max", minStr, maxStr)
		}
		cfg.UDPPortMin, cfg.UDPPortMax = uint16(lo), uint16(hi)
	}

	return cfg, nil
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// HasTURN reports whether a TURN relay is configured.
func (c ICEConfig) HasTURN() bool { return c.TURN != nil }

// ClientICEServers returns the ICE servers a browser should use: STUN only
// when no relay is configured, otherwise what the TURN provider hands out.
// If the provider fails (e.g. Cloudflare can't be reached) it falls back to
// STUN only, so calls still work on ordinary networks.
func (c ICEConfig) ClientICEServers(userID string, now time.Time) []webrtc.ICEServer {
	if c.TURN == nil {
		return c.stunOnly()
	}
	servers, err := c.TURN.ICEServers(userID, now)
	if err != nil {
		log.Printf("[ICE] TURN credentials unavailable, sending STUN only: %v", err)
		return c.stunOnly()
	}
	return servers
}

// ServerICEServers returns the ICE servers for the SFU's own peer connections.
// Normally the SFU only needs STUN to learn its public address: clients that
// cannot reach it directly relay through TURN themselves, so allocating relays
// on the server side too would just double the TURN traffic. With
// SFU_ICE_TRANSPORT_POLICY=relay the server has no reachable address of its
// own, so it gets the TURN servers too.
func (c ICEConfig) ServerICEServers(now time.Time) []webrtc.ICEServer {
	if c.SFURelayOnly {
		return c.ClientICEServers("sfu", now)
	}
	return c.stunOnly()
}

// ServerTransportPolicy is the ICE transport policy for the SFU's own peer connections.
func (c ICEConfig) ServerTransportPolicy() webrtc.ICETransportPolicy {
	if c.SFURelayOnly {
		return webrtc.ICETransportPolicyRelay
	}
	return webrtc.ICETransportPolicyAll
}

func (c ICEConfig) stunOnly() []webrtc.ICEServer {
	if len(c.STUNURLs) == 0 {
		return nil
	}
	return []webrtc.ICEServer{{URLs: c.STUNURLs}}
}

// ApplyToSettingEngine configures the SFU's ICE agent (public IP, port range).
func (c ICEConfig) ApplyToSettingEngine(se *webrtc.SettingEngine) error {
	if n, ok := iceNet(stdnet.NewNet); ok {
		se.SetNet(n)
		// mDNS needs the interface list too; it only hides LAN IPs, which a
		// server never needs to do.
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	}
	if len(c.PublicIPs) > 0 {
		se.SetNAT1To1IPs(c.PublicIPs, webrtc.ICECandidateTypeHost)
	}
	if c.UDPPortMin != 0 {
		if err := se.SetEphemeralUDPPortRange(c.UDPPortMin, c.UDPPortMax); err != nil {
			return fmt.Errorf("setting UDP port range: %w", err)
		}
	}
	return nil
}

// LogSummary prints the effective ICE configuration without secrets.
func (c ICEConfig) LogSummary() {
	log.Printf("[ICE] STUN: %v", c.STUNURLs)
	if c.TURN != nil {
		log.Printf("[ICE] TURN: %s", c.TURN.Describe())
	} else {
		log.Printf("[ICE] TURN: not configured — clients on strict networks may fail to connect")
	}
	log.Printf("[ICE] Client transport policy: %s", c.ICETransportPolicy)
	if c.SFURelayOnly {
		log.Printf("[ICE] SFU transport policy: relay (media goes through TURN only)")
	}
	if len(c.PublicIPs) > 0 {
		log.Printf("[ICE] SFU public IP: %v", c.PublicIPs)
	}
	if c.UDPPortMin != 0 {
		log.Printf("[ICE] SFU UDP port range: %d-%d", c.UDPPortMin, c.UDPPortMax)
	}
}

// iceNet works around Android 11+, where apps (e.g. Termux on a phone) may not
// list network interfaces ("route ip+net: netlinkrib: permission denied").
// Pion lists them when it creates every peer connection, so without this the
// SFU cannot answer any offer there. When listing fails it returns a network
// with no interfaces: no host candidates, but TURN relay candidates (what a
// server behind CGNAT uses anyway) still work. ok is false when the standard
// network works and nothing needs changing.
func iceNet(newNet func() (*stdnet.Net, error)) (transport.Net, bool) {
	if _, err := newNet(); err != nil {
		log.Printf("[ICE] Cannot list network interfaces (%v); using TURN relay candidates only", err)
		return &stdnet.Net{}, true
	}
	return nil, false
}
