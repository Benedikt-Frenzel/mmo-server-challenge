#!/usr/bin/env bash
# Submission contract: runs once as root on a clean Ubuntu 24.04 box.
# Installs the pinned Go toolchain into /usr/local/go and links go/gofmt into
# /usr/local/bin, which every user already has on PATH in a fresh shell.
set -euo pipefail

# go.mod requires go >= 1.26.0, so pin the latest 1.26 patch.
GO_VERSION=1.26.11

[ "$(id -u)" -eq 0 ] || { echo "install.sh: run as root" >&2; exit 1; }

case "$(uname -m)" in
  x86_64)         GO_ARCH=amd64; GO_SHA256=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec ;;
  aarch64|arm64)  GO_ARCH=arm64; GO_SHA256=6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e ;;
  *) echo "install.sh: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

if [ -x /usr/local/go/bin/go ] && [[ "$(/usr/local/go/bin/go version)" == "go version go${GO_VERSION} "* ]]; then
  echo "install.sh: Go ${GO_VERSION} already installed"
else
  apt-get update -qq
  apt-get install -y -qq curl ca-certificates

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  echo "install.sh: downloading Go ${GO_VERSION} for linux/${GO_ARCH}"
  curl -fsSL -o "$tmp/go.tar.gz" "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
  printf '%s  %s\n' "$GO_SHA256" "$tmp/go.tar.gz" | sha256sum -c -

  rm -rf /usr/local/go
  tar -C /usr/local -xzf "$tmp/go.tar.gz"
fi

ln -sf /usr/local/go/bin/go /usr/local/bin/go
ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt
/usr/local/go/bin/go version
