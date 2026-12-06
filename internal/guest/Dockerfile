# syntax=docker/dockerfile:1
# check=skip=FromPlatformFlagConstDisallowed
# timmy's guest image: guest.erofs, the read-only root that Roomette mounts
# for builds and runs. build.sh runs this build with Docker, compresses the
# image and writes it and its checksum to cli/assets.
#
# The root is the official Alpine image with the packages below, and the
# release binaries of BuildKit and crun. Debian from snapshot.debian.org
# strips the binaries and makes the image. Everything is pinned and no file
# is newer than SOURCE_DATE_EPOCH, so a rebuild makes the same image. Alpine keeps only the latest
# version of a package: once one of these is updated, the build fails until
# APK_PACKAGES names the new versions.

ARG ALPINE_IMAGE=alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
ARG DEBIAN_SNAPSHOT=20261130T000000Z

# The guest scripts are bash's, and GNU tar unpacks image file systems. run
# --init mounts the static tini into the container, where it runs with
# whatever libraries the image has or lacks. curl was the credential
# helper's, which talks to the host through kwbox now: it and the libraries
# that only it needs can go when the image is next built. The rest is what
# the others need.
ARG APK_PACKAGES="bash=5.3.9-r1 curl=8.23.0-r0 tar=1.35-r5 tini-static=0.19.0-r3 \
    acl-libs=2.3.2-r1 brotli-libs=1.2.1-r0 c-ares=1.34.9-r0 libcurl=8.23.0-r0 \
    libidn2=2.3.8-r0 libncursesw=6.6_p20260516-r0 libpsl=0.21.5-r3 libunistring=1.4.2-r0 \
    ncurses-terminfo-base=6.6_p20260516-r0 nghttp2-libs=1.70.0-r0 readline=8.3.3-r1 zstd-libs=1.6.0-r1"

# 2026-01-01, the time of every file of the image.
ARG SOURCE_DATE_EPOCH=1767225600

FROM --platform=linux/arm64 ${DEBIAN_IMAGE} AS tools
ARG DEBIAN_SNAPSHOT
RUN sed -i -e "s|http://deb.debian.org/debian-security|http://snapshot.debian.org/archive/debian-security/$DEBIAN_SNAPSHOT|" \
        -e "s|http://deb.debian.org/debian|http://snapshot.debian.org/archive/debian/$DEBIAN_SNAPSHOT|" /etc/apt/sources.list.d/debian.sources && \
    apt-get -o Acquire::Check-Valid-Until=false -o Acquire::Retries=5 update && \
    apt-get -o Acquire::Check-Valid-Until=false -o Acquire::Retries=5 -y install --no-install-recommends binutils erofs-utils

# The release binaries are static. Symbols and debug information are a third
# of their size and of no use in the guest. A new release needs its version
# in the URL and its checksum.
FROM tools AS binaries
ADD --checksum=sha256:9e8f46bf309ec0ab262967be5538a4dbe06be756a82621f98253933bac5dcf92 \
    https://github.com/moby/buildkit/releases/download/v0.32.2/buildkit-v0.32.2.linux-arm64.tar.gz /tmp/buildkit.tgz
ADD --checksum=sha256:2fd023c8a110edd31a2eb2617a3d7633d2615364938250c89cb13fffd9f0ed38 --chmod=755 \
    https://github.com/containers/crun/releases/download/1.31/crun-1.31-linux-arm64-disable-systemd /out/crun
RUN tar -xzf /tmp/buildkit.tgz -C /out --strip-components=1 bin/buildkitd bin/buildctl && \
    strip --strip-all /out/buildkitd /out/buildctl

FROM --platform=linux/arm64 ${ALPINE_IMAGE} AS rootfs
ARG APK_PACKAGES
# apk's log holds the time of the build.
RUN apk add --no-cache $APK_PACKAGES && rm /var/log/apk.log
COPY --from=binaries /out/ /usr/local/bin/
# The kernel's /init mounts the disk labelled kwroot. It keeps changes to
# the root on the data disk under the name in kw-distro, and notes there
# when kw-image changes.
RUN echo loop >/usr/lib/kw-distro && \
    echo alpine-3.24.4-buildkit-0.32.2-crun-1.31-tini >/usr/lib/kw-image

# mkfs.erofs reads the root in place, with its owners and modes. The image
# is not compressed: the guest's kernel reads it as it is, and timmy keeps
# it compressed on the host. One worker, the fixed time and the fixed UUID
# make the image depend on its files alone.
FROM tools AS erofs
ARG SOURCE_DATE_EPOCH
RUN --mount=type=bind,from=rootfs,target=/rootfs \
    mkfs.erofs --quiet --workers=1 -L kwroot \
        -T"$SOURCE_DATE_EPOCH" -U6c6f6f70-646f-636b-6572-677565737400 /guest.erofs /rootfs && \
    fsck.erofs /guest.erofs

FROM scratch AS image
COPY --from=erofs /guest.erofs /
