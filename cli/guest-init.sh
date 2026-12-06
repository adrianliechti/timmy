#!/bin/sh
# PID 1 after the stock initramfs mounts the guest image and the persistent data disk.
# The job, context and tools come from read-only devices. The guest can write
# only to the cache disk and the temporary result disk.
set -eu
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
bb=/run/kw-lower/bin/busybox
finish() {
    status=$?
    trap - EXIT
    cd /
    umount /run/timmy-context 2>/dev/null || true
    umount /run/timmy-result 2>/dev/null || true
    if [ -f /run/kw-lower/timmy-worker ]; then rm -rf /data/timmy/staging; fi
    sync
    if [ "$status" = 0 ]; then exec "$bb" poweroff -f; fi
    echo "Roomette guest failed (exit $status)" >&2
    exec "$bb" halt -f
}
trap finish EXIT
/usr/lib/kw/rc
/bin/sh /run/kw-lower/timmy-job
