#!/bin/sh
set -eu

ARCH="$(uname -m)"
case "$ARCH" in
  aarch64|arm64) ASSET_ARCH="arm64" ;;
  armv7l|armv7) ASSET_ARCH="armv7" ;;
  x86_64|amd64) ASSET_ARCH="amd64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

VERSION="${1:-latest}"
BASE_URL="https://github.com/Arlene206/hggo-web/releases"
if [ "$VERSION" = "latest" ]; then
  DOWNLOAD_URL="$BASE_URL/latest/download/hggo-web-linux-$ASSET_ARCH.tar.gz"
else
  DOWNLOAD_URL="$BASE_URL/download/$VERSION/hggo-web-linux-$ASSET_ARCH.tar.gz"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT HUP INT TERM

if command -v curl >/dev/null 2>&1; then
  curl -fL "$DOWNLOAD_URL" -o "$TMP_DIR/hggo-web.tar.gz"
else
  wget -O "$TMP_DIR/hggo-web.tar.gz" "$DOWNLOAD_URL"
fi

tar -xzf "$TMP_DIR/hggo-web.tar.gz" -C "$TMP_DIR"
install -d /opt/hggo-web
install -m 0755 "$TMP_DIR/hggo-web" /opt/hggo-web/hggo-web

if [ -e /etc/rc.common ]; then
  install -m 0755 "$TMP_DIR/hggo-web.init" /etc/init.d/hggo-web
  /etc/init.d/hggo-web enable
  /etc/init.d/hggo-web restart 2>/dev/null || /etc/init.d/hggo-web start
elif command -v systemctl >/dev/null 2>&1; then
  install -m 0644 "$TMP_DIR/hggo-web.service" /etc/systemd/system/hggo-web.service
  systemctl daemon-reload
  systemctl enable --now hggo-web.service
else
  echo "Binary installed in /opt/hggo-web. Configure your init system to run it with --listen 0.0.0.0:8080."
fi

echo "hggo-web installed. Open http://<N1-LAN-IP>:8080/"
