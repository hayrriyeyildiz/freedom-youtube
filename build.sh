#!/usr/bin/env bash
# Builds the YouTube source plugin, ready to install in Orbuzo Desktop, for:
#
#   windows-amd64     Windows on Intel/AMD
#   windows-arm64     Windows on ARM
#   darwin-universal  every Mac: Apple silicon and Intel, in one folder
#
# A universal macOS program holds both versions, and the Mac starts the one for its processor.
# yt-dlp ships that way. Our program and Deno come one per processor, so this script joins the two
# (join_macho, below): the same file layout Apple's lipo writes, each half copied unchanged, so each
# keeps its signature.
#
# Each lands in build/<platform>/ and is packed at the top level of
# dist/freedom-youtube_<version>_<platform>.zip:
#
#     source-type(.exe)   this program
#     yt-dlp(.exe)        downloads audio and captions from YouTube
#     deno(.exe)          the JavaScript runtime yt-dlp needs to read YouTube's player
#     README.md
#     LICENSE
#     licenses/           yt-dlp's and Deno's, which ship with them
#
# and the release manifest, with each zip's SHA-256, is written to
# dist/orbuzo-source-plugin.json.
#
# yt-dlp and Deno are pinned below, downloaded from their GitHub releases, and checked against the
# checksums each project publishes. Downloads are kept in .cache/downloads, so a rebuild does not
# fetch them again. To update yt-dlp — YouTube changes often, and yt-dlp follows — change
# YTDLP_VERSION and run this again.
#
#   ./build.sh                       all three platforms
#   ./build.sh windows-amd64         just the ones named
#
# VERSION=1.2.3 ./build.sh sets the version (default 0.3.0).
set -euo pipefail
cd "$(dirname "$0")"

VERSION="${VERSION:-0.3.0}"
YTDLP_VERSION=2026.10.26
DENO_VERSION=2.9.8

ALL_PLATFORMS=(windows-amd64 windows-arm64 darwin-universal)
CACHE=.cache/downloads
YTDLP=https://github.com/yt-dlp/yt-dlp/releases/download/$YTDLP_VERSION
DENO=https://github.com/denoland/deno/releases/download/v$DENO_VERSION

# fetch URL FILE: download URL into the cache as FILE, unless it is there already.
fetch() {
	if [ ! -f "$CACHE/$2" ]; then
		echo "downloading $2"
		curl -fsSL --retry 3 -o "$CACHE/$2.part" "$1"
		mv "$CACHE/$2.part" "$CACHE/$2"
	fi
}

# verify FILE NAME SUMFILE: FILE's SHA-256 must be in SUMFILE, next to NAME (the file's name in
# the release) or alone.
verify() {
	local want got
	want=$(grep -iE "(^|[[:space:]*])$2\$" "$3" | grep -oiE '[0-9a-f]{64}' | head -1 || true)
	[ -n "$want" ] || want=$(grep -oiE '[0-9a-f]{64}' "$3" | head -1)
	got=$(sha256sum "$1" | cut -d' ' -f1)
	if [ "${want,,}" != "$got" ]; then
		echo "checksum mismatch for $2: want $want, got $got" >&2
		rm -f "$1"
		exit 1
	fi
	echo "checksum ok: $2"
}

# macho FILE ARCHS: FILE must be a macOS program that runs on each of ARCHS (arm64, x86_64, or
# both: "arm64,x86_64"). Its arm64 version must also carry a code signature: Apple silicon refuses
# to start a program without one. Go signs its own programs (ad hoc); yt-dlp and Deno are signed by
# their makers.
macho() {
	python3 - "$1" "$2" <<'PY'
import struct, sys
path, want = sys.argv[1], sys.argv[2]
CPU = {0x01000007: "x86_64", 0x0100000C: "arm64"}
LC_CODE_SIGNATURE = 0x1D
data = open(path, "rb").read()

def slice_info(off):
    magic = struct.unpack_from("<I", data, off)[0]
    if magic != 0xFEEDFACF:
        sys.exit(f"{path}: not a 64-bit macOS program")
    cpu, _, _, ncmds = struct.unpack_from("<iiII", data, off + 4)
    signed, p = False, off + 32
    for _ in range(ncmds):
        cmd, size = struct.unpack_from("<II", data, p)
        signed |= cmd == LC_CODE_SIGNATURE
        p += size
    return CPU.get(cpu & 0xFFFFFFFF, hex(cpu)), signed

slices = {}
if struct.unpack_from(">I", data, 0)[0] == 0xCAFEBABE:  # universal: one slice per processor
    for i in range(struct.unpack_from(">I", data, 4)[0]):
        _, _, off, _, _ = struct.unpack_from(">iiIII", data, 8 + i * 20)
        arch, signed = slice_info(off)
        slices[arch] = signed
else:
    arch, signed = slice_info(0)
    slices[arch] = signed

name = path.split("/")[-1]
for arch in want.split(","):
    if arch not in slices:
        sys.exit(f"{name}: has {', '.join(slices)}, not {arch}")
    if arch == "arm64" and not slices[arch]:
        sys.exit(f"{name}: no code signature; Apple silicon will not run it")
parts = [a + (" signed" if s else "") for a, s in slices.items()]
print("macOS program ok: %s (%s)" % (name, ", ".join(parts)))
PY
}

# join_macho OUT IN...: join single-processor macOS programs into one universal program. This is
# the layout Apple's lipo writes, and yt-dlp's own universal program has: a header listing each
# version, then the versions in order (Intel first), each starting on a 16 KB boundary and copied
# byte for byte — so each keeps its own code signature.
join_macho() {
	python3 - "$@" <<'PY'
import struct, sys
out, inputs = sys.argv[1], sys.argv[2:]
ALIGN = 14  # 2^14 = 16 KB, the page size of Apple silicon
slices = []
for path in inputs:
    data = open(path, "rb").read()
    magic, cpu, sub = struct.unpack_from("<III", data, 0)
    if magic != 0xFEEDFACF:
        sys.exit(f"{path}: not a 64-bit, single-processor macOS program")
    slices.append((cpu, sub & 0x00FFFFFF, data))  # the table keeps no capability bits
slices.sort(key=lambda s: s[0] != 0x01000007)  # Intel first, as lipo does
if len({s[0] for s in slices}) != len(slices):
    sys.exit("two versions for the same processor")

offset, table = 1 << ALIGN, []
for cpu, sub, data in slices:
    table.append((cpu, sub, offset, len(data)))
    offset = (offset + len(data) + (1 << ALIGN) - 1) // (1 << ALIGN) * (1 << ALIGN)
with open(out, "wb") as f:
    f.write(struct.pack(">II", 0xCAFEBABE, len(slices)))
    for cpu, sub, off, size in table:
        f.write(struct.pack(">IIIII", cpu, sub, off, size, ALIGN))
    for (cpu, sub, off, size), (_, _, data) in zip(table, slices):
        f.seek(off)
        f.write(data)
PY
}

# deno_for TRIPLE: fetch and check Deno for one processor; print the zip's path in the cache.
deno_for() {
	local zip=deno-$1.zip
	fetch "$DENO/$zip" "deno-$DENO_VERSION-$zip" >&2
	fetch "$DENO/$zip.sha256sum" "deno-$DENO_VERSION-$zip.sums" >&2
	verify "$CACHE/deno-$DENO_VERSION-$zip" "$zip" "$CACHE/deno-$DENO_VERSION-$zip.sums" >&2
	echo "$CACHE/deno-$DENO_VERSION-$zip"
}

# unzip_one ZIP NAME DIR: take one file out of a zip.
unzip_one() {
	python3 -c 'import sys, zipfile; zipfile.ZipFile(sys.argv[1]).extract(sys.argv[2], sys.argv[3])' "$1" "$2" "$3"
}

# go_build GOOS GOARCH OUT
go_build() {
	GOOS=$1 GOARCH=$2 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$3" .
}

# sha256 FILE: print FILE's SHA-256 in lowercase hex.
sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# add_build KIND FILE: remember one zip for the manifest.
builds='{}'
add_build() {
	builds=$(python3 -c '
import json, sys
builds = json.loads(sys.argv[1])
builds[sys.argv[2]] = {"file": sys.argv[3], "sha256": sys.argv[4]}
print(json.dumps(builds))
' "$builds" "$1" "$2" "$3")
}

# zipdir DIR ZIP: pack DIR's files at the top of ZIP, with executable marks.
zipdir() {
	python3 - "$1" "$2" <<'PY'
import os, sys, zipfile
root, target = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(target, "w", zipfile.ZIP_DEFLATED) as z:
    for dirpath, _, files in os.walk(root):
        for f in sorted(files):
            full = os.path.join(dirpath, f)
            z.write(full, os.path.relpath(full, root))
PY
}

# build PLATFORM
build() {
	local platform=$1 goos exe="" ytdlp_asset archs="" tmp dir zip
	case $platform in
	windows-amd64) goos=windows exe=.exe ytdlp_asset=yt-dlp.exe ;;
	windows-arm64) goos=windows exe=.exe ytdlp_asset=yt-dlp_arm64.exe ;;
	darwin-universal) goos=darwin ytdlp_asset=yt-dlp_macos archs=arm64,x86_64 ;;
	*)
		echo "unknown platform $platform; known: ${ALL_PLATFORMS[*]}" >&2
		exit 1
		;;
	esac
	echo "== $platform"

	fetch "$YTDLP/$ytdlp_asset" "yt-dlp-$YTDLP_VERSION-$ytdlp_asset"
	verify "$CACHE/yt-dlp-$YTDLP_VERSION-$ytdlp_asset" "$ytdlp_asset" "$CACHE/yt-dlp-$YTDLP_VERSION.sums"

	dir=build/$platform
	rm -rf "$dir"
	mkdir -p "$dir/licenses"
	tmp=$(mktemp -d)
	case $platform in
	windows-amd64)
		go_build windows amd64 "$dir/source-type.exe"
		zip=$(deno_for x86_64-pc-windows-msvc)
		unzip_one "$zip" deno.exe "$dir"
		;;
	windows-arm64)
		go_build windows arm64 "$dir/source-type.exe"
		zip=$(deno_for aarch64-pc-windows-msvc)
		unzip_one "$zip" deno.exe "$dir"
		;;
	darwin-universal)
		go_build darwin arm64 "$tmp/source-type-arm64"
		go_build darwin amd64 "$tmp/source-type-x86_64"
		join_macho "$dir/source-type" "$tmp/source-type-x86_64" "$tmp/source-type-arm64"
		mkdir -p "$tmp/arm64" "$tmp/x86_64"
		zip=$(deno_for aarch64-apple-darwin)
		unzip_one "$zip" deno "$tmp/arm64"
		zip=$(deno_for x86_64-apple-darwin)
		unzip_one "$zip" deno "$tmp/x86_64"
		join_macho "$dir/deno" "$tmp/x86_64/deno" "$tmp/arm64/deno"
		;;
	esac
	rm -rf "$tmp"
	cp "$CACHE/yt-dlp-$YTDLP_VERSION-$ytdlp_asset" "$dir/yt-dlp$exe"
	chmod 755 "$dir/source-type$exe" "$dir/yt-dlp$exe" "$dir/deno$exe"
	cp README.md LICENSE "$dir/"
	cp "$CACHE/yt-dlp-$YTDLP_VERSION.LICENSE" "$dir/licenses/yt-dlp-LICENSE.txt"
	cp "$CACHE/deno-$DENO_VERSION.LICENSE.md" "$dir/licenses/deno-LICENSE.md"

	if [ "$goos" = darwin ]; then
		macho "$dir/source-type" "$archs"
		macho "$dir/yt-dlp" "$archs"
		macho "$dir/deno" "$archs"
		if [ -n "${MACOS_SIGNING_IDENTITY:-}" ] && command -v codesign >/dev/null; then
			codesign --force --options runtime --timestamp --sign "$MACOS_SIGNING_IDENTITY" "$dir/source-type"
		fi
	fi

	zip_name="freedom-youtube_${VERSION}_${platform//-/_}.zip"
	rm -f "dist/$zip_name"
	zipdir "$dir" "dist/$zip_name"
	add_build "$platform" "$zip_name" "$(sha256 "dist/$zip_name")"
	echo "built $dir"
	echo "packed dist/$zip_name ($(du -h "dist/$zip_name" | cut -f1))"
}

platforms=("$@")
[ ${#platforms[@]} -gt 0 ] || platforms=("${ALL_PLATFORMS[@]}")

mkdir -p "$CACHE" dist
echo "== test"
go vet ./...
go test ./...

echo "== shared downloads"
fetch "$YTDLP/SHA2-256SUMS" "yt-dlp-$YTDLP_VERSION.sums"
fetch "https://raw.githubusercontent.com/yt-dlp/yt-dlp/$YTDLP_VERSION/LICENSE" "yt-dlp-$YTDLP_VERSION.LICENSE"
fetch "https://raw.githubusercontent.com/denoland/deno/v$DENO_VERSION/LICENSE.md" "deno-$DENO_VERSION.LICENSE.md"

rm -rf build
for p in "${platforms[@]}"; do
	build "$p"
done

python3 - "dist/orbuzo-source-plugin.json" "$builds" "$VERSION" <<'PY'
import json, sys
path, builds, version = sys.argv[1], json.loads(sys.argv[2]), sys.argv[3]
manifest = {
    "schema": 1,
    "id": "freedom.youtube",
    "name": "YouTube",
    "version": version,
    "protocol": "1.0",
    "description": "Browse a YouTube channel — its videos, Shorts, shows and playlists — or a single playlist or video.",
    "builds": builds,
}
with open(path, "w") as f:
    json.dump(manifest, f, indent=2, ensure_ascii=False)
    f.write("\n")
PY
echo "== done"
ls -l dist
