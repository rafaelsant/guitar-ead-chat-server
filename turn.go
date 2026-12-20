package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/pion/webrtc/v3"
)

// TURNProvider is the relay port: it hands out the complete ICE server list
// (STUN and TURN, with credentials) for one user's peer connection.
// Adapters: CloudflareTURN (cloudflare_turn.go) and CoturnTURN (below).
type TURNProvider interface {
	ICEServers(userID string, now time.Time) ([]webrtc.ICEServer, error)
	// Describe summarises the provider for logs, without secrets.
	Describe() string
}

// CoturnTURN serves a self-hosted TURN server (coturn or anything that speaks
// the TURN REST API scheme) alongside the configured STUN servers.
//
// With a shared secret it mints a time-limited credential per user:
// username = "<unix expiry>:<userID>", credential = base64(HMAC-SHA1(secret, username)).
// Otherwise it hands out the static username and password.
type CoturnTURN struct {
	STUNURLs   []string
	URLs       []string
	Secret     string
	Username   string
	Credential string
	TTL        time.Duration
}

func NewCoturnTURN(stunURLs, urls []string, secret, username, credential string, ttl time.Duration) (*CoturnTURN, error) {
	for _, u := range urls {
		if !strings.HasPrefix(u, "turn:") && !strings.HasPrefix(u, "turns:") {
			return nil, fmt.Errorf("invalid TURN_URLS entry %q: must start with turn: or turns:", u)
		}
	}
	if secret == "" && (username == "" || credential == "") {
		return nil, fmt.Errorf("TURN_URLS is set but neither TURN_SECRET nor TURN_USERNAME/TURN_CREDENTIAL are")
	}
	return &CoturnTURN{STUNURLs: stunURLs, URLs: urls, Secret: secret, Username: username, Credential: credential, TTL: ttl}, nil
}

func (c *CoturnTURN) ICEServers(userID string, now time.Time) ([]webrtc.ICEServer, error) {
	var servers []webrtc.ICEServer
	if len(c.STUNURLs) > 0 {
		servers = append(servers, webrtc.ICEServer{URLs: c.STUNURLs})
	}
	username, credential := c.Username, c.Credential
	if c.Secret != "" {
		username = fmt.Sprintf("%d:%s", now.Add(c.TTL).Unix(), userID)
		mac := hmac.New(sha1.New, []byte(c.Secret))
		mac.Write([]byte(username))
		credential = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	servers = append(servers, webrtc.ICEServer{URLs: c.URLs, Username: username, Credential: credential})
	return servers, nil
}

func (c *CoturnTURN) Describe() string {
	auth := "static username/password"
	if c.Secret != "" {
		auth = fmt.Sprintf("shared secret (credentials valid %v)", c.TTL)
	}
	return fmt.Sprintf("%v (auth: %s)", c.URLs, auth)
}
