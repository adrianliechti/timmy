# Runs inside the Roomette VM, once for each image: unpacks the image's file
# system onto the disk that its containers start from. /dev/vdc is that
# disk, a data disk that is not mounted yet, and file descriptor 3 a stream
# from the host of the image's files as a tar archive. The disk is left
# unmounted, so that a container's guest mounts it without replaying its
# journal.
set -eu
umask 022
mkdir -p /run/timmy-image
mount -t ext4 -o noatime /dev/vdc /run/timmy-image
kwbox growfs /dev/vdc /run/timmy-image >&2
mkdir -p /run/timmy-image/container/rootfs
tar --numeric-owner --xattrs --xattrs-include='*' -xf - -C /run/timmy-image/container/rootfs <&3
exec 3<&-
umount /run/timmy-image
