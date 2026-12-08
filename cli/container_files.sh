# Serves the files of a container that does not run to the host: they are
# in container/rootfs of the data disk, an overlay of the image's disk with
# the container's delta. The host asks on 5 for shell commands to run, as
# exec.sh runs them beside a container's process, until it closes 5.
mountpoint -q /data
[ -d /data/container/rootfs ] || { echo "The image's disk has no root file system" >&2; exit 1; }
printf 'START\n' >&5
while read -r request argument streams <&5; do
    case $request in
    EXEC) TIMMY_ROOT=/data/container/rootfs kwbox vsock open $streams -- /bin/bash /run/kw-lower/timmy-exec "$argument" 5>&- & ;;
    esac
done
wait
