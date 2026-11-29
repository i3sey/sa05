#!/usr/bin/env bash
#
# Build the patched Telegram WS Proxy as the Android arm64 `libtgwsproxy.so`.
#
# Applies third_party/tg-ws-proxy-android/0001-cf-http-fallback.patch on top of
# tg-ws-proxy-android-1.2.0.tar.gz so Cloudflare WebSocket connections fall back
# to HTTP port 80 when TLS on port 443 is blocked by DPI/mobile networks.
#
# Usage: scripts/build-tgwsproxy-arm64.sh
# Env overrides: ANDROID_SDK_ROOT, ANDROID_NDK_HOME, ANDROID_API
set -euo pipefail

readonly NDK_VERSION=29.0.14206865
readonly ANDROID_API="${ANDROID_API:-24}"
readonly TG_ARCHIVE_SHA256=328409ea4dfcbc50eb3b9dbc24dec9535442a69d926b91e8fb2578fb7f71abba

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TG_DIR="$REPO_ROOT/third_party/tg-ws-proxy-android"
TG_ARCHIVE="$TG_DIR/tg-ws-proxy-android-1.2.0.tar.gz"
TG_PATCH="$TG_DIR/0001-cf-http-fallback.patch"
OUT="$REPO_ROOT/app/src/main/jniLibs/arm64-v8a/libtgwsproxy.so"

sdk_root="${ANDROID_SDK_ROOT:-${ANDROID_HOME:-}}"
ndk="${ANDROID_NDK_HOME:-${ANDROID_NDK_ROOT:-}}"
if [[ -z "$ndk" && -n "$sdk_root" ]]; then
    ndk="$sdk_root/ndk/$NDK_VERSION"
fi
if [[ -z "$ndk" || ! -f "$ndk/source.properties" ]]; then
    echo "Android NDK $NDK_VERSION not found; set ANDROID_SDK_ROOT or ANDROID_NDK_HOME" >&2
    exit 2
fi

toolchain="$ndk/toolchains/llvm/prebuilt/linux-x86_64"
cc="$toolchain/bin/aarch64-linux-android${ANDROID_API}-clang"
nm="$toolchain/bin/llvm-nm"
page_ldflags="-Wl,-z,max-page-size=16384,-z,common-page-size=16384"

for tool in go tar patch python3 "$cc" "$nm"; do
    command -v "$tool" >/dev/null || {
        echo "Required tool not found: $tool" >&2
        exit 2
    }
done

echo "$TG_ARCHIVE_SHA256  $TG_ARCHIVE" | sha256sum --check --status || {
    echo "TG WS Proxy source archive checksum mismatch" >&2
    exit 1
}

work_dir=$(mktemp -d "${TMPDIR:-/tmp}/sa05-tgws.XXXXXX")
trap 'rm -rf "$work_dir"' EXIT

tar -xzf "$TG_ARCHIVE" -C "$work_dir"
patch -d "$work_dir/tg-ws-proxy-android-1.2.0" -p1 < "$TG_PATCH"

echo ">> Cross-compiling android/arm64 libtgwsproxy.so"
(
    cd "$work_dir/tg-ws-proxy-android-1.2.0"
    GOOS=android GOARCH=arm64 CGO_ENABLED=1 CC="$cc" \
        GOTOOLCHAIN=local GOFLAGS=-mod=readonly \
        go build \
            -buildmode=c-shared \
            -buildvcs=false \
            -trimpath \
            -ldflags="-s -w -linkmode=external -extldflags=$page_ldflags" \
            -o "$work_dir/libtgwsproxy.so" \
            ./tg-ws-proxy.go
)

echo ">> Validating 16 KB page alignment and exported symbols"
python3 "$REPO_ROOT/scripts/check-elf-16kb.py" "$work_dir/libtgwsproxy.so"
for symbol in StartProxy StopProxy SetPoolSize SetCfProxyCacheDir SetCfProxyConfig GetStats FreeString; do
    "$nm" -D --defined-only "$work_dir/libtgwsproxy.so" | grep -E "[[:space:]]$symbol$" >/dev/null || {
        echo "libtgwsproxy.so does not export $symbol" >&2
        exit 1
    }
done

mkdir -p "$(dirname "$OUT")"
install -m 0644 "$work_dir/libtgwsproxy.so" "$OUT"
sha256sum "$OUT"
