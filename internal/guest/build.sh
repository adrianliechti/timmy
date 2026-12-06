#!/bin/sh
# Builds guest.erofs with Docker from the Dockerfile beside this script,
# compresses it to cli/assets/guest.erofs.zst with Roomette's zdisk, the form
# that timmy embeds, and records the SHA-256 of that in
# cli/assets/guest.erofs.zst.sha256. Run it from anywhere; its arguments go
# to docker buildx build, such as --no-cache. Docker must run arm64 Linux
# programs: natively on Apple silicon and ARM64 Linux, through its emulation
# elsewhere. zstd -d gives the image back.
#
# The frames of 1 MiB make the compressed image 3 percent smaller than
# zdisk's 256 KiB, and a guest starts no slower from it.
set -eu
umask 022
cd "$(dirname -- "$0")"
assets=$(cd ../../cli/assets && pwd)

out=$(mktemp -d)
trap 'rm -rf -- "$out"' EXIT
docker buildx build --target image --output "type=local,dest=$out" "$@" .
go run github.com/adrianliechti/roomette/cmd/zdisk -frame 1024 "$out/guest.erofs" "$assets/guest.erofs.zst"

cd "$assets"
if command -v sha256sum >/dev/null; then sha256sum guest.erofs.zst; else shasum -a 256 guest.erofs.zst; fi >guest.erofs.zst.sha256
cat guest.erofs.zst.sha256
