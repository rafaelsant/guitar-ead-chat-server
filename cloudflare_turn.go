package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/pion/webrtc/v3"
)

const cloudflareTURNAPI = "https://rtc.live.cloudflare.com/v1/turn/keys"

// CloudflareTURN mints TURN credentials from Cloudflare Realtime TURN
// (https://developers.cloudflare.com/realtime/turn/generate-credentials/).
// One credential is shared by every user and refreshed when half of its
// lifetime has passed, so joining a call normally needs no API round trip.
type CloudflareTURN struct {
	keyID    string
	apiToken string
	ttl      time.Duration
	baseURL  string
	client   *http.Client

	mu        sync.Mutex
	cached    []webrtc.ICEServer
	refreshAt time.Time
}

func NewCloudflareTURN(keyID, apiToken string, ttl time.Duration) *CloudflareTURN {
	// Cloudflare accepts 60s to 48h.
	if ttl < time.Minute {
		ttl = time.Minute
	}
	if ttl > 48*time.Hour {
		ttl = 48 * time.Hour
	}
	return &CloudflareTURN{
		keyID:    keyID,
		apiToken: apiToken,
		ttl:      ttl,
		baseURL:  cloudflareTURNAPI,
		client:   &http.Client{Timeout: 5 * time.Second},
	}
}

// ICEServers returns cached credentials, fetching new ones when needed. The
// credential is shared, so userID is not used.
func (c *CloudflareTURN) ICEServers(userID string, now time.Time) ([]webrtc.ICEServer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached != nil && now.Before(c.refreshAt) {
		return c.cached, nil
	}
	servers, err := c.fetch()
	if err != nil {
		return nil, err
	}
	c.cached = servers
	c.refreshAt = now.Add(c.ttl / 2)
	return servers, nil
}

func (c *CloudflareTURN) Describe() string {
	return fmt.Sprintf("Cloudflare Realtime (credentials valid %v)", c.ttl)
}

func (c *CloudflareTURN) fetch() ([]webrtc.ICEServer, error) {
	body, _ := json.Marshal(map[string]int{"ttl": int(c.ttl.Seconds())})
	url := fmt.Sprintf("%s/%s/credentials/generate-ice-servers", c.baseURL, c.keyID)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building Cloudflare TURN request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling Cloudflare TURN API: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloudflare TURN API returned %s: %s", resp.Status, bytes.TrimSpace(data))
	}

	var parsed struct {
		IceServers []struct {
			URLs       []string `json:"urls"`
			Username   string   `json:"username"`
			Credential string   `json:"credential"`
		} `json:"iceServers"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parsing Cloudflare TURN response: %w", err)
	}
	var servers []webrtc.ICEServer
	for _, s := range parsed.IceServers {
		if len(s.URLs) == 0 {
			continue
		}
		srv := webrtc.ICEServer{URLs: s.URLs, Username: s.Username}
		if s.Credential != "" {
			srv.Credential = s.Credential
		}
		servers = append(servers, srv)
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("cloudflare TURN response had no ICE servers")
	}
	return servers, nil
}
