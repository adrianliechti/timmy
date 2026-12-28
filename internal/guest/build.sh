#!/bin/sh
# Builds guest.erofs for arm64 and amd64 with Docker from the Dockerfile beside
# this script, compresses each to cli/assets/guest-ARCH.erofs.zst with
# Roomette's zdisk, the form that timmy embeds, and records the SHA-256 of that
# in cli/assets/guest-ARCH.erofs.zst.sha256. Run it from anywhere; its
# arguments go to docker buildx build, such as --no-cache, and ARCHS="amd64"
# builds one alone. Docker must run Linux programs of both processors, one of
# them through its emulation. zstd -d gives an image back.
#
# The frames of 1 MiB make the compressed image 3 percent smaller than
# zdisk's 256 KiB, and a guest starts no slower from it.
set -eu
umask 022
cd "$(dirname -- "$0")"
assets=$(cd ../../cli/assets && pwd)

out=$(mktemp -d)
trap 'rm -rf -- "$out"' EXIT
for arch in ${ARCHS:-arm64 amd64}; do
    image=guest-$arch.erofs.zst
    docker buildx build --platform "linux/$arch" --target image --output "type=local,dest=$out/$arch" "$@" .
    go run github.com/adrianliechti/roomette/cmd/zdisk -frame 1024 "$out/$arch/guest.erofs" "$assets/$image"
    (
        cd "$assets"
        if command -v sha256sum >/dev/null; then sha256sum "$image"; else shasum -a 256 "$image"; fi >"$image.sha256"
        cat "$image.sha256"
    )
done
