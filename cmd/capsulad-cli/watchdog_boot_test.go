package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The stock hook must not release a handed-off watchdog timer before the new
// daemon has started. release_feeder asks the feeder to exit, leaving only the
// hardware timeout; a cold daemon start after a deployment restart can exceed
// that window and reset the board. The daemon's watchdog supervisor asks for
// the handback itself, so the hook only has to launch it.
func TestBootHookKeepsFeederUntilTheDaemonStarts(t *testing.T) {
	for _, platform := range []string{"mini-rockchip-stock", "fat-rockchip-stock", "mini-amlogic-stock"} {
		t.Run(platform, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("..", "..", "deploy", platform, "S99capsulad.sh"))
			if err != nil {
				t.Fatal(err)
			}
			script := string(body)
			start := strings.Index(script, "\nstart() {")
			if start < 0 {
				t.Fatal("start() not found")
			}
			start++
			end := strings.Index(script[start:], "\n}\n")
			if end < 0 {
				t.Fatal("end of start() not found")
			}
			startFunc := script[start : start+end+2]

			dir := t.TempDir()
			events := filepath.Join(dir, "events")
			daemon := filepath.Join(dir, "capsulad")
			writeTestFile(t, dir, "capsulad", "#!/bin/sh\nprintf 'launch\\n' >> \"$EVENTS\"\nexit 0\n", 0755)
			harness := "DIR=" + dir + "\n" +
				"CAPSULAD=" + daemon + "\n" +
				"SOCKET=" + filepath.Join(dir, "hal.sock") + "\n" +
				"PIDFILE=" + filepath.Join(dir, "capsulad.pid") + "\n" +
				"FEEDER_PID=" + filepath.Join(dir, "watchdog.feeder") + "\n" +
				"FEEDER_HANDBACK=" + filepath.Join(dir, "watchdog.handback") + "\n" +
				"BOOTLOG=" + filepath.Join(dir, "boot.log") + "\n" +
				"SELF=" + filepath.Join(dir, "S99capsulad.sh") + "\n" +
				"MARKER=" + filepath.Join(dir, "disabled") + "\n" +
				"VENDOR=" + filepath.Join(dir, "vendor.sh") + "\n" +
				"VENDOR_BACKUP=" + filepath.Join(dir, "vendor-init") + "\n" +
				"VENDOR_STOCK=" + filepath.Join(dir, "vendor-init/stock") + "\n" +
				"VENDOR_SCRIPTS=S97voice-agent.sh\n" +
				"INITDIR=" + filepath.Join(dir, "init.d") + "\n" +
				"LOWER_INITDIR=" + filepath.Join(dir, "rom/init.d") + "\n" +
				"log() { :; }\n" +
				"pin_bluetooth_irq() { :; }\n" +
				"install_cli_env() { :; }\n" +
				"probe() { return 1; }\n" +
				"running() { return 1; }\n" +
				"stop() { :; }\n" +
				"retire_vendor() { return 0; }\n" +
				"restore_vendor() { return 0; }\n" +
				"vendor_start() { printf 'vendor\\n' >> \"$EVENTS\"; }\n" +
				"vendor_stop() { :; }\n" +
				"wait_up() { i=0; while [ ! -f \"$EVENTS\" ] && [ $i -lt 100 ]; do sleep 0.02; i=$((i+1)); done; return 0; }\n" +
				"release_feeder() { printf 'release\\n' >> \"$EVENTS\"; return 1; }\n" +
				startFunc + "\nstart\n"

			cmd := exec.Command("sh", "-c", harness)
			cmd.Env = append(os.Environ(), "EVENTS="+events)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("start failed before launching the daemon: %v: %s", err, out)
			}
			got, err := os.ReadFile(events)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "launch\n" {
				t.Fatalf("start events = %q; the hook released the feeder or skipped the daemon", got)
			}
		})
	}
}
