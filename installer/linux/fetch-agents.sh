#!/bin/sh
# vamanager2-fetch-agents: installs the relay agents the node runs (see docs/RELAY.md)
# from their official releases, verified against the sha256 digests pinned below.
#
#   vamanager2-fetch-agents [--dir DIR]     (default /usr/local/lib/vamanager2/bin)
#
# The agents are downloaded rather than shipped with VAManager 2.0: the Pangolin CLI is
# partly under a commercial license that does not allow redistribution.
set -eu

PLAYIT_VERSION="2.1.0"
PLAYIT_URL="https://github.com/playit-cloud/playit-agent/releases/download/v${PLAYIT_VERSION}"
PANGOLIN_VERSION="0.24.1"
PANGOLIN_URL="https://github.com/fosrl/cli/releases/download/${PANGOLIN_VERSION}"

DIR="/usr/local/lib/vamanager2/bin"
[ "${1:-}" = "--dir" ] && DIR="$2"

case "$(uname -m)" in
  x86_64 | amd64)
    PLAYITD_ASSET="playit-linux-amd64"
    PLAYITD_SHA="86f36c295f281b575269c216d58268c4ebdb7efa7fe9d012542295cc7d043e24"
    PLAYIT_ASSET="playit-cli-linux-amd64"
    PLAYIT_SHA="364c365900fbc207b85846e9d7534d0a747a0f70b22c5d967f3b001f2c14363e"
    PANGOLIN_ASSET="pangolin-cli_linux_amd64"
    PANGOLIN_SHA="1d667375cb9dae3ca61d3597ddc22ae16dc38e858645dd64780bd57849874f85"
    ;;
  aarch64 | arm64)
    PLAYITD_ASSET="playit-linux-aarch64"
    PLAYITD_SHA="b72725a627685e0064ba3c5ccf3ac5ba45278620e3fc1bba1bb5d9f8ec40a538"
    PLAYIT_ASSET="playit-cli-linux-aarch64"
    PLAYIT_SHA="54d5e3bbbf98f4ebdf29b317f45d45e10c3775eaf0418ea75b01fb4fda6477f5"
    PANGOLIN_ASSET="pangolin-cli_linux_arm64"
    PANGOLIN_SHA="5c9721a55f2471e39912fea1df87c16699c463552b68d1a3fc13e3000ce4a88d"
    ;;
  *)
    echo "vamanager2-fetch-agents: no relay agents for $(uname -m); only Direct mode is available." >&2
    exit 0
    ;;
esac

# Base URLs can be overridden for tests and mirrors; digests cannot.
PLAYIT_URL="${VAM2_PLAYIT_URL:-$PLAYIT_URL}"
PANGOLIN_URL="${VAM2_PANGOLIN_URL:-$PANGOLIN_URL}"

mkdir -p "$DIR"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# fetch NAME URL SHA256: skips the download when the installed file already matches.
fetch() {
  name="$1" url="$2" sha="$3"
  if [ -f "$DIR/$name" ] && [ "$(sha256sum "$DIR/$name" | cut -d' ' -f1)" = "$sha" ]; then
    echo "  $name is up to date"
    return 0
  fi
  echo "  downloading $name"
  curl -fsSL --retry 3 -o "$TMP/$name" "$url"
  got="$(sha256sum "$TMP/$name" | cut -d' ' -f1)"
  if [ "$got" != "$sha" ]; then
    echo "vamanager2-fetch-agents: checksum mismatch for $url (got $got)" >&2
    exit 1
  fi
  install -m 0755 "$TMP/$name" "$DIR/$name"
}

echo "Installing relay agents into $DIR"
fetch playitd "$PLAYIT_URL/$PLAYITD_ASSET" "$PLAYITD_SHA"
fetch playit "$PLAYIT_URL/$PLAYIT_ASSET" "$PLAYIT_SHA"
fetch pangolin "$PANGOLIN_URL/$PANGOLIN_ASSET" "$PANGOLIN_SHA"
