#!/usr/bin/env bash
set -euo pipefail

# One-line karpat-computer installer for Ubuntu 24.04 / Debian 12 VPSs.
# Downloads the latest static Go binary from GitHub Releases (or installs a local path passed as $1),
# ensures Chromium/Chrome is installed, provisions a 256-bit Bearer token, and starts a hardened
# systemd service bound strictly to 127.0.0.1:7700.

REPO="${KC_REPO:-vladleonte27/karpat-computer}"
VERSION="${KC_VERSION:-latest}"
LOCAL_BIN="${1:-}"

INSTALL_BIN="/usr/local/bin/karpat-computer"
TOKEN_DIR="/etc/karpat-computer"
TOKEN_FILE="${TOKEN_DIR}/token"
PROFILE_DIR="/var/lib/karpat-computer/profile"

if [ "$(id -u)" -ne 0 ]; then
  echo "Run as root: curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | sudo bash" >&2
  exit 1
fi

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *)
      echo "Unsupported CPU architecture: $(uname -m)" >&2
      exit 1
      ;;
  esac
}

echo "[1/4] Checking Linux Desktop (Xvfb, Openbox, Tint2, Terminal, Files) & Chrome..."
if ! command -v Xvfb >/dev/null 2>&1 || ! command -v openbox >/dev/null 2>&1 || ! command -v xdotool >/dev/null 2>&1 || ! command -v ffmpeg >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq xvfb openbox tint2 xfce4-terminal thunar x11-xserver-utils xdotool xclip ffmpeg x11vnc dbus-x11 adwaita-icon-theme fonts-liberation curl ca-certificates >/dev/null 2>&1 || true
fi
if ! command -v chromium >/dev/null 2>&1 && ! command -v chromium-browser >/dev/null 2>&1 && ! command -v google-chrome >/dev/null 2>&1; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  # On Ubuntu 24.04, chromium-browser is a snap shim; prefer native deb chromium or Google Chrome.
  if apt-cache policy chromium 2>/dev/null | grep -q 'Candidate: [0-9]'; then
    apt-get install -y -qq chromium fonts-liberation curl ca-certificates
  else
    apt-get install -y -qq curl wget gnupg ca-certificates fonts-liberation
    ARCH="$(detect_arch)"
    if [ "$ARCH" = "amd64" ]; then
      wget -q -O /tmp/chrome.deb https://dl.google.com/linux/direct/google-chrome-stable_current_amd64.deb
      apt-get install -y -qq /tmp/chrome.deb || (apt-get -f install -y -qq && apt-get install -y -qq /tmp/chrome.deb)
      rm -f /tmp/chrome.deb
    else
      echo "Install chromium manually on ARM Ubuntu (snap install chromium or Debian chromium package)." >&2
      exit 1
    fi
  fi
fi

echo "[2/4] Installing karpat-computer binary..."
TMP_BIN=""
cleanup() {
  [ -n "$TMP_BIN" ] && rm -f "$TMP_BIN" "${TMP_BIN}.sha256" 2>/dev/null || true
}
trap cleanup EXIT

if [ -n "$LOCAL_BIN" ] && [ -f "$LOCAL_BIN" ]; then
  BIN_SRC="$LOCAL_BIN"
else
  ARCH="$(detect_arch)"
  ASSET="karpat-computer-linux-${ARCH}"
  if [ "$VERSION" = "latest" ]; then
    BASE_URL="https://github.com/${REPO}/releases/latest/download"
  else
    BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
  fi
  TMP_BIN="$(mktemp /tmp/karpat-computer.XXXXXX)"
  echo "Downloading ${BASE_URL}/${ASSET}..."
  curl -fsSL "${BASE_URL}/${ASSET}" -o "$TMP_BIN"
  if curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_BIN}.sha256" 2>/dev/null; then
    EXPECTED="$(awk -v a="$ASSET" '$2 == a { print $1 }' "${TMP_BIN}.sha256")"
    if [ -n "$EXPECTED" ]; then
      ACTUAL="$(sha256sum "$TMP_BIN" | awk '{ print $1 }')"
      if [ "$EXPECTED" != "$ACTUAL" ]; then
        echo "Checksum mismatch for ${ASSET} (expected ${EXPECTED}, got ${ACTUAL})" >&2
        exit 1
      fi
      echo "SHA-256 verified."
    fi
  fi
  BIN_SRC="$TMP_BIN"
fi

systemctl stop karpat-computer.service 2>/dev/null || true
install -m 0755 "$BIN_SRC" "$INSTALL_BIN"
ln -sf "$INSTALL_BIN" /usr/local/bin/kc

echo "[3/4] Provisioning 256-bit token & isolated browser profile..."
mkdir -p "$TOKEN_DIR" "$PROFILE_DIR"
chmod 0700 "$TOKEN_DIR" "$PROFILE_DIR"
if [ ! -s "$TOKEN_FILE" ]; then
  od -An -tx1 -N32 /dev/urandom | tr -d ' \n' > "$TOKEN_FILE"
  echo "" >> "$TOKEN_FILE"
  chmod 0600 "$TOKEN_FILE"
fi

echo "[4/4] Installing hardened systemd service (127.0.0.1:7700)..."
cat > /etc/systemd/system/karpat-computer.service <<'EOF'
[Unit]
Description=karpat-computer Daemon (Ref-Driven Browser Loop + MCP + Live Viewer)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/karpat-computer serve \
  --listen 127.0.0.1:7700 \
  --mode desktop \
  --width 1440 \
  --height 900 \
  --token-file /etc/karpat-computer/token \
  --profile /var/lib/karpat-computer/profile \
  --allow-exec
Restart=on-failure
RestartSec=2
LimitNOFILE=65535
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable karpat-computer.service
systemctl restart karpat-computer.service
sleep 2
systemctl is-active --quiet karpat-computer.service
echo "READY: karpat-computer active on 127.0.0.1:7700 (token stored at $TOKEN_FILE)"
