#!/bin/sh
# Stock service reached through the pre-listed S99sysmon dispatcher.
# Vendor recovery runs the exact supervisor saved before takeover.
# `capsulad -health` exit codes:
#   0  framework API answers
#   1  no daemon / not serving
#   2  this binary predates -health; trust the running process

DIR=/data/capsulad
CAPSULAD=$DIR/capsulad
SOCKET=$DIR/run/hal.sock
PIDFILE=$DIR/run/capsulad.pid
FEEDER_PID=$DIR/run/watchdog.feeder
FEEDER_HANDBACK=$DIR/run/watchdog.handback
BOOTLOG=$DIR/boot.log
SELF=/etc/init.d/S99capsulad.sh
VENDOR=$DIR/vendor-init/S99sysmon.sh
MARKER=$DIR/boot/disabled

log() { echo "$(date '+%Y-%m-%dT%H:%M:%S') capsulad: $*" >>"$BOOTLOG"; }

if [ -f "$BOOTLOG" ] && [ "$(wc -c <"$BOOTLOG")" -gt 65536 ]; then
    : >"$BOOTLOG"
fi

# This busybox has no `pgrep -x`, so match the daemon by comm plus cmdline,
# never by name alone. The detached watchdog feeder is a plain /bin/sh process
# that only writes to an inherited descriptor; a feeder left by an older release
# is a copy of the daemon (its __capsulad_watchdog_feeder subcommand) and must
# not be killed: it may own the armed timer.
is_daemon() {
    [ -n "$1" ] && [ -d "/proc/$1" ] || return 1
    [ "$(cat "/proc/$1/comm" 2>/dev/null)" = "capsulad" ] || return 1
    case "$(tr '\0' ' ' <"/proc/$1/cmdline" 2>/dev/null)" in
    *__capsulad_watchdog_feeder*) return 1 ;;
    esac
    return 0
}

daemon_pids() {
    pid=$(cat "$PIDFILE" 2>/dev/null)
    if is_daemon "$pid"; then
        echo "$pid"
        return 0
    fi
    for pid in $(pgrep capsulad 2>/dev/null); do
        is_daemon "$pid" && echo "$pid"
    done
}

running() { [ -n "$(daemon_pids)" ]; }

probe() {
    "$CAPSULAD" -health -socket "$SOCKET" >/dev/null 2>&1
    return $?
}

stop() {
    pids=$(daemon_pids)
    if [ -z "$pids" ]; then
        return 0
    fi
    for pid in $pids; do
        kill -TERM "$pid" 2>/dev/null
    done
    i=0
    while [ $i -lt 15 ]; do
        alive=""
        for pid in $pids; do
            is_daemon "$pid" && alive="$alive $pid"
        done
        [ -z "$alive" ] && return 0
        sleep 1
        i=$((i+1))
    done
    log "SIGTERM did not stop the daemon; sending SIGKILL"
    for pid in $alive; do
        kill -KILL "$pid" 2>/dev/null
    done
    sleep 1
}

# release_feeder asks a detached watchdog feeder to hand the timer back before a
# new owner opens /dev/watchdog, so the open does not fail with EBUSY.
release_feeder() {
    [ -f "$FEEDER_PID" ] || return 0
    set -- $(cat "$FEEDER_PID" 2>/dev/null)
    if [ -n "$1" ]; then
        if [ ! -d "/proc/$1" ]; then
            rm -f "$FEEDER_PID"
            return 0
        fi
        case "$(tr '\0' ' ' <"/proc/$1/cmdline" 2>/dev/null)" in
        *capsulad-watchdog-feeder* | *__capsulad_watchdog_feeder*) ;;
        *)
            rm -f "$FEEDER_PID"
            return 0
            ;;
        esac
    fi
    : >"$FEEDER_HANDBACK"
    i=0
    while [ $i -lt 5 ]; do
        [ -f "$FEEDER_PID" ] || break
        sleep 1
        i=$((i+1))
    done
    rm -f "$FEEDER_HANDBACK"
    if [ -f "$FEEDER_PID" ]; then
        log "the watchdog feeder pid=$1 still holds the timer"
        return 1
    fi
}

wait_up() {
    i=0
    while [ $i -lt 20 ]; do
        probe
        case $? in
        0) return 0 ;;
        2) running && return 0 ;;
        esac
        sleep 1
        i=$((i+1))
    done
    return 1
}

# Set up the interactive CLI environment.
install_cli_env() {
    if [ -d /etc/profile.d ]; then
        cat > /etc/profile.d/capsulad.sh <<EOF
# Capsula Mini environment (managed by capsulad boot hook)
export CAPSULAD_DATA_DIR="$DIR"
case ":\$PATH:" in
    *":$DIR:"*) ;;
    *) export PATH="$DIR:\$PATH" ;;
esac
EOF
        chmod 0644 /etc/profile.d/capsulad.sh 2>/dev/null || true
    fi
    if [ -x "$DIR/capsulad-cli" ] && [ -d /usr/bin ]; then
        if [ -L /usr/bin/capsulad-cli ] || [ ! -e /usr/bin/capsulad-cli ]; then
            ln -sfn "$DIR/capsulad-cli" /usr/bin/capsulad-cli
        fi
    fi
}

vendor_start() {
    [ -f "$VENDOR" ] || { log "vendor supervisor backup is missing"; return 1; }
    sh "$VENDOR" start >>"$BOOTLOG" 2>&1
}

vendor_stop() {
    start-stop-daemon -K -x sysmon -o 2>/dev/null || true
}

start() {
    if [ -f "$MARKER" ]; then
        log "disabled by $MARKER; leaving the vendor supervisor in control"
        vendor_start
        return 0
    fi
    mkdir -p "$DIR/run" "$DIR/boot"
    install_cli_env
    : > "$DIR/run/capsulad.service"
    probe
    case $? in
    0)
        return 0
        ;;
    2)
        running && return 0
        ;;
    esac
    if running; then
        log "a daemon process exists but does not answer; restarting it"
        stop
    fi
    mkdir -p "$DIR/run" "$DIR/boot"
    # Keep a handed-off timer with its feeder until the new watchdog supervisor
    # reclaims it; releasing here can exceed the hardware timeout while a cold
    # daemon is still starting.
    log "starting $CAPSULAD"
    CAPSULAD_DATA_DIR="$DIR" CAPSULAD_SERVICE_HOOK="$SELF" nohup "$CAPSULAD" -platform mini-amlogic-stock -data-dir "$DIR" \
        -web-addr 0.0.0.0:8443 >>"$BOOTLOG" 2>&1 &
    if wait_up; then
        log "daemon healthy"
        return 0
    fi
    log "daemon did not become healthy; leaving the stock supervisor in control"
    stop
    release_feeder || return 1
    vendor_stop
    vendor_start
    return 1
}

disable() {
    stop
    release_feeder || return 1
    mkdir -p "$DIR/boot"
    : >"$MARKER"
    vendor_stop
    vendor_start
}

enable() {
    rm -f "$MARKER"
    start
}

handback() {
    stop
    release_feeder || return 1
    vendor_stop
    vendor_start
}

case "$1" in
start) start ;;
stop) stop ;;
restart)
    stop
    start
    ;;
status) probe ;;
disable) disable ;;
enable) enable ;;
handback) handback ;;
*)
    echo "usage: $0 {start|stop|restart|status|disable|enable}"
    exit 1
    ;;
esac
