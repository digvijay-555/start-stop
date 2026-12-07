# Start/Stop Status App — Implementation Specification (`spec.md`)

## 1. Overview & Goals

A low-latency, real-time web application designed for **mobile browsers** with a strictly minimal interface:

- **One Host** holds exclusive control via **two large buttons**: **START (Green)** and **STOP (Red)**.
- **Any number of Viewers** join using only a **Room ID** and see a **full-screen Green or Red status display** with no control buttons.
- State changes made by the Host synchronize to all connected Viewers in real time via a persistent WebSocket path and non-blocking Go fan-out.

---

## 2. User Roles & Screens

### 2.1 Home Screen (`/`)
- **Create Room (Host)**: A single button (`Create Room (Host)`). Creates a room on the server, saves `hostToken` locally, and opens the Host View.
- **Join Room (Viewer)**: A Room ID text input (auto-uppercased, trimmed) and a `Join` button navigating to `/r/<ROOM_ID>`.
- Direct room links (`/r/<ROOM_ID>`) open the WebSocket immediately so status renders in a single round-trip with zero false color flash (`Connecting…` until first snapshot arrives).

### 2.2 Host View (`/r/<ROOM_ID>`)
- **Top bar (minimal)**:
  - Displays the **Room ID** (`Copy ID` and `Copy Link` buttons).
  - Shows connection badge (`Live` / `HTTP Sync` / `Reconnecting`) and connected viewer count (`0 watching`).
- **Main area**:
  - **START button** — Green (`#16A34A`), top half.
  - **STOP button** — Red (`#DC2626`), bottom half.
  - Optimistic `0ms` button feedback on tap with monotonic `opId` ack reconciliation so rapid tapping never flickers.

### 2.3 Viewer View (`/r/<ROOM_ID>`)
- **Zero control buttons** (read-only screen).
- **Full-screen color canvas (`100dvh`)**:
  - **Green** (`#16A34A`) when `START`, **Red** (`#DC2626`) when `STOP`, dark neutral while loading initial frame.
- **Minimal overlay**:
  - Room ID and connection status badge, plus a high-visibility warning banner (`Reconnecting… status may be outdated`) only if both WebSocket and HTTP fallback sync fail.

---

## 3. Architecture & Tech Stack

- **Backend**: Compiled native **Go** (`go 1.20+`) using `net/http`, `github.com/gorilla/websocket`, per-client writer goroutines (`chan []byte`), and `//go:embed public` so static assets live inside a single self-contained binary.
- **Frontend**: Minimal vanilla HTML5 + CSS3 + zero-framework browser ES module (`public/`). *(Note: mobile browsers require browser DOM/WebSocket APIs on the client; zero server-side JavaScript or Node.js is used.)*
- **Hosting Target**: Single binary deployed directly on an **AWS EC2** instance with `systemd` (`deploy/stop-app.service`) and automatic HTTPS/`wss://` via Caddy (`deploy/Caddyfile.example`).

---

## 4. Data Model & State Machine

- `Room`: `roomID` (6-char unambiguous code from `23456789ABCDEFGHJKLMNPQRSTUVWXYZ`), `hostTokenHash` (`[32]byte` SHA-256), `status` (`"START" | "STOP"`, initialized to `"STOP"`), monotonic `seq`, `createdAt`, `updatedAt`, `lastActiveAt` (24h inactivity TTL).
- Clients ignore snapshots with `seq < currentSeq` and Host reconciles optimistic `opId`s via `{ type: "ack", opId, seq, status }`.

---

## 5. Host Exclusivity & Security Model

1. **Viewer Access = Room ID Only**: Knowing `roomId` grants read-only access over `/ws?room=<ROOM_ID>` and `GET /api/rooms/:roomId`.
2. **Host Control = Unguessable `hostToken`**: 128-bit random token issued on `POST /api/rooms`, stored in `localStorage` (with `#host=` URL-hash fallback), and verified with `crypto/subtle.ConstantTimeCompare` on both WebSocket `set_status` and HTTP `POST /api/rooms/:roomId/state`.

---

## 6. Protocol (WebSocket Fast Path + HTTP Fallback)

### 6.1 WebSocket (`/ws?room=<ROOM_ID>`)
- **On connect**: Server immediately sends `{ type: "state", roomId, status, seq, updatedAt, viewerCount }` (or `{ type: "error", code: "ROOM_NOT_FOUND" }` + close `4004`).
- **Host fast path**: Host sends `{ type: "set_status", hostToken, status, opId }` over the open socket; server updates state, broadcasts `{ type: "state", ... }` concurrently to all room subscribers via non-blocking channels, and sends `{ type: "ack", opId, roomId, status, seq, updatedAt }` to Host.
- **Keepalive**: Server sends RFC 6455 `Ping` every 15s (`30s` pong deadline); clients send `{ type: "ping" }` every 15s (and on tab resume) with an 8s timeout, receiving `{ type: "pong", ...snapshot }`.

### 6.2 REST Endpoints
- `POST /api/rooms` — Create room (`201`).
- `GET /api/rooms/:roomId` — Fetch public snapshot (`200` / `404`), used for Join validation and 4s HTTP fallback polling if WebSockets are blocked.
- `POST /api/rooms/:roomId/state` — Host-authenticated (`Authorization: Bearer <hostToken>`) HTTP fallback for state updates.
- `GET /healthz` — Health check (`200 { "ok": true }`).

---

## 7. AWS EC2 Deployment & Mobile Reliability

1. **AWS EC2 Setup**: Run `deploy/ec2-setup.sh` on Ubuntu 24.04 LTS (`t2.micro` / `t3.micro` / `t4g.micro`), allow inbound TCP ports `80` and `443` in the EC2 Security Group, and enable Caddy (`deploy/Caddyfile.example`) for automatic Let's Encrypt HTTPS/`wss://`.
2. **Mobile Network Recovery**: `visibilitychange`, `pageshow`, and `online` immediately resync via HTTP snapshot and probe/reconnect WebSockets; Screen Wake Lock keeps active screens awake over HTTPS.
3. **Abuse Guardrails**: Per-IP creation rate limit (`20/min`, trusting loopback/private reverse-proxy subnets by default), `2048`-byte WS message cap, and `4096`-byte HTTP JSON cap.

---

## 8. Project Structure

```text
/home/deceptor/code/stop/
├── go.mod
├── main.go                    # Entrypoint, env config (PORT/HOST), graceful shutdown
├── room_store.go              # Thread-safe room store, constant-time auth, TTL cleanup
├── server.go                  # HTTP API, non-blocking WS hub, embedded public assets
├── room_store_test.go         # Unit tests for RoomStore
├── server_test.go             # Integration tests for HTTP + WebSocket fast path
├── public/
│   ├── index.html             # Mobile shell (Home / Host / Viewer / Not Found)
│   ├── styles.css             # Zero-fade instant color flips, 100dvh layout
│   └── app.js                 # Optimistic WS host control, fallback HTTP sync, Wake Lock
└── deploy/
    ├── ec2-setup.sh           # Build binary and install systemd service on AWS EC2
    ├── oracle-setup.sh        # Optional Oracle Cloud VM setup script
    ├── stop-app.service       # Systemd service unit
    └── Caddyfile.example      # Automatic HTTPS / WSS reverse proxy config
```
