#!/bin/sh
# Runs inside the Roomette VM. Only /data persists.
set -eu
umask 022
mountpoint -q /data || { echo "Roomette data disk is not mounted" >&2; exit 1; }
base=/data/timmy
# The disk outlives the tool's earlier name. Keep the cache made under it.
if [ -d /data/loop-docker ] && [ ! -e "$base" ]; then
    mv /data/loop-docker "$base"
fi
# BuildKit and crun are part of the guest image. Earlier versions installed
# them on this disk.
rm -rf "$base/tools"

# With serve, the guest serves BuildKit to the host, for the builds of
# timmy daemon, instead of running one build.
serve=
if [ "${1:-}" = serve ]; then
    serve=1
else
    stage_dir=$base/staging
    rm -rf "$stage_dir"
    mkdir -p "$stage_dir/context" "$stage_dir/result" /run/timmy-context /run/timmy-result /run/timmy-dockerfile
    tar -xf /dev/vdc -C "$stage_dir/context"
    mount --bind "$stage_dir/context" /run/timmy-context
    mount -o remount,bind,ro /run/timmy-context
    mount --bind "$stage_dir/result" /run/timmy-result
    if [ -f /run/kw-lower/timmy-Dockerfile ]; then
        cp /run/kw-lower/timmy-Dockerfile /run/timmy-dockerfile/Dockerfile
    fi
    if [ -f /run/kw-lower/timmy-ignore ]; then
        cp /run/kw-lower/timmy-ignore /run/timmy-dockerfile/Dockerfile.dockerignore
    fi
fi
export BUILDKIT_HOST=unix:///run/timmy-buildkit.sock

# The guest kernel has no device-cgroup BPF. crun can execute a build
# container with its mount/PID namespaces while leaving cgroups to the VM.
#
# BuildKit's seccomp profile names the architectures of the machine that it
# was built for, arm64's, and the kernel kills a process whose system calls
# come from another. Roomette runs amd64 programs as x86-64 tasks. Allow them
# the same calls by name, and the two that only x86-64 has, as BuildKit's
# profile does on an amd64 machine.
cat >/run/timmy-crun <<'CRUN'
#!/bin/sh
bundle=
for arg; do
    case $bundle in
    next) bundle=$arg ;;
    '') case $arg in --bundle | -b) bundle=next ;; --bundle=*) bundle=${arg#--bundle=} ;; esac ;;
    esac
done
config=$bundle/config.json
if [ -f "$config" ] && grep -q '"SCMP_ARCH_AARCH64"' "$config" && ! grep -q '"SCMP_ARCH_X86_64"' "$config"; then
    sed -i -e 's/"SCMP_ARCH_AARCH64"/"SCMP_ARCH_AARCH64","SCMP_ARCH_X86_64"/' \
        -e 's/"syscalls":\[/"syscalls":[{"names":["arch_prctl","modify_ldt"],"action":"SCMP_ACT_ALLOW"},/' "$config"
fi
exec crun --cgroup-manager=disabled "$@"
CRUN
chmod 755 /run/timmy-crun
cat >/run/timmy-buildkit.toml <<TOML
[worker.oci]
  max-parallelism = ${TIMMY_CPUS:-1}
TOML
buildkitd --config /run/timmy-buildkit.toml --root "$base/cache" --addr "$BUILDKIT_HOST" \
    --containerd-worker=false --oci-worker=true --oci-worker-net=host \
    --oci-worker-snapshotter=overlayfs --oci-worker-binary=/run/timmy-crun \
    $(for platform in ${TIMMY_PLATFORMS:-linux/arm64 linux/amd64}; do printf ' --oci-worker-platform %s' "$platform"; done) >/run/timmy-buildkit.log 2>&1 &
pid=$!
cleanup() {
    kill "$pid" 2>/dev/null || true
    wait "$pid" || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
# Socket creation precedes gRPC readiness, especially on a cold emulated
# worker. Retry the inexpensive RPC while the daemon is still alive.
ready=
deadline=$(( $(date +%s) + 180 ))
while [ "$(date +%s)" -lt "$deadline" ]; do
    if ! kill -0 "$pid" 2>/dev/null; then break; fi
    if [ -S /run/timmy-buildkit.sock ] && buildctl --timeout 30 debug workers >/run/timmy-workers.log 2>&1; then
        ready=1
        break
    fi
    sleep 1
done
if [ -z "$ready" ]; then
    cat /run/timmy-buildkit.log /run/timmy-workers.log >&2
    exit 1
fi
cat /run/timmy-workers.log >&2
if [ -n "$serve" ]; then
    # Each stream that the host opens to port 5000 is a connection to
    # BuildKit. The guest serves until the host closes the stream of its
    # port in timmy-serve.
    kwbox vsock listen -d 5000 -- buildctl dial-stdio
    . /run/kw-lower/timmy-serve
    kwbox vsock open 0="$port" -- cat >/dev/null
    exit 0
fi
# Only buildctl uses this helper. Its config and the per-boot token live
# outside the build context, image layers and persistent worker cache. The
# host answers on a stream: the token and the registry go out, a line each,
# and "ok" comes back before the credentials.
authdir=$(mktemp -d /run/timmy-auth.XXXXXX)
printf '%s\n' '{"credsStore":"timmy-host"}' >"$authdir/config.json"
cat >"$authdir/docker-credential-timmy-host" <<'HELPER'
#!/bin/sh
[ "$1" = get ] || exit 1
. /run/kw-lower/timmy-auth
exec kwbox vsock open 3="$port" -- /bin/sh -c '
. /run/kw-lower/timmy-auth
{ printf "%s\n" "$token"; cat; echo; } >&3
IFS= read -r status <&3
[ "$status" = ok ] || { echo "$status" >&2; exit 1; }
exec cat <&3'
HELPER
chmod 700 "$authdir/docker-credential-timmy-host"
DOCKER_CONFIG="$authdir" PATH="$authdir:$PATH" buildctl "$@"
tar -cf /dev/vdd -C /run/timmy-result .
