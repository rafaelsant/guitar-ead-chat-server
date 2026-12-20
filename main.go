package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
)

// version is set at build time (-ldflags "-X main.version=<commit>").
var version = "dev"

func main() {
	// 1. Command Line Flags
	port := flag.String("port", "8080", "Port to run the signaling and media server on")
	useDevMode := flag.Bool("dev", false, "Enable local development authentication bypass (dev-token-UID). Never use in production.")
	firebaseCreds := flag.String("firebase-credentials", "", "Path to the Firebase Service Account JSON credentials file")
	flag.Parse()

	log.Printf("[Server] Starting server %s on port %s...", version, *port)
	log.Printf("[Server] Development mode authentication bypass: %t", *useDevMode)

	// 2. Load STUN/TURN settings and initialize the WebRTC SFU media engine
	iceConfig, err := LoadICEConfig(os.Getenv)
	if err != nil {
		log.Fatalf("[Server] Invalid ICE configuration: %v", err)
	}
	iceConfig.LogSummary()
	if err := initWebRTC(iceConfig); err != nil {
		log.Fatalf("[Server] Failed to initialize WebRTC: %v", err)
	}

	// 3. Initialize Authenticator
	ctx := context.Background()

	// If credentials file is provided, use it even if dev mode is set (to allow testing production flow)
	credsPath := *firebaseCreds
	if credsPath == "" {
		// Fallback to environment variable if flag is empty
		credsPath = os.Getenv("FIREBASE_CREDENTIALS")
	}

	// The Firebase adapters back the identity, room access and server
	// discovery ports. Swap this block to move to another provider.
	backend, err := NewFirebaseBackend(ctx, credsPath)
	var identity TokenVerifier
	if err != nil {
		if !*useDevMode {
			log.Fatalf("[Server] Failed to initialize Firebase Authenticator: %v", err)
		}
		log.Printf("[Server] WARNING: Firebase unavailable (%v). Only dev-token logins will work.", err)
	} else {
		identity = backend.TokenVerifier()
	}
	verifier := NewDevTokenVerifier(*useDevMode, identity)
	log.Println("[Server] Authenticator initialized successfully.")

	// 4. Room membership checks (Firestore rooms/{roomId}: hostId + allowedUserIds)
	access, err := backend.RoomAccessChecker(ctx)
	if err != nil {
		if !*useDevMode {
			log.Fatalf("[Server] Room access checks need Firestore access: %v", err)
		}
		log.Printf("[Server] WARNING: room access checks unavailable (%v). Only dev-token logins can join calls.", err)
	} else {
		log.Println("[Server] Room access checks enabled (Firestore).")
	}

	// Let the web app find this server when its public URL changes
	// (Cloudflare quick tunnel on a phone or home PC).
	if wsURL := os.Getenv("PUBLIC_WS_URL"); wsURL != "" {
		publisher, _ := backend.ServerURLPublisher(ctx)
		if err := PublishServerURL(ctx, publisher, wsURL); err != nil {
			log.Printf("[Server] WARNING: could not publish server URL: %v", err)
		} else {
			log.Printf("[Server] Published server URL %s to Firestore config/server", wsURL)
		}
	}

	// 5. Create Signaling Server
	signalServer := NewSignalingServer(verifier, access, iceConfig)

	// 6. Register HTTP Handlers
	http.HandleFunc("/ws", signalServer.HandleConnection)
	http.HandleFunc("/health", HandleHealthCheck)

	// Serve static files or client dashboard if we decide to compile flutter to the same build folder.
	// For this PoC, running the client separately is cleaner. Let's add CORS headers if needed.

	// 7. Start HTTP Server
	addr := fmt.Sprintf(":%s", *port)
	log.Printf("[Server] WebSocket Signaling and WebRTC SFU listening on %s", addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		log.Fatalf("[Server] HTTP Server failed: %v", err)
	}
}
