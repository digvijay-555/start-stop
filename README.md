# Start / Stop Status App (Fast Go Server + AWS EC2 Ready)

A low-latency mobile browser app where **one host** controls **START (Green)** and **STOP (Red)** buttons and **everyone else** joins with a **Room ID only** to see the current Green or Red status across any Wi-Fi or 4G/5G network.

## Architecture (Zero Server-Side JS)
- **Backend:** Compiled native **Go** binary ([main.go](main.go), [server.go](server.go), [room_store.go](room_store.go)) using `net/http` + `gorilla/websocket`, non-blocking per-client writer goroutines, and embedded static assets (`//go:embed public`).
- **Low-Latency Control:** Host taps update the Host UI immediately (`0ms` local response) and push `{ type: "set_status" }` straight down the open WebSocket pipe (no HTTP round-trip per tap), fanning out concurrently to all viewers.
- **Browser Client:** Tiny zero-framework static HTML/CSS/browser script ([public/](public/))—mobile browsers themselves require browser DOM/WebSocket APIs, so all server logic is native compiled Go with zero Node.js/NPM runtime.

---

## 1. Local Prep & Tests

```bash
go mod tidy
go test -race ./...
go build -ldflags="-s -w" -o stop-server .
```

---

## 2. Deploy to AWS EC2

Recommended instance: **Ubuntu Server 24.04 LTS** on `t2.micro`, `t3.micro`, or `t4g.micro` (Free Tier eligible depending on region).

### Step A — Launch EC2 Instance & Security Group
In AWS Console → **EC2 → Launch instance**:
1. **AMI:** Ubuntu Server 24.04 LTS (HVM, SSD Volume Type).
2. **Instance type:** `t2.micro` or `t3.micro` (or `t4g.micro` with 64-bit Arm Ubuntu AMI).
3. **Key pair:** Create a new `.pem` key pair (e.g. `stop-app.pem`) or select an existing one.
4. **Network settings → Security group:**
   - Allow **SSH (22)** from **My IP**.
   - Check **Allow HTTPS traffic from the internet (443)**.
   - Check **Allow HTTP traffic from the internet (80)**.
   - Confirm **Auto-assign public IP** is **Enable**.
5. Launch the instance and copy its **Public IPv4 address** (e.g. `54.210.12.34`).

### Step B — Upload & Run Setup on EC2
From your local machine:
```bash
chmod 400 ~/Downloads/stop-app.pem
scp -i ~/Downloads/stop-app.pem -r /home/deceptor/code/stop ubuntu@<PUBLIC_IP>:~/stop
ssh -i ~/Downloads/stop-app.pem ubuntu@<PUBLIC_IP>
```

On the EC2 instance:
```bash
sudo apt-get update
sudo apt-get install -y golang-go caddy
cd ~/stop
go mod tidy
go test -race ./...
chmod +x deploy/ec2-setup.sh
./deploy/ec2-setup.sh
```

### Step C — Enable HTTPS (`wss://`) with Caddy (No Domain Required)
Replace dots in your EC2 Public IPv4 with dashes and add `.sslip.io` (e.g., `54.210.12.34` → `54-210-12-34.sslip.io`), or use your own domain:

```bash
sudo tee /etc/caddy/Caddyfile > /dev/null << 'EOF'
YOUR-EC2-IP-WITH-DASHES.sslip.io {
    reverse_proxy 127.0.0.1:3000
}
EOF
sudo systemctl enable --now caddy
sudo systemctl reload caddy
```

Open `https://YOUR-EC2-IP-WITH-DASHES.sslip.io` on your phones!

> Tip: If you stop and restart your EC2 instance later, AWS assigns a new Public IPv4 unless you attach a free-while-attached **Elastic IP** in EC2 → **Elastic IPs**.
