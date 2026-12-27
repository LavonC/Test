#!/usr/bin/env bash
# ==============================================================================
# UniCompute Cloud Coordinator Auto-Provisioning Script (Ubuntu 22.04 / 24.04 LTS)
# Specifications matching Section 9 of the UniCompute System Architecture
# ==============================================================================
set -euo pipefail

echo "==================================================================="
echo " UniCompute Coordinator Installation & Setup"
echo "==================================================================="

# 1. Update OS packages
sudo apt-get update && sudo apt-get upgrade -y
sudo apt-get install -y curl wget git build-essential ufw debian-keyring debian-archive-keyring apt-transport-https

# 2. Configure Firewall (UFW)
echo "[INFO] Configuring firewall rules..."
sudo ufw allow 22/tcp comment 'SSH'
sudo ufw allow 80/tcp comment 'HTTP (ACME)'
sudo ufw allow 443/tcp comment 'HTTPS / WSS Signaling'
sudo ufw allow 8080/tcp comment 'Coordinator Direct WS/HTTP'
sudo ufw allow 3478/udp comment 'STUN / Embedded TURN'
sudo ufw allow 49152:49252/udp comment 'Embedded TURN Relay Ports'
sudo ufw --force enable

# 3. Detect Public IP
PUBLIC_IP=$(curl -s https://api.ipify.org || curl -s https://ifconfig.me || echo "127.0.0.1")
echo "[INFO] Detected Public IP: ${PUBLIC_IP}"

# 4. Install Go 1.27.5 if absent or older than 1.27.5
REQUIRED_GO="1.27.5"
NEED_GO=1
if command -v go &> /dev/null; then
    CURRENT_GO=$(go version | sed -n 's/.*go\([0-9][0-9.]*\).*/\1/p' | head -n1 || true)
    if [ -n "${CURRENT_GO}" ] && printf '%s\n%s\n' "${REQUIRED_GO}" "${CURRENT_GO}" | sort -V -C; then
        NEED_GO=0
    fi
fi
if [ "${NEED_GO}" -eq 1 ]; then
    DEB_ARCH=$(dpkg --print-architecture)
    case "${DEB_ARCH}" in
        amd64|arm64)
            GO_ARCH="${DEB_ARCH}"
            ;;
        *)
            echo "[ERROR] Unsupported architecture: ${DEB_ARCH}" >&2
            exit 1
            ;;
    esac
    echo "[INFO] Installing Go ${REQUIRED_GO} (${GO_ARCH})..."
    wget -q "https://go.dev/dl/go${REQUIRED_GO}.linux-${GO_ARCH}.tar.gz"
    sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf "go${REQUIRED_GO}.linux-${GO_ARCH}.tar.gz"
    rm "go${REQUIRED_GO}.linux-${GO_ARCH}.tar.gz"
    if ! grep -Fq 'export PATH=/usr/local/go/bin:$PATH' ~/.profile 2>/dev/null; then
        echo 'export PATH=/usr/local/go/bin:$PATH' >> ~/.profile
    fi
    export PATH=/usr/local/go/bin:$PATH
fi

# 5. Create unicompute service user and directory
sudo useradd -r -s /bin/false -d /opt/unicompute unicompute || true
sudo mkdir -p /opt/unicompute
sudo chown -R unicompute:unicompute /opt/unicompute

# 6. Build coordinator binary
echo "[INFO] Compiling unicompute-coordinator..."
CGO_ENABLED=0 go build -o /tmp/unicompute-coordinator ./cmd/unicompute-coordinator
sudo mv /tmp/unicompute-coordinator /opt/unicompute/unicompute-coordinator
sudo chmod +x /opt/unicompute/unicompute-coordinator
sudo chown unicompute:unicompute /opt/unicompute/unicompute-coordinator

# 7. Install Persistent Environment Config (preserve existing secrets if present)
EXISTING_AUTH_TOKEN=""
EXISTING_TURN_SECRET=""
if sudo test -f /etc/default/unicompute-coordinator; then
    EXISTING_AUTH_TOKEN=$(sudo grep -E '^UNICOMPUTE_AUTH_TOKEN=' /etc/default/unicompute-coordinator | cut -d'=' -f2- || true)
    EXISTING_TURN_SECRET=$(sudo grep -E '^UNICOMPUTE_TURN_SECRET=' /etc/default/unicompute-coordinator | cut -d'=' -f2- || true)
fi
if [ -z "${EXISTING_AUTH_TOKEN}" ]; then
    EXISTING_AUTH_TOKEN="${UNICOMPUTE_AUTH_TOKEN:-$(openssl rand -hex 24 2>/dev/null || head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')}"
fi
if [ -z "${EXISTING_TURN_SECRET}" ]; then
    EXISTING_TURN_SECRET="${UNICOMPUTE_TURN_SECRET:-$(openssl rand -hex 24 2>/dev/null || head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')}"
fi

sudo sh -c 'umask 077 && cat > /etc/default/unicompute-coordinator' <<EOF
PUBLIC_IP=${PUBLIC_IP}
UNICOMPUTE_LISTEN=0.0.0.0:8080
UNICOMPUTE_PUBLIC_IP=${PUBLIC_IP}
UNICOMPUTE_REALM=unicompute.edu
UNICOMPUTE_AUTH_TOKEN=${EXISTING_AUTH_TOKEN}
UNICOMPUTE_TURN_SECRET=${EXISTING_TURN_SECRET}
UNICOMPUTE_PINNED_KEYS=/opt/unicompute/pinned_keys.json
EOF
sudo chmod 600 /etc/default/unicompute-coordinator

# 8. Install Systemd Service
sudo cp deploy/unicompute-coordinator.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable unicompute-coordinator
sudo systemctl restart unicompute-coordinator

echo "[INFO] Service status:"
sudo systemctl status unicompute-coordinator --no-pager

echo ""
echo "==================================================================="
echo " Coordinator successfully deployed and running!"
echo " Public IP:     ${PUBLIC_IP}"
echo " Signaling URL: ws://${PUBLIC_IP}:8080/ws"
echo " Health Check:  http://${PUBLIC_IP}:8080/health"
echo "==================================================================="
