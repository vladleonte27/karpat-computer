#!/usr/bin/env bash
set -euo pipefail

# One-line karpat-computer installer for Ubuntu 24.04 / Debian 12 VPSs.
# Downloads the latest static Go binary from GitHub Releases (or installs a local path passed as $1),
# ensures Chromium/Chrome and the Linux desktop are installed, provisions a 256-bit Bearer token, and
# starts a systemd service bound strictly to 127.0.0.1:7700.
#
# The daemon runs as the dedicated non-root user "karpat" (home /home/karpat, files in
# /home/karpat/workspace), so Chrome keeps its sandbox: no --no-sandbox banner.
#   KC_USER=name   use another account name (default: karpat)
#   KC_SUDO=0      do not give that account passwordless sudo (default: 1, so the agent's
#                  Terminal can still apt-get install like the old root service could)

REPO="${KC_REPO:-vladleonte27/karpat-computer}"
VERSION="${KC_VERSION:-latest}"
LOCAL_BIN="${1:-}"

INSTALL_BIN="/usr/local/bin/karpat-computer"
TOKEN_DIR="/etc/karpat-computer"
TOKEN_FILE="${TOKEN_DIR}/token"
DATA_DIR="/var/lib/karpat-computer"
PROFILE_DIR="${DATA_DIR}/profile"
KC_USER="${KC_USER:-karpat}"
KC_HOME="/home/${KC_USER}"
WORKSPACE_DIR="${KC_HOME}/workspace"
KC_SUDO="${KC_SUDO:-1}"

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

echo "[1/5] Checking Linux Desktop (Xvfb, Openbox, Tint2, Terminal, Files) & Chrome..."
# Everything the desktop uses. Missing ones are installed (one by one if a batch fails, so a
# package an older release lacks, e.g. fonts-inter, never blocks the rest).
WANT_PKGS="xvfb openbox tint2 xfce4-terminal thunar x11-xserver-utils xdotool xclip ffmpeg x11vnc \
  dbus-x11 adwaita-icon-theme hsetroot feh fonts-inter fonts-dejavu-core fonts-liberation \
  sudo curl ca-certificates"
MISSING=""
for p in $WANT_PKGS; do
  dpkg -s "$p" >/dev/null 2>&1 || MISSING="$MISSING $p"
done
if [ -n "$MISSING" ]; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq || true
  # shellcheck disable=SC2086
  if ! apt-get install -y -qq $MISSING >/dev/null 2>&1; then
    for p in $MISSING; do apt-get install -y -qq "$p" >/dev/null 2>&1 || echo "  (skipped unavailable package: $p)"; done
  fi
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

echo "[2/5] Installing karpat-computer binary..."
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

echo "[3/5] Creating the '${KC_USER}' account (Chrome keeps its sandbox when not run as root)..."
if ! id -u "$KC_USER" >/dev/null 2>&1; then
  useradd --system --create-home --home-dir "$KC_HOME" --shell /bin/bash --user-group \
    --comment "Karpat Computer" "$KC_USER"
fi
mkdir -p "$KC_HOME" "$WORKSPACE_DIR"
if [ "$KC_SUDO" = "1" ]; then
  printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$KC_USER" > /etc/sudoers.d/karpat-computer.tmp
  chmod 0440 /etc/sudoers.d/karpat-computer.tmp
  if visudo -cf /etc/sudoers.d/karpat-computer.tmp >/dev/null 2>&1; then
    mv -f /etc/sudoers.d/karpat-computer.tmp /etc/sudoers.d/karpat-computer
  else
    rm -f /etc/sudoers.d/karpat-computer.tmp
  fi
else
  rm -f /etc/sudoers.d/karpat-computer
fi

# Ubuntu 24.04 blocks unprivileged user namespaces for binaries without an AppArmor
# profile, which is what Chrome's sandbox needs. Ubuntu ships profiles for Google Chrome;
# add one only when the installed browser has none.
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo 0)" = "1" ] \
   && command -v apparmor_parser >/dev/null 2>&1; then
  for BROWSER_EXE in /opt/google/chrome/chrome /usr/lib/chromium/chromium; do
    [ -x "$BROWSER_EXE" ] || continue
    if ! grep -rqsF "$BROWSER_EXE" /etc/apparmor.d 2>/dev/null; then
      NAME="karpat-$(basename "$BROWSER_EXE")"
      cat > "/etc/apparmor.d/${NAME}" <<AAEOF
abi <abi/4.0>,
include <tunables/global>

profile ${NAME} ${BROWSER_EXE} flags=(unconfined) {
  userns,
  include if exists <local/${NAME}>
}
AAEOF
      apparmor_parser -r "/etc/apparmor.d/${NAME}" 2>/dev/null || true
    fi
  done
fi

echo "[4/5] Provisioning 256-bit token, data dir & isolated browser profile..."
mkdir -p "$TOKEN_DIR" "$DATA_DIR" "$PROFILE_DIR"
chmod 0700 "$TOKEN_DIR" "$DATA_DIR" "$PROFILE_DIR"
if [ ! -s "$TOKEN_FILE" ]; then
  od -An -tx1 -N32 /dev/urandom | tr -d ' \n' > "$TOKEN_FILE"
  echo "" >> "$TOKEN_FILE"
fi
chmod 0600 "$TOKEN_FILE"

# Older releases ran as root and kept skills, vault, policy, routines and files in
# /root/.karpat-computer. Copy them over once (never overwriting, never deleting the source).
if [ -d /root/.karpat-computer ] && [ ! -e "${DATA_DIR}/.migrated-from-root" ]; then
  echo "  Migrating /root/.karpat-computer -> ${DATA_DIR} (files -> ${WORKSPACE_DIR})"
  for SRC in /root/.karpat-computer/* /root/.karpat-computer/.[!.]*; do
    [ -e "$SRC" ] || continue
    case "$(basename "$SRC")" in
      workspace) cp -an "$SRC/." "$WORKSPACE_DIR/" 2>/dev/null || true ;;
      *) cp -an "$SRC" "$DATA_DIR/" 2>/dev/null || true ;;
    esac
  done
  touch "${DATA_DIR}/.migrated-from-root"
fi

# The service account owns its state, token and home (a root-owned Chrome profile from an
# older release would otherwise refuse to start).
chown -R "$KC_USER:$KC_USER" "$DATA_DIR" "$KC_HOME" "$TOKEN_DIR"

echo "[5/5] Installing systemd service (127.0.0.1:7700, user ${KC_USER})..."
cat > /etc/systemd/system/karpat-computer.service <<EOF
[Unit]
Description=karpat-computer Daemon (Ref-Driven Browser Loop + MCP + Live Viewer)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${KC_USER}
Group=${KC_USER}
WorkingDirectory=${KC_HOME}
Environment=HOME=${KC_HOME}
Environment=GOMEMLIMIT=40MiB
Environment=GOGC=50
OOMScoreAdjust=-200
ExecStart=/usr/local/bin/karpat-computer serve \\
  --listen 127.0.0.1:7700 \\
  --mode desktop \\
  --width 1440 \\
  --height 900 \\
  --token-file ${TOKEN_FILE} \\
  --data-dir ${DATA_DIR} \\
  --profile ${PROFILE_DIR} \\
  --workspace ${WORKSPACE_DIR} \\
  --allow-exec
Restart=on-failure
RestartSec=2
# SIGTERM goes to the daemon alone, which closes Chrome cleanly (no "Restore pages?" next
# start) and stops the desktop; anything left after 15s is killed.
KillMode=mixed
TimeoutStopSec=15
LimitNOFILE=65535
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
