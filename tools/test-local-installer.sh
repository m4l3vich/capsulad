#!/bin/sh
# Exercise the local release wrapper without Docker, Go builds or a device.
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/capsulad-test-local-installer.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
mkdir -p tools installer fake-bin deploy/mini-rockchip-stock \
    build/gnu/release/bin build/gnu/release/lib build/gnu/release/apps
cp "$root/tools/release.sh" "$root/tools/stage-migrations.sh" tools/
for step in core apps installer; do
    printf "printf 'building %s\\\\n'\n" "$step" > "tools/build-$step.sh"
done
for file in bin/capsulad bin/capsulad-cli lib/capsulad-native.json \
    lib/capsulad-quickjs lib/capsulad-micropython lib/capsulad-waketrain lib/libcapsulad.so.1.0.0; do
    touch "build/gnu/release/$file"
done
for n in 0 1 2 3 4 5 6 7 8 9; do
    touch "build/gnu/release/apps/org.capsulad.fixture$n-1.tar.gz"
done
touch deploy/mini-rockchip-stock/S99capsulad.sh deploy/S99sysmon.sh
cat > fake-bin/go <<'EOF'
#!/bin/sh
set -eu
case "$*" in
    'env GOHOSTOS') echo darwin ;;
    'env GOHOSTARCH') echo arm64 ;;
    'run ./cmd/stage-release -out '*) touch "$4/release.json"; echo 'staged core' ;;
    'run ./cmd/stage-apps -out '*) touch "$4/apps.json"; echo 'staged apps' ;;
    *) exit 1 ;;
esac
EOF
chmod +x fake-bin/go

PATH="$tmp/fake-bin:$PATH" sh tools/release.sh local-installer \
    --platform mini-rockchip-stock --profile release --version 1.2.3 >stdout 2>stderr
if [ -s stdout ]; then
    echo 'local-installer leaked human-readable output to stdout' >&2
    exit 1
fi
set -- build/installer-artifacts/mini-rockchip-stock.*
test "$#" -eq 1
test -f "$1/release.json"
test -f "$1/apps.json"
for message in 'building core' 'building apps' 'building installer' 'staged core' 'staged apps' \
    "  ./build/installer/darwin-arm64/capsulad-installer -artifacts $1"; do
    grep -Fx "$message" stderr >/dev/null
done

# Forwarding --migrations-dir stages ordered migrations and the v1.1.0 dispatcher.
mkdir -p "$tmp/custom-migrations"
printf '#!/bin/sh\nexit 0\n' > "$tmp/custom-migrations/0001-one.sh"
printf '#!/bin/sh\nexit 0\n' > "$tmp/custom-migrations/0002-two.sh"
PATH="$tmp/fake-bin:$PATH" sh tools/release.sh local-installer \
    --platform mini-rockchip-stock --profile release --version 1.2.3 \
    --migrations-dir "$tmp/custom-migrations" >stdout2 2>stderr2
if [ -s stdout2 ]; then
    echo 'local-installer with migrations leaked human-readable output to stdout' >&2
    exit 1
fi
grep -F 'migrations (2): 0001-one 0002-two' stderr2 >/dev/null

# --no-migrations omits migrations even when deploy/migrations exists.
mkdir -p deploy/migrations
printf '#!/bin/sh\nexit 0\n' > deploy/migrations/0001-default.sh
PATH="$tmp/fake-bin:$PATH" sh tools/release.sh local-installer \
    --platform mini-rockchip-stock --profile release --version 1.2.3 \
    --no-migrations >stdout3 2>stderr3
if [ -s stdout3 ]; then
    echo 'local-installer with --no-migrations leaked human-readable output to stdout' >&2
    exit 1
fi
if grep -F '0001-default' stderr3 >/dev/null; then
    echo 'local-installer with --no-migrations staged deploy/migrations' >&2
    exit 1
fi
