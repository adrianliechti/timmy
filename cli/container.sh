# The data disk is an overlay of the image's disk, which has the image's
# files in container/rootfs.
mountpoint -q /data
[ -d /data/container/rootfs ] || { echo "The image's disk has no root file system" >&2; exit 1; }
mkdir -p /run/timmy-runtime
cd /data/container
cp /run/kw-lower/timmy-spec config.json
if [ -e /proc/self/fd/7 ]; then
    # The container has its own devpts mount. Its stdin identifies the slave.
    (
        while [ ! -s /run/timmy-runtime/pid ]; do sleep 0.05; done
        pid=$(cat /run/timmy-runtime/pid)
        while read -r rows cols <&7; do
            stty rows "$rows" cols "$cols" <"/proc/$pid/fd/0" || break
        done
    ) 3>&- 4>&- 5>&- 6>&- &
    resize_pid=$!
fi
# Tell the host when the container's process exists. From then on the host
# may ask for a signal to be sent to it.
(
    while [ ! -s /run/timmy-runtime/pid ]; do sleep 0.05; done
    pid=$(cat /run/timmy-runtime/pid)
    printf 'START\n' >&5
    while read -r request signal <&5; do
        if [ "$request" = STOP ]; then kill -s "$signal" "$pid" 2>/dev/null || kill "$pid" 2>/dev/null || true; fi
    done
) 3>&- 4>&- 6>&- 7>&- &
control_pid=$!
status=0
crun --root /run/timmy-runtime/state --cgroup-manager=disabled run --pid-file /run/timmy-runtime/pid --bundle /data/container timmy <&6 >&3 2>&4 3>&- 4>&- 5>&- 6>&- 7>&- || status=$?
for pid in "${resize_pid:-}" "$control_pid"; do
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
done
exec 3>&- 4>&- 6>&- 7>&-
printf 'EXIT %d\n' "$status" >&5
# A stop request that came too late for the container may precede the reply.
while read -r reply _ <&5; do
    if [ "$reply" = OK ]; then break; fi
done
[ "$reply" = OK ]
