#!/bin/sh
set -eu

ARCH="$(uname -m)"
case "$ARCH" in
  aarch64*|arm64) ASSET_ARCH="arm64" ;;
  armv7l|armv7|armv8l) ASSET_ARCH="armv7" ;;
  x86_64|amd64) ASSET_ARCH="amd64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
TMP_DIR=""
cleanup() {
  if [ -n "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT HUP INT TERM

# Prefer the already-extracted release archive. This also supports copying the
# archive from a PC to an N1 that cannot fetch GitHub directly.
if [ -f "$SCRIPT_DIR/hggo-web" ]; then
  PACKAGE_DIR="$SCRIPT_DIR"
else
  VERSION="${1:-latest}"
  BASE_URL="https://github.com/Arlene206/hggo-web/releases"
  if [ "$VERSION" = "latest" ]; then
    DOWNLOAD_URL="$BASE_URL/latest/download/hggo-web-linux-$ASSET_ARCH.tar.gz"
  else
    case "$VERSION" in
      v*) TAG="$VERSION" ;;
      *) TAG="v$VERSION" ;;
    esac
    DOWNLOAD_URL="$BASE_URL/download/$TAG/hggo-web-linux-$ASSET_ARCH.tar.gz"
  fi

  TMP_DIR="$(mktemp -d)"
  if command -v curl >/dev/null 2>&1; then
    curl -fL "$DOWNLOAD_URL" -o "$TMP_DIR/hggo-web.tar.gz"
  else
    wget -O "$TMP_DIR/hggo-web.tar.gz" "$DOWNLOAD_URL"
  fi
  tar -xzf "$TMP_DIR/hggo-web.tar.gz" -C "$TMP_DIR"
  PACKAGE_DIR="$TMP_DIR"
fi

# OpenWrt/iStoreOS BusyBox builds may not include the optional `install`
# applet. Use the basic mkdir/cp/chmod tools that are present on minimal images.
mkdir -p /opt/hggo-web
cp "$PACKAGE_DIR/hggo-web" /opt/hggo-web/hggo-web
chmod 0755 /opt/hggo-web/hggo-web

if [ -e /etc/rc.common ]; then
  mkdir -p /etc/init.d
  cp "$PACKAGE_DIR/hggo-web.init" /etc/init.d/hggo-web
  chmod 0755 /etc/init.d/hggo-web
  /etc/init.d/hggo-web enable
  /etc/init.d/hggo-web restart 2>/dev/null || /etc/init.d/hggo-web start
elif command -v systemctl >/dev/null 2>&1; then
  mkdir -p /etc/systemd/system
  cp "$PACKAGE_DIR/hggo-web.service" /etc/systemd/system/hggo-web.service
  chmod 0644 /etc/systemd/system/hggo-web.service
  systemctl daemon-reload
  systemctl enable --now hggo-web.service
else
  echo "Binary installed in /opt/hggo-web. Configure your init system to run it with --listen 0.0.0.0:8080."
fi

echo "hggo-web installed. Open http://<N1-LAN-IP>:8080/"
