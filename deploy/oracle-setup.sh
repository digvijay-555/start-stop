#!/usr/bin/env bash
set -euo pipefail

# Setup script for deploying the Go Start/Stop server on an Oracle Cloud VM
# (Ubuntu 22.04/24.04 or Oracle Linux 8/9, x86_64 or ARM64 Ampere).

APP_DIR="/opt/stop-app"
REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
  echo "Go compiler not found. Install Go first:"
  echo "  Ubuntu:       sudo apt-get update && sudo apt-get install -y golang-go"
  echo "  Oracle Linux: sudo dnf install -y golang"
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

echo "==> Opening OS firewall ports (80, 443, 3000)..."
if command -v firewall-cmd >/dev/null 2>&1 && systemctl is-active --quiet firewalld; then
  sudo firewall-cmd --permanent --add-port=80/tcp
  sudo firewall-cmd --permanent --add-port=443/tcp
  sudo firewall-cmd --permanent --add-port=3000/tcp
  sudo firewall-cmd --reload
elif command -v iptables >/dev/null 2>&1; then
  for port in 80 443 3000; do
    if ! sudo iptables -C INPUT -p tcp --dport "$port" -j ACCEPT 2>/dev/null; then
      sudo iptables -I INPUT 6 -m state --state NEW -p tcp --dport "$port" -j ACCEPT 2>/dev/null \
        || sudo iptables -I INPUT 1 -p tcp --dport "$port" -j ACCEPT
    fi
  done
  if command -v netfilter-persistent >/dev/null 2>&1; then
    sudo netfilter-persistent save
  fi
fi

echo ""
echo "Done! Service status:"
sudo systemctl --no-pager --full status stop-app.service || true
echo ""
echo "IMPORTANT (Oracle Cloud Console):"
echo "  Open VCN -> Subnet -> Security List -> Ingress Rules and allow TCP ports 80, 443 (and 3000 for direct HTTP)."
echo "  For HTTPS/WSS (recommended for mobile Safari/Chrome), install Caddy with deploy/Caddyfile.example."
