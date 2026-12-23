#!/usr/bin/env bash
# Runs the tests of the async runtime as wasip1 against the fake host in
# internal/testhost. Extra arguments go to `go test`.
#
# The package builds only with Golem's Go toolchain fork, so the script installs
# the pinned release below into the user's cache first. internal/testhost pins
# Wasmtime.
set -euo pipefail

tag=go1.27.1-golem.6
case "$(uname -s)-$(uname -m)" in
Linux-x86_64)
    platform=linux-amd64
    sha256=c179447b00aa0a444ac811e710d734de3b09f7302aac6ebffe8c15a0a1d5c338
    ;;
Linux-aarch64)
    platform=linux-arm64
    sha256=e9f2cfeab35c7388863dbf94e66f387e9f2953702ef987c4ff650d6baeeb748b
    ;;
Darwin-x86_64)
    platform=darwin-amd64
    sha256=21de094ce4d0bf3f5f0cd50ef1d6c12cd0c8243596da046ea83c416b8eb69fae
    ;;
Darwin-arm64)
    platform=darwin-arm64
    sha256=2fcd5d593968a4d91ac7a6ba571559cb30183d2b8297982014f92468cae16d53
    ;;
*)
    echo "no Golem Go toolchain for $(uname -sm)" >&2
    exit 1
    ;;
esac

cd "$(dirname "$0")/.."
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

toolchain="${XDG_CACHE_HOME:-$HOME/.cache}/golem-go/$tag"
if [ ! -x "$toolchain/bin/go" ]; then
    archive="$work/go.tbz"
    curl -fsSL --retry 3 -o "$archive" \
        "https://github.com/golemcloud/go/releases/download/$tag/go-$platform-bootstrap.tbz"
    echo "$sha256  $archive" | shasum -a 256 -c -
    mkdir -p "$(dirname "$toolchain")"
    unpacked="$(mktemp -d "$toolchain.XXXXXX")"
    tar -xjf "$archive" -C "$unpacked" --strip-components=1
    rm -rf "$toolchain"
    mv "$unpacked" "$toolchain"
fi

export GOTOOLCHAIN=local
go="$toolchain/bin/go"
(cd internal/testhost && "$go" build -o "$work/testhost" .)

# The timer of a test timeout would be one more host clock wait in every test.
GOOS=wasip1 GOARCH=wasm "$go" test -count=1 -timeout=0 -ldflags=-checklinkname=0 \
    -exec "$work/testhost" "$@" ./wit/async
