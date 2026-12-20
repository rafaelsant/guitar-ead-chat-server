# Hosting the server on an Android phone (Termux)

Free setup for a POC: the phone stays plugged in on Wi-Fi and runs the server.

- **Signaling (wss)** goes through a free Cloudflare quick tunnel, so no public IP,
  port forwarding or domain is needed. Its `*.trycloudflare.com` address changes
  whenever the tunnel restarts, so the server writes the current URL to Firestore
  (`config/server.wsUrl`) and the web app picks it up from there.
- **Media** goes through Cloudflare TURN (`SFU_ICE_TRANSPORT_POLICY=relay`), so it
  works behind CGNAT and never shows the home IP to students.
- **Deploys**: every push to `main` publishes a new build to the `latest` GitHub
  release (`.github/workflows/release.yml`). `guitar-server.sh` checks it every
  5 minutes and swaps the binary. Nothing reaches into the phone or the home network.

## One-time setup

1. **Cloudflare TURN** (free, 1,000 GB/month): dash.cloudflare.com → Realtime →
   TURN Server → Create. Keep the Key ID and API token.
2. **On the phone**, install **Termux** and **Termux:Boot** from F-Droid (the Play
   Store Termux is outdated). Open Termux:Boot once. In Android settings set
   Termux's battery usage to *Unrestricted / Don't optimize*.
3. **In Termux**:
   ```bash
   pkg update && pkg install -y cloudflared curl
   termux-setup-storage            # lets Termux read Downloads (step 4)
   mkdir -p ~/guitar ~/.termux/boot
   curl -fsSLo ~/guitar-server.sh https://github.com/rafaelsant/guitar-ead-chat-server/releases/download/latest/guitar-server.sh
   chmod +x ~/guitar-server.sh
   ```
4. **Secrets, from the PC over USB** (never through chat): fill in `env.example`,
   save it as `guitar-env`, then
   ```bash
   adb push guitar-env /sdcard/Download/
   adb push guitar-ead-chat-firebase-adminsdk-*.json /sdcard/Download/firebase.json
   ```
   and in Termux move them into Termux's private folder:
   ```bash
   mv ~/storage/downloads/guitar-env ~/guitar/env
   mv ~/storage/downloads/firebase.json ~/guitar/firebase.json
   chmod 600 ~/guitar/env ~/guitar/firebase.json
   ```
5. **Start on boot**:
   ```bash
   printf '#!/data/data/com.termux/files/usr/bin/sh\nexec ~/guitar-server.sh\n' > ~/.termux/boot/guitar
   chmod +x ~/.termux/boot/guitar
   ~/guitar-server.sh               # or reboot the phone
   ```
   It prints `tunnel up: wss://….trycloudflare.com/ws` and `server started`.

## Day to day

- Logs: `tail -f ~/guitar/server.log` (also `tunnel.log`, `supervisor.log`).
- Force an update now: stop the script (Ctrl+C) and start it again.
- Remote screen from the PC: `scrcpy` over the USB ADB connection.
  Keep ADB on USB (or the local network) only; never expose it through the tunnel.

## Limits (POC)

- Quick tunnels are meant for testing and have no uptime guarantee. For a stable
  URL, put a domain on Cloudflare (~US$10/year) and switch to a named tunnel.
- All call media passes through Cloudflare TURN, which adds a little latency
  compared to a direct connection.
