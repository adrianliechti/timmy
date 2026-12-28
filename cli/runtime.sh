#!/bin/sh
# BuildKit's OCI runtime in the build guest: crun, with changes to the
# containers that BuildKit asks for.
#
# The guest kernel has no device-cgroup BPF. crun can execute a build
# container with its mount/PID namespaces while leaving cgroups to the VM.
#
# BuildKit's seccomp profile names the architectures of the machine that it
# was built for, arm64's or amd64's, and the kernel kills a process whose
# system calls come from another. Roomette runs programs of both. Allow those
# of the other the same calls by name, and amd64's the two that only x86-64
# has, as BuildKit's profile does on an amd64 machine.
#
# A RUN step trusts the host's certificate authorities, such as a company's
# root for a proxy that inspects TLS, as BuildKit does when it pulls. Those
# that the image's bundle lacks go at its end, between two lines of their
# own, while the step runs, and Node.js reads them with NODE_EXTRA_CA_CERTS.
# Then they come out: the bundle gets its content and its time back, so the
# step's layer does not have it, and every file of the step that has them,
# such as a copy of the bundle, loses them.
bundle= command=
for arg; do
    case $bundle in
    next) bundle=$arg ;;
    '')
        case $arg in
        --bundle | -b) bundle=next ;;
        --bundle=*) bundle=${arg#--bundle=} ;;
        run) command=run ;;
        esac ;;
    esac
done
config=$bundle/config.json
if [ -f "$config" ] && grep -q '"SCMP_ARCH_AARCH64"' "$config" && ! grep -q '"SCMP_ARCH_X86_64"' "$config"; then
    sed -i -e 's/"SCMP_ARCH_AARCH64"/"SCMP_ARCH_AARCH64","SCMP_ARCH_X86_64"/' \
        -e 's/"syscalls":\[/"syscalls":[{"names":["arch_prctl","modify_ldt"],"action":"SCMP_ACT_ALLOW"},/' "$config"
elif [ -f "$config" ] && grep -q '"SCMP_ARCH_X86_64"' "$config" && ! grep -q '"SCMP_ARCH_AARCH64"' "$config"; then
    sed -i 's/"SCMP_ARCH_X86_64"/"SCMP_ARCH_X86_64","SCMP_ARCH_AARCH64"/' "$config"
fi
# worker.sh puts the host's certificates here, unless the build keeps them
# out of its steps.
ca=/run/timmy-ca
if [ "$command" != run ] || [ ! -f "$config" ] || [ ! -s "$ca/host.pem" ]; then
    exec crun --cgroup-manager=disabled "$@"
fi

begin='# timmy: the certificate authorities of the host, for this RUN step only'
end='# timmy: the end of the certificate authorities of the host'

# inside prints where a path of the container leads, following its links
# inside the container's root.
inside() {
    rest=${1#/} done= hops=0
    while [ -n "$rest" ]; do
        part=${rest%%/*}
        case $rest in */*) rest=${rest#*/} ;; *) rest= ;; esac
        case $part in
        '' | .) continue ;;
        ..)
            done=${done%/*}
            continue ;;
        esac
        if [ -L "$root$done/$part" ]; then
            hops=$((hops + 1))
            [ "$hops" -le 32 ] || return 1
            link=$(readlink "$root$done/$part") || return 1
            case $link in /*) done= ;; esac
            rest=${link#/}${rest:+/$rest}
        else
            done=$done/$part
        fi
    done
    printf '%s\n' "${done:-/}"
}

# strip takes the certificates out of a file.
strip() {
    awk -v begin="$begin" -v end="$end" '
        $0 == begin { skip = 1; next }
        skip && $0 == end { skip = 0; next }
        !skip
    ' "$1" >"$work/stripped" && cat "$work/stripped" >"$1"
}

root=$(sed -n 's/.*"root":{"path":"\([^"]*\)".*/\1/p' "$config")
case $root in
'') ;;
/*) ;;
*) root=$bundle/$root ;;
esac
# The bundles of the distributions, in the order that Go and BuildKit look
# for them.
file=
for path in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem \
    /etc/pki/tls/cacert.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem; do
    [ -n "$root" ] || break
    if path=$(inside "$path") && [ -f "$root$path" ] && [ ! -L "$root$path" ]; then
        size=$(wc -c <"$root$path")
        [ $size -le 10485760 ] && file=$path
        break
    fi
done
work=
if [ -n "$file" ]; then
    target=$root$file
    # What a bundle lacks depends on the bundle alone, and most steps of a
    # build have the same one.
    sum=$(md5sum <"$target")
    block=$ca/cache/${sum%% *}
    if [ ! -f "$block" ]; then
        mkdir -p "$ca/cache"
        awk -v image="$target" '
            /^-----BEGIN CERTIFICATE-----/ { der = ""; pem = $0 "\n"; in_cert = 1; next }
            /^-----END CERTIFICATE-----/ {
                in_cert = 0
                pem = pem $0 "\n"
                if (FILENAME == image) seen[der] = 1
                else if (!(der in seen)) { seen[der] = 1; printf "%s", pem }
                next
            }
            in_cert { gsub(/[ \t\r]/, ""); der = der $0; pem = pem $0 "\n" }
        ' "$target" "$ca/host.pem" >"$block.$$" && mv "$block.$$" "$block"
    fi
    if [ -s "$block" ] && work=$(mktemp -d "$ca/step.XXXXXX"); then
        if cp "$target" "$work/original" && touch -r "$target" "$work/time" && {
            cat "$work/original"
            [ -z "$(tail -c 1 "$work/original")" ] || echo
            echo "$begin"
            cat "$block"
            echo "$end"
        } >"$work/added" && cat "$work/added" >"$target"; then
            written=$(stat -c %y "$target")
            # A variable of the step's own wins. An entry of a list starts
            # after [ or a comma, where the step's command cannot have one.
            case $file in
            *[!A-Za-z0-9._/+-]*) ;;
            *) grep -qE '[[,]"NODE_EXTRA_CA_CERTS=' "$config" ||
                sed -i "s|\"env\":\[|\"env\":[\"NODE_EXTRA_CA_CERTS=$file\",|" "$config" ;;
            esac
        else
            echo "timmy: could not add the host's certificate authorities to $file" >&2
            [ ! -f "$work/time" ] || { cat "$work/original" >"$target" && touch -r "$work/time" "$target"; }
            rm -rf "$work"
            work=
        fi
    fi
fi
if [ -z "$work" ]; then
    exec crun --cgroup-manager=disabled "$@"
fi

# BuildKit sends signals for the step to its runtime. A signal ends the
# wait, and the runtime runs still, or has exited and is not waited for.
crun --cgroup-manager=disabled "$@" <&0 &
pid=$!
for signal in HUP INT QUIT TERM USR1 USR2 WINCH; do
    trap "kill -$signal $pid 2>/dev/null" "$signal"
done
while :; do
    wait "$pid"
    status=$?
    kill -0 "$pid" 2>/dev/null || break
done
trap - HUP INT QUIT TERM USR1 USR2 WINCH

if [ -f "$target" ] && [ ! -L "$target" ] && cmp -s "$target" "$work/added"; then
    # The step left the content alone. The time is the bundle's, unless the
    # step set one.
    [ "$(stat -c %y "$target")" = "$written" ] || touch -r "$target" "$work/time"
    cat "$work/original" >"$target" && touch -r "$work/time" "$target"
fi
# The step's files are in the upper directory of its root's overlay, or,
# for a root of one layer, the root.
upper=$(awk -v root="$root" '
    $5 == root {
        upper = ""
        i = 7
        while (i < NF && $i != "-") i++
        if ($(i + 1) != "overlay") next
        n = split($(i + 3), options, ",")
        for (j = 1; j <= n; j++) if (options[j] ~ /^upperdir=/) upper = substr(options[j], 10)
    }
    END { print upper }
' /proc/self/mountinfo)
[ -n "$upper" ] || upper=$root
find "$upper" -xdev -type f \( -name '*.crt' -o -name '*.pem' -o -name '*.cer' -o -name '*cert*' -o -name '*bundle*' \) \
    -exec grep -lF -e "$begin" {} + 2>/dev/null |
    while IFS= read -r path; do
        strip "$root${path#"$upper"}" ||
            echo "timmy: could not take the host's certificate authorities out of ${path#"$upper"}" >&2
    done
rm -rf "$work"
exit "$status"
