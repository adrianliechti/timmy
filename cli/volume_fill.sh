# fill_volume ROOT TARGET FD gives an empty named volume the files that the
# image at ROOT has at TARGET, as Docker does when it mounts one. It sends
# them to the host on the stream FD, which copies them into the volume, and
# waits until the host has. TARGET goes through the symbolic links of the
# image as it would in the container. Nothing comes from a path that is not
# a directory, or from the whole file system, and devices and other special
# files are left out.
fill_volume() {
    local root=$1 target=$2 fd=$3 resolved reply
    if ! container_path "$root" "$target"; then
        echo "ERROR too many symbolic links in $target" >&"$fd"
        return 1
    fi
    if [ -n "$resolved" ] && [ -d "$root/$resolved" ]; then
        echo DIR >&"$fd"
        # Records of one block: the archive ends where the host stops reading.
        (cd "$root/$resolved" && find . \( -type d -o -type f -o -type l \) -print0 |
            tar --null --no-recursion --numeric-owner -b 1 -T - -cf -) >&"$fd"
    else
        echo NONE >&"$fd"
    fi
    read -r reply <&"$fd" || true
    [ "$reply" = OK ]
}
