#!/bin/sh
# Stock service reached through the pre-listed S99sysmon dispatcher.
#
# `capsulad -health` exit codes:
#   0  framework API answers
#   1  no daemon / not serving
#   2  this binary predates -health (the first upgrade); trust the process

DIR=/data/capsulad
CAPSULAD=$DIR/capsulad
SOCKET=$DIR/run/hal.sock
PIDFILE=$DIR/run/capsulad.pid
FEEDER_PID=$DIR/run/watchdog.feeder
FEEDER_HANDBACK=$DIR/run/watchdog.handback
BOOTLOG=$DIR/boot.log
INITDIR=/etc/init.d
SELF=$INITDIR/S99capsulad.sh
MARKER=$DIR/boot/disabled
VENDOR_BACKUP=$DIR/vendor-init
VENDOR_STOCK=$VENDOR_BACKUP/stock
VENDOR=$VENDOR_BACKUP/S97voice-agent.sh
VENDOR_SCRIPTS="S97voice-agent.sh"

log() { echo "$(date '+%Y-%m-%dT%H:%M:%S') capsulad: $*" >>"$BOOTLOG"; }

# Keep the boot log from becoming a second unbounded log file.
if [ -f "$BOOTLOG" ] && [ "$(wc -c <"$BOOTLOG")" -gt 65536 ]; then
    : >"$BOOTLOG"
fi

# This busybox has no `pgrep -x`, so match the daemon by comm plus cmdline,
# never by name alone. The detached watchdog feeder started by this release is a
# plain /bin/sh process that only writes to an inherited descriptor, so it never
# matches on comm. A feeder left by an older release is a copy of the daemon
# (its __capsulad_watchdog_feeder subcommand), so it shares comm and has to be
# excluded by its cmdline: killing it can reset the board once the timer is
# armed. Neither feeder may be killed here; release_feeder below asks for the
# timer back instead.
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

# release_feeder asks the detached watchdog feeder left by a graceful stop to
# give /dev/watchdog back, and waits for it to exit. On this kernel an armed
# timer cannot be disarmed, so the feeder is the only thing keeping the board
# alive between the framework stopping and the next owner arming the device:
# whoever takes over from here has the remaining armed timeout (~21 s) to open
# the device and start feeding. The feeder is bounded anyway — it stops feeding
# on its own once its deployment window runs out — but waiting here makes the
# handover explicit instead of leaving the next owner to fail its open with
# EBUSY for the rest of that window.
release_feeder() {
    [ -f "$FEEDER_PID" ] || return 0
    set -- $(cat "$FEEDER_PID" 2>/dev/null)
    if [ -n "$1" ]; then
        # A pid file whose feeder is gone (or whose pid now belongs to another
        # process) survives on /data across a reboot. Nothing will ever clear
        # it, so clear it here instead of waiting on a handback.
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
        log "the watchdog feeder pid=$1 still holds the timer; it stops feeding when its window runs out"
        return 1
    fi
}

# A pre-upgrade binary cannot answer -health; a running process is the best
# available signal for that one transition, never for a normal start.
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

# Publish a backup only after the full copy succeeds; a failed copy must never
# look like a recoverable vendor script on the next boot.
preserve_vendor() {
    tmp="$2.tmp.$$"
    rm -f "$tmp" || return 1
    if ! cp -p "$1" "$tmp" 2>/dev/null || ! mv -f "$tmp" "$2"; then
        rm -f "$tmp"
        return 1
    fi
}

# The stock assistant init scripts are moved aside while the daemon owns the
# hardware, so they cannot start a second owner of the input key/watchdog in
# the same boot. Copies are kept in $VENDOR_STOCK for exact restoration.
retire_vendor() {
    mkdir -p "$VENDOR_STOCK" "$VENDOR_BACKUP" || return 1
    for script in $VENDOR_SCRIPTS; do
        [ -f "$INITDIR/$script" ] || continue
        if [ ! -f "$VENDOR_STOCK/$script" ]; then
            preserve_vendor "$INITDIR/$script" "$VENDOR_STOCK/$script" || return 1
        fi
        if [ ! -f "$VENDOR_BACKUP/$script" ]; then
            preserve_vendor "$INITDIR/$script" "$VENDOR_BACKUP/$script" || return 1
        fi
    done
    for script in $VENDOR_SCRIPTS; do
        [ -f "$INITDIR/$script" ] || continue
        rm -f "$INITDIR/$script" || return 1
        log "retired $script while the framework owns the device"
    done
    return 0
}

# restore_vendor puts the stock assistant scripts back. It prefers the pristine
# copy and falls back to the preserved chain in $VENDOR_BACKUP.
restore_vendor() {
    for script in $VENDOR_SCRIPTS; do
        source="$VENDOR_STOCK/$script"
        [ -f "$source" ] || source="$VENDOR_BACKUP/$script"
        if [ -f "$source" ]; then
            cp -p "$source" "$INITDIR/$script" 2>/dev/null || {
                log "could not restore $INITDIR/$script"
                return 1
            }
        fi
    done
}

# vendor_start restores and starts the preserved vendor assistant chain. This
# is the documented recovery path when the framework cannot become healthy. It
# releases the framework's watchdog feeder first: the vendor process owns
# /dev/watchdog again, and leaving a feeder in place would fail its open with
# EBUSY.
vendor_start() {
    release_feeder || return 1
    restore_vendor || return 1
    # Match stock rcS order: start the voice-agent hook before its supervisor.
    vendor_result=0
    if [ ! -f "$INITDIR/S97voice-agent.sh" ]; then
        log "vendor voice-agent hook is missing"
        vendor_result=1
    elif ! sh "$INITDIR/S97voice-agent.sh" start >>"$BOOTLOG" 2>&1; then
        log "vendor voice-agent hook failed"
        vendor_result=1
    fi
    if [ -f "$VENDOR_BACKUP/S99sysmon.sh" ]; then
        sh "$VENDOR_BACKUP/S99sysmon.sh" start >>"$BOOTLOG" 2>&1 || return 1
    else
        log "vendor supervisor backup is missing"
        return 1
    fi
    return "$vendor_result"
}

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

# The RK3308 routes the Bluetooth UART interrupt to CPU0, which also runs the
# daemon and the wakeword inference. Under load hci_uart reports framing errors
# and A2DP drops 100 ms chunks. Move the UART IRQ to CPU3.
pin_bluetooth_irq() {
    irq_line=$(grep serial /proc/interrupts 2>/dev/null | head -1)
    [ -n "$irq_line" ] || return 0
    irq=${irq_line%%:*}
    irq=$(echo "$irq" | tr -d ' ')
    if [ -w "/proc/irq/$irq/smp_affinity" ]; then
        echo 8 > "/proc/irq/$irq/smp_affinity" 2>/dev/null
    fi
}

start() {
    if [ -f "$MARKER" ]; then
        log "disabled by $MARKER; leaving the vendor chain in control"
        restore_vendor
        if ! running; then
            vendor_start
        fi
        return 0
    fi
    pin_bluetooth_irq
    install_cli_env
    probe
    case $? in
    0)
        retire_vendor || return 1
        return 0
        ;;
    2)
        if running; then
            retire_vendor || return 1
            return 0
        fi
        ;;
    esac
    if running; then
        log "a daemon process exists but does not answer; restarting it"
        stop
    fi
    mkdir -p "$DIR/run" "$DIR/boot"
    retire_vendor || { restore_vendor; return 1; }
    # A previous daemon may have left the armed timer with a feeder. Keep that
    # feeder feeding until the new watchdog supervisor starts and asks for the
    # handback itself: releasing it here leaves only the hardware timeout to
    # cover a cold daemon start, which can reset the board during a deployment.
    log "starting $CAPSULAD"
    CAPSULAD_DATA_DIR="$DIR" CAPSULAD_SERVICE_HOOK="$SELF" nohup "$CAPSULAD" -platform mini-rockchip-stock -data-dir "$DIR" \
        -web-addr 0.0.0.0:8443 >>"$BOOTLOG" 2>&1 &
    if wait_up; then
        log "daemon healthy"
        return 0
    fi
    log "daemon did not become healthy; falling back to the vendor assistant"
    stop
    vendor_start
    return 1
}
handback() {
    stop
    vendor_start
}


disable() {
    stop
    mkdir -p "$DIR/boot"
    : >"$MARKER"
    vendor_start
}

enable() {
    rm -f "$MARKER"
    start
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
