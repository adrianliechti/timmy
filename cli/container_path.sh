# Resolve TARGET relative to ROOT as the container would, including absolute
# links and .. at its root. Leave the relative path in resolved. The last
# components need not exist yet when creating a mount point.
container_path() {
    local root=$1 target=$2 next link hops=0
    resolved=''
    local -a parts more
    IFS=/ read -r -d '' -a parts < <(printf '%s\0' "$target")
    while [ ${#parts[@]} -gt 0 ]; do
        next=${parts[0]}
        parts=("${parts[@]:1}")
        case $next in
        '' | .) continue ;;
        ..)
            case $resolved in
            */*) resolved=${resolved%/*} ;;
            *) resolved='' ;;
            esac
            continue
            ;;
        esac
        next=${resolved:+$resolved/}$next
        if [ ! -L "$root/$next" ]; then
            resolved=$next
            continue
        fi
        hops=$((hops + 1))
        if [ "$hops" -gt 40 ]; then
            return 1
        fi
        link=$(readlink -n "$root/$next" && printf .) || return 1
        link=${link%.}
        case $link in
        /*) resolved='' ;;
        esac
        IFS=/ read -r -d '' -a more < <(printf '%s\0' "$link")
        parts=("${more[@]}" "${parts[@]}")
    done
}
