#!/bin/sh
# Development-only local catalog fixture for the Web UI.
#
# The simulator deliberately has no official channel, so the Web UI normally
# reports the catalog as unsupported. This script stages real app archives into
# a directory shaped like the published app channel: apps.json, apps-meta.json
# and the package archives. Run capsulad with -catalog-fixture to serve it.
#
# It uses the same staging tool and manifest validation as a release, so the
# fixture exercises the production catalog and install paths. It never runs the
# staged applications and must not be used on a speaker.
#
# Usage:
#   sh tools/dev-catalog.sh [OUT] [ARCHIVE...]
#
# With no archives, every build/apps/*.tar.gz is staged. Build some first with
# `make <app>` (for example `make simon`) or `make deploy-bundle`.
# PLATFORM (a release slug), VERSION and LIBC override the defaults.
set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=${1:-build/catalog-fixture}
if [ $# -gt 0 ]; then shift; fi
PLATFORM=${PLATFORM:-mini-rockchip-stock}
VERSION=${VERSION:-dev}
LIBC=${LIBC:-gnu}
CORE=${CORE:-0.0.0}

case "$PLATFORM" in
    mini-rockchip-stock) DAEMON_PLATFORM=CAPSULA_MINI_ROCKCHIP_STOCK ;;
    fat-rockchip-stock) DAEMON_PLATFORM=FAT_ROCKCHIP_STOCK ;;
    mini-amlogic-stock) DAEMON_PLATFORM=CAPSULA_MINI_AMLOGIC_STOCK ;;
    mini-amlogic-alpine) DAEMON_PLATFORM=CAPSULA_MINI_AMLOGIC_ALPINE ;;
    *) echo "unknown PLATFORM $PLATFORM (mini-rockchip-stock, fat-rockchip-stock, mini-amlogic-stock, mini-amlogic-alpine)" >&2; exit 1 ;;
esac

if [ "$#" -eq 0 ]; then
    set -- "$ROOT"/build/apps/*.tar.gz
    [ -f "$1" ] || {
        echo "no app archives in build/apps; run 'make <app>' (for example 'make simon') first" >&2
        exit 1
    }
fi

ARCHIVES=
for archive in "$@"; do
    [ -f "$archive" ] || { echo "missing app archive $archive" >&2; exit 1; }
    archive=$(cd "$(dirname "$archive")" && pwd)/$(basename "$archive")
    if [ -z "$ARCHIVES" ]; then ARCHIVES=$archive; else ARCHIVES=$ARCHIVES,$archive; fi
done

case "$OUT" in
    /*) ;;
    *) OUT=$ROOT/$OUT ;;
esac
mkdir -p "$OUT"

# Go test/tool binaries on macOS need an external link mode (see the Makefile).
if [ "$(go env GOOS)" = darwin ]; then
    GOFLAGS="-ldflags=-linkmode=external"
    export GOFLAGS
fi

(cd "$ROOT/installer" && go run ./cmd/stage-apps \
    -out "$OUT" -version "$VERSION" -core "$CORE" \
    -platform "$PLATFORM" -libc "$LIBC" -apps "$ARCHIVES" -flat)

cat <<EOF

Catalog fixture ready: $OUT

Start the daemon with:
  ./build/bin/capsulad -platform simulator -data-dir build/dev-web \\
    -dev-admin build/dev-web/run/dev.sock -web-addr 127.0.0.1:8443 \\
    -catalog-fixture $OUT -catalog-platform $DAEMON_PLATFORM

Then open https://127.0.0.1:8443 (or the Vite dev server) and Install an app.
Names come from apps-meta.json; archives are re-hashed before installation.
EOF
