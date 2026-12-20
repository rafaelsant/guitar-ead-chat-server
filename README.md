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

## Connecting on strict networks (STUN/TURN)
Students on school, company or some mobile networks often cannot reach the SFU directly (UDP blocked, symmetric NAT). Those calls only connect through a TURN relay. The server reads its STUN/TURN settings from environment variables and sends them to the app in the `joined` message (`iceServers`, `iceTransportPolicy`), so the relay can change without rebuilding the Flutter client.

With no variables set, behaviour is unchanged: Google's public STUN server only.

### Option A: Cloudflare Realtime TURN (managed)
```bash
TURN_PROVIDER=cloudflare
CLOUDFLARE_TURN_KEY_ID=<TURN key ID from the Cloudflare dashboard>
CLOUDFLARE_TURN_API_TOKEN=<that key's API token>
TURN_TTL=24h   # optional, credential lifetime (1m to 48h)
```
The server asks Cloudflare for credentials, caches them for half their lifetime, and falls back to STUN only if Cloudflare cannot be reached.

### Option B: your own TURN server (e.g. coturn)
```bash
TURN_URLS="turn:turn.example.com:3478?transport=udp,turn:turn.example.com:3478?transport=tcp,turns:turn.example.com:443?transport=tcp"
TURN_SECRET=<coturn static-auth-secret>      # recommended: short-lived per-user credentials
# or, instead of TURN_SECRET:
TURN_USERNAME=<user>
TURN_CREDENTIAL=<password>
```
`TURN_SECRET` uses the TURN REST API scheme coturn supports with `use-auth-secret` / `static-auth-secret`.

### Other settings
| Variable | Purpose |
|---|---|
| `STUN_URLS` | Comma-separated STUN URLs (default Google STUN, `none` to disable) |
| `ICE_TRANSPORT_POLICY` | `all` (default) or `relay` to force every client through TURN — use it to test the relay |
| `PUBLIC_IP` | Public IP of the SFU host when it sits behind 1:1 NAT (most cloud VMs) |
| `ICE_UDP_PORT_MIN` / `ICE_UDP_PORT_MAX` | Fixed UDP port range for the SFU so the firewall can open it |

Invalid settings stop the server at startup with a message naming the variable.

## Video keyframes (SFU)
The SFU forwards keyframe requests (RTCP PLI/FIR) from viewers to the publisher, and asks every publisher for a keyframe when a participant connects or finishes renegotiating. Without this, someone joining a lesson in progress could wait seconds (or until packet loss) before seeing video.
