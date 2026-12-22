#!/usr/bin/env bash
# Starts a built plugin the way Orbuzo does when it installs one, and checks that it reports the
# expected id and version. Orbuzo refuses a release whose program disagrees with its manifest.
#
#   scripts/check-build.sh <path to source-type or source-type.exe> <version>
set -euo pipefail

BIN="${1:?usage: scripts/check-build.sh <program> <version>}"
VERSION="${2:?usage: scripts/check-build.sh <program> <version>}"
WANT_ID="freedom.youtube"

out=$(
  {
    echo '{"jsonrpc":"2.0","id":1,"method":"getSourceTypeInfo","params":{"protocol":"1.0","host":{"name":"release check","version":"0","os":"ci"},"locale":"en-US"}}'
    sleep 1
    echo '{"jsonrpc":"2.0","id":2,"method":"shutdown"}'
  } | "$BIN"
)
answer=$(grep -m1 '"id":1' <<<"$out" || true)
id=$(jq -r '.result.about.id' <<<"$answer")
version=$(jq -r '.result.versions.source_type' <<<"$answer")
protocol=$(jq -r '.result.versions.protocol' <<<"$answer")

if [[ "$id" != "$WANT_ID" || "$version" != "$VERSION" || "$protocol" != "1.0" ]]; then
  echo "unexpected getSourceTypeInfo answer from $BIN:" >&2
  echo "$answer" >&2
  exit 1
fi
echo "$BIN: $id $version, protocol $protocol"
