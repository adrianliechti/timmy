#!/bin/sh
# Start the node image as the guest's init. Its containerd and kubelet own
# this guest's mount tree, network and cgroups.
set -eu
/usr/lib/kw/rc
# The node's systemd sets up its own binfmt_misc automount.
if mountpoint -q /proc/sys/fs/binfmt_misc; then umount /proc/sys/fs/binfmt_misc; fi
mount --bind /data/container/rootfs /mnt
mkdir -p /mnt/etc /mnt/oldroot /mnt/run
rm -f /mnt/etc/resolv.conf
cp /etc/resolv.conf /mnt/etc/resolv.conf
for fs in dev proc sys run; do mount --move "/$fs" "/mnt/$fs"; done
cd /mnt
pivot_root . oldroot
exec /bin/bash /run/kw-lower/timmy-node-init
