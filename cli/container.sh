mountpoint -q /data
mkdir -p /data/container /run/timmy-runtime
cd /data/container
# A container of the daemon keeps its disk from one run to the next, and
# with it the files that it changed.
if [ ! -e .timmy-rootfs ]; then
    rm -rf rootfs
    mkdir rootfs
    tar --numeric-owner -xf /dev/vdc -C rootfs
    : >.timmy-rootfs
fi
# Archives that the host gives the container's files, each with its directory.
if [ -f /run/kw-lower/timmy-copies ]; then
    while read -r archive dir; do
        mkdir -p "rootfs$dir"
        tar --numeric-owner -xf "/run/timmy-copies/$archive" -C "rootfs$dir"
    done </run/kw-lower/timmy-copies
fi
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
# may ask for a signal to be sent to it, or for another process to run, with
# streams of its own.
(
    while [ ! -s /run/timmy-runtime/pid ]; do sleep 0.05; done
    pid=$(cat /run/timmy-runtime/pid)
    printf 'START\n' >&5
    while read -r request argument streams <&5; do
        case $request in
        STOP) kill -s "$argument" "$pid" 2>/dev/null || kill "$pid" 2>/dev/null || true ;;
        EXEC) TIMMY_PID=$pid kwbox vsock open $streams -- /bin/bash /run/kw-lower/timmy-exec "$argument" 5>&- & ;;
        esac
    done
) 3>&- 4>&- 6>&- 7>&- &
control_pid=$!
status=0
if [ -e /proc/self/fd/7 ]; then
    crun --root /run/timmy-runtime/state --cgroup-manager=disabled run --pid-file /run/timmy-runtime/pid --bundle /data/container timmy <&6 >&3 2>&4 3>&- 4>&- 5>&- 6>&- 7>&- || status=$?
else
    # A program may open /dev/stdout or /dev/stderr again, as nginx does
    # for its logs, which works for a pipe but not for a stream of the host.
    # The container's streams are pipes.
    pipes=/run/timmy-runtime/pipes
    mkdir -p "$pipes"
    mkfifo "$pipes/in" "$pipes/out" "$pipes/err"
    # dd passes on each piece of the input as it comes, where cat waits
    # for the next one.
    dd bs=65536 <&6 >"$pipes/in" 2>/dev/null 3>&- 4>&- 5>&- 7>&- &
    input_pid=$!
    cat <"$pipes/out" >&3 4>&- 5>&- 6>&- 7>&- &
    output_pid=$!
    cat <"$pipes/err" >&4 3>&- 5>&- 6>&- 7>&- &
    errors_pid=$!
    crun --root /run/timmy-runtime/state --cgroup-manager=disabled run --pid-file /run/timmy-runtime/pid --bundle /data/container timmy <"$pipes/in" >"$pipes/out" 2>"$pipes/err" 3>&- 4>&- 5>&- 6>&- 7>&- || status=$?
    # The output is all there once the processes of the container, which
    # end with it, have closed the pipes.
    wait "$output_pid" "$errors_pid" 2>/dev/null || true
    kill "$input_pid" 2>/dev/null || true
fi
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
