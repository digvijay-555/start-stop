#!/usr/bin/env bash
set -euo pipefail

# Setup script for deploying the Go Start/Stop server on an AWS EC2 instance
# (Ubuntu 24.04 LTS recommended, or Amazon Linux 2023).

APP_DIR="/opt/stop-app"
REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
  echo "Go compiler not found. Install Go first:"
  echo "  Ubuntu 24.04:      sudo apt-get update && sudo apt-get install -y golang-go"
  echo "  Amazon Linux 2023: sudo dnf install -y golang"
  exit 1
fi

echo "==> Building static Go binary..."
cd "$REPO_DIR"
go mod tidy
CGO_ENABLED=0 go build -ldflags="-s -w" -o stop-server .

echo "==> Installing binary to ${APP_DIR}..."
sudo mkdir -p "$APP_DIR"
sudo install -m 0755 "$REPO_DIR/stop-server" "$APP_DIR/stop-server"

if ! id -u stopapp >/dev/null 2>&1; then
  sudo useradd --system --no-create-home --shell /usr/sbin/nologin stopapp
fi
sudo chown -R stopapp:stopapp "$APP_DIR"

echo "==> Installing systemd service..."
sudo cp "$REPO_DIR/deploy/stop-app.service" /etc/systemd/system/stop-app.service
sudo systemctl daemon-reload
sudo systemctl enable --now stop-app.service

if command -v ufw >/dev/null 2>&1 && sudo ufw status | grep -q "Status: active"; then
  echo "==> Allowing HTTP/HTTPS ports in ufw..."
  sudo ufw allow 80/tcp
  sudo ufw allow 443/tcp
  sudo ufw allow 3000/tcp
fi

echo ""
echo "Done! Service status:"
sudo systemctl --no-pager --full status stop-app.service || true
echo ""
echo "Next:"
echo "  1. Confirm your EC2 Security Group allows Inbound TCP ports 80 and 443 from 0.0.0.0/0."
echo "  2. Configure Caddy with /etc/caddy/Caddyfile (see deploy/Caddyfile.example) for HTTPS/WSS."
