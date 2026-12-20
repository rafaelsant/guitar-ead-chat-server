# Guitar EAD Chat - Backend Server

This repository hosts the Go WebSocket Signaling & WebRTC SFU Media Server for the Real-Time Audio Platform PoC.

## Gitflow & Branching Strategy
We use Gitflow with the naming conventions:
- `feature/<feature-name>`
- `fix/<bug-description>`
- `hotfix/<fix-description>`

## Setup & Running
1. Run `go mod tidy`
2. Run `go run . -port 8080 -dev=true`

## Who can join a call
On `join`, the server verifies the Firebase ID token, then reads `rooms/{roomId}` in Firestore. Only the room's `hostId` and users listed in `allowedUserIds` (the teacher-approved students) can join. The call type, participant limit and time limit come from that document, not from the client.

Dev mode is **off by default**. `-dev=true` accepts `dev-token-{uid}` tokens, which skip the Firestore check; use it only on your own machine. Without dev mode the server needs Firestore credentials (`-firebase-credentials`, `FIREBASE_CREDENTIALS` or `GOOGLE_APPLICATION_CREDENTIALS`) and refuses to start without them.
