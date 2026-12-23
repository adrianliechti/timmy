# Serves the files of a container that does not run to the host: they are
# in container/rootfs of the data disk, an overlay of the image's disk with
# the container's delta. The host asks on 5 for shell commands to run, as
# exec.sh runs them beside a container's process, until it closes 5.
set -eu
mountpoint -q /data
root=/data/container/rootfs
[ -d "$root" ] || { echo "The image's disk has no root file system" >&2; exit 1; }
. /run/kw-lower/timmy-path
mount_volume() {
    local source=$1 target=$2 resolved dest
    container_path "$root" "$target" && [ -n "$resolved" ] || { echo "Invalid mount target $target" >&2; return 1; }
    dest="$root/$resolved"
    if [ -d "$source" ]; then
        mkdir -p "$dest"
    elif [ ! -e "$dest" ]; then
        mkdir -p "${dest%/*}"
        touch "$dest"
    fi
    # The share itself is read-only when the container's mount is.
    mount -o bind "$source" "$dest"
}
. /run/kw-lower/timmy-mounts
printf 'START\n' >&5
while read -r request argument streams <&5; do
    case $request in
    EXEC) TIMMY_ROOT=$root kwbox vsock open $streams -- /bin/bash /run/kw-lower/timmy-exec "$argument" 5>&- & ;;
    esac
done
wait
