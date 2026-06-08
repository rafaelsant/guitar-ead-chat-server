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
