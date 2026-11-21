#!/usr/bin/env bash
set -euo pipefail

# Easy installer for voicetune: downloads a verified GitHub Release binary by default.
# Use --from-source to compile locally with Go instead.
REPO="${VOICETUNE_REPO:-ekroon/voicetune}"
INSTALL_DIR="${VOICETUNE_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${VOICETUNE_VERSION:-latest}"
FROM_SOURCE=0

for arg in "$@"; do
  case "$arg" in
    --from-source) FROM_SOURCE=1 ;;
    -h|--help)
      echo "Usage: install.sh [--from-source]"
      echo "Env: VOICETUNE_REPO=owner/repo VOICETUNE_VERSION=vX.Y.Z|latest VOICETUNE_INSTALL_DIR=~/.local/bin"
      exit 0
      ;;
  esac
done

mkdir -p "$INSTALL_DIR"

if [ "$FROM_SOURCE" -eq 1 ]; then
  if ! command -v go >/dev/null 2>&1; then
    echo "error: Go 1.22+ is required for --from-source (https://go.dev/dl/)" >&2
    exit 1
  fi
  if [ -f "go.mod" ] && grep -q "module github.com/ekroon/voicetune" go.mod; then
    echo "Building voicetune from local checkout..."
    go build -ldflags "-s -w" -o "$INSTALL_DIR/voicetune" .
  else
    echo "Installing voicetune via go install..."
    GOBIN="$INSTALL_DIR" go install "github.com/${REPO}@latest"
  fi
else
  OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64|amd64) ARCH="amd64" ;;
    arm64|aarch64) ARCH="arm64" ;;
    *) echo "error: unsupported architecture: $ARCH" >&2; exit 1 ;;
  esac
  case "$OS" in
    darwin|linux) ;;
    *) echo "error: unsupported OS: $OS (use --from-source)" >&2; exit 1 ;;
  esac

  ASSET="voicetune_${OS}_${ARCH}.tar.gz"
  TMP_DIR="$(mktemp -d)"
  trap 'rm -rf "$TMP_DIR"' EXIT

  echo "Downloading ${ASSET} from GitHub release (${REPO} @ ${VERSION})..."
  if command -v gh >/dev/null 2>&1; then
    if [ "$VERSION" = "latest" ]; then
      gh release download --repo "$REPO" --pattern "$ASSET" --pattern "checksums.txt" --dir "$TMP_DIR"
    else
      gh release download "$VERSION" --repo "$REPO" --pattern "$ASSET" --pattern "checksums.txt" --dir "$TMP_DIR"
    fi
  else
    TOKEN="${GH_TOKEN:-${GITHUB_TOKEN:-}}"
    AUTH_ARGS=()
    if [ -n "$TOKEN" ]; then
      AUTH_ARGS=(-H "Authorization: Bearer $TOKEN")
    fi
    if [ "$VERSION" = "latest" ]; then
      API_URL="https://api.github.com/repos/${REPO}/releases/latest"
    else
      API_URL="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
    fi
    RELEASE_JSON="$(curl -fsSL "${AUTH_ARGS[@]}" -H "Accept: application/vnd.github+json" "$API_URL")"
    download_asset() {
      local name="$1"
      local api_asset_url
      api_asset_url="$(printf '%s' "$RELEASE_JSON" | python3 -c "import json,sys; d=json.load(sys.stdin); print(next((a['url'] for a in d.get('assets',[]) if a['name']==sys.argv[1]), ''))" "$name")"
      if [ -z "$api_asset_url" ]; then
        echo "error: asset $name not found in release" >&2
        exit 1
      fi
      curl -fsSL "${AUTH_ARGS[@]}" -H "Accept: application/octet-stream" -o "$TMP_DIR/$name" "$api_asset_url"
    }
    download_asset "$ASSET"
    download_asset "checksums.txt"
  fi

  if [ -f "$TMP_DIR/checksums.txt" ]; then
    EXPECTED="$(awk -v f="$ASSET" '$2 == f || $2 == "*"f {print $1}' "$TMP_DIR/checksums.txt")"
    if [ -n "$EXPECTED" ]; then
      if command -v shasum >/dev/null 2>&1; then
        ACTUAL="$(shasum -a 256 "$TMP_DIR/$ASSET" | awk '{print $1}')"
      else
        ACTUAL="$(sha256sum "$TMP_DIR/$ASSET" | awk '{print $1}')"
      fi
      if [ "$EXPECTED" != "$ACTUAL" ]; then
        echo "error: checksum mismatch for $ASSET (expected $EXPECTED, got $ACTUAL)" >&2
        exit 1
      fi
    fi
  fi

  tar -xzf "$TMP_DIR/$ASSET" -C "$TMP_DIR"
  install -m 0755 "$TMP_DIR/voicetune" "$INSTALL_DIR/voicetune"
fi

echo "Installed: $INSTALL_DIR/voicetune ($("$INSTALL_DIR/voicetune" --version 2>/dev/null || true))"
case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *) echo "Add to PATH: export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
esac
"$INSTALL_DIR/voicetune" doctor || true

