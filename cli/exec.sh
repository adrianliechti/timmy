# Runs a process for the host while a container runs: one in the container,
# as crun exec does, or a shell command of the guest's own, which finds the
# container's process as $TIMMY_PID and its files at $TIMMY_ROOT. A guest
# that has the files of a container that does not run runs only the latter,
# without $TIMMY_PID. Its output goes to the host on 3 and 4, its input
# comes on 6 and the sizes of its terminal on 7. The host says what to run
# in a line on 5, may ask there for a signal to be sent to it, and gets EXIT
# and the status back.
set -u
dir=/run/timmy-exec
mkdir -p "$dir"
id=$1
pidfile=$dir/$id.pid
IFS= read -r request <&5 || exit 1
case $request in
'{'*)
    printf '%s\n' "$request" >"$dir/$id.json"
    set -- crun --root /run/timmy-runtime/state exec --process "$dir/$id.json" --pid-file "$pidfile" timmy
    ;;
'GUEST '*)
    printf '%s\n' "${request#GUEST }" >"$dir/$id.sh"
    set -- /bin/bash -c 'echo $$ >"$0" && exec /bin/bash "$1"' "$pidfile" "$dir/$id.sh"
    ;;
*) exit 1 ;;
esac
(
    while [ ! -s "$pidfile" ]; do sleep 0.05; done
    pid=$(cat "$pidfile")
    while read -r request signal <&5; do
        if [ "$request" = KILL ]; then kill -s "$signal" "$pid" 2>/dev/null || true; fi
    done
) 3>&- 4>&- 6>&- 7>&- &
control_pid=$!
(
    while [ ! -s "$pidfile" ]; do sleep 0.05; done
    pid=$(cat "$pidfile")
    while read -r rows cols <&7; do
        stty rows "$rows" cols "$cols" <"/proc/$pid/fd/0" || break
    done
) 3>&- 4>&- 5>&- 6>&- &
resize_pid=$!
status=0
case $request in
*'"terminal":true'*)
    "$@" <&6 >&3 2>&4 3>&- 4>&- 5>&- 6>&- 7>&- || status=$?
    ;;
*)
    # The streams of the process are pipes, which it can open again as
    # /dev/stdout, unlike streams of the host.
    mkfifo "$dir/$id.in" "$dir/$id.out" "$dir/$id.err"
    # dd passes on each piece of the input as it comes, where cat waits
    # for the next one.
    dd bs=65536 <&6 >"$dir/$id.in" 2>/dev/null 3>&- 4>&- 5>&- 7>&- &
    input_pid=$!
    cat <"$dir/$id.out" >&3 4>&- 5>&- 6>&- 7>&- &
    output_pid=$!
    cat <"$dir/$id.err" >&4 3>&- 5>&- 6>&- 7>&- &
    errors_pid=$!
    "$@" <"$dir/$id.in" >"$dir/$id.out" 2>"$dir/$id.err" 3>&- 4>&- 5>&- 6>&- 7>&- || status=$?
    # What the process left running may hold the pipes open: its output
    # ends a second after it.
    (sleep 1; kill "$output_pid" "$errors_pid" 2>/dev/null) 3>&- 4>&- 5>&- 6>&- 7>&- &
    timer_pid=$!
    wait "$output_pid" "$errors_pid" 2>/dev/null || true
    kill "$timer_pid" 2>/dev/null || true
    kill "$input_pid" 2>/dev/null || true
    rm -f "$dir/$id.in" "$dir/$id.out" "$dir/$id.err"
    ;;
esac
for pid in "$control_pid" "$resize_pid"; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
done
exec 3>&- 4>&- 6>&- 7>&-
rm -f "$dir/$id.json" "$dir/$id.sh" "$pidfile"
printf 'EXIT %d\n' "$status" >&5
