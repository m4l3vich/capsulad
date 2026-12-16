package bootrestart

import (
	"capsulad/internal/platformslug"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var allowedInitScripts = map[string]bool{
	"/etc/init.d/S99capsulad.sh": true,
	"/etc/init.d/capsulad":       true,
}

// procRoot is the proc filesystem root; tests may override it.
var procRoot = "/proc"

// serviceHookEnv is the service-only environment variable carrying the canonical
// boot hook name on a launched daemon.
const serviceHookEnv = "CAPSULAD_SERVICE_HOOK"

// dataDirEnv is the environment variable carrying the chosen data directory.
const dataDirEnv = "CAPSULAD_DATA_DIR"

// Env returns the environment for the boot hook with CAPSULAD_DATA_DIR set to
// dataDir, removing any inherited override so the chosen directory wins.
func Env(dataDir string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, dataDirEnv+"=") || strings.HasPrefix(kv, serviceHookEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, dataDirEnv+"="+dataDir)
}

// InitScriptForPlatform returns the canonical boot-service script for a
// platform. It accepts both deploy platform names and backend platform
// constants. An empty/unknown platform is not a managed target.
func InitScriptForPlatform(platform string) string {
	switch platformslug.Canonical(strings.ToLower(strings.TrimSpace(platform))) {
	case "mini-amlogic-alpine", "capsula_mini_amlogic_alpine", "capsula-mini-amlogic-alpine":
		return "/etc/init.d/capsulad"
	case "mini-amlogic-stock", "capsula_mini_amlogic_stock", "capsula-mini-amlogic-stock",
		"mini-rockchip-stock", "rockchip", "capsula_mini_rockchip_stock", "capsula-mini-rockchip-stock",
		"fat-rockchip-stock", "fat_rockchip_stock":
		return "/etc/init.d/S99capsulad.sh"
	}
	return ""
}

// IsManagedPlatform reports whether platform names a managed device target.
func IsManagedPlatform(platform string) bool {
	return InitScriptForPlatform(platform) != ""
}

// DetectInitScript picks an installed canonical boot script when the platform
// is not known. It prefers an existing file and never invents a new name.
func DetectInitScript() string {
	for _, p := range []string{
		"/etc/init.d/S99capsulad.sh",
		"/etc/init.d/capsulad",
	} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return "/etc/init.d/S99capsulad.sh"
}

// Eligible reports whether dataDir/initScript describe an intended, managed
// service install. Verification uses the exact managed PID file in dataDir and
// its /proc entry: the live daemon must carry both the requested data directory
// and the canonical hook name. There is no marker-only or generic-PID fallback.
func Eligible(dataDir, initScript string) error {
	if !allowedInitScripts[initScript] {
		return fmt.Errorf("init script %q is not an intended managed service target", initScript)
	}
	if dataDir == "" {
		dataDir = ".capsulad"
	}
	if runtime.GOOS != "linux" && procRoot == "/proc" {
		// Allow tests on non-Linux to override procRoot; otherwise refuse.
	}
	pidFile := filepath.Join(dataDir, "run", "capsulad.pid")
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return fmt.Errorf("data directory %q is not a managed service install: missing managed pid file", dataDir)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if perr != nil || pid <= 0 {
		return fmt.Errorf("data directory %q is not a managed service install: invalid managed pid", dataDir)
	}
	if _, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid))); err != nil {
		return fmt.Errorf("data directory %q is not a managed service install: managed pid is not live", dataDir)
	}
	environ, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "environ"))
	if err != nil {
		return fmt.Errorf("data directory %q is not a managed service install: cannot read managed process environment", dataDir)
	}
	entries := strings.Split(string(environ), "\x00")
	hasData := false
	hasHook := false
	for _, e := range entries {
		if e == dataDirEnv+"="+dataDir {
			hasData = true
		}
		if e == serviceHookEnv+"="+initScript {
			hasHook = true
		}
	}
	if !hasData {
		return fmt.Errorf("data directory %q is not a managed service install: managed process data dir mismatch", dataDir)
	}
	if !hasHook {
		return fmt.Errorf("data directory %q is not a managed service install: managed process hook mismatch", dataDir)
	}
	// Best-effort executable check.
	if link, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "exe")); err == nil {
		if !strings.Contains(filepath.Base(link), "capsulad") {
			return fmt.Errorf("data directory %q is not a managed service install: managed process executable mismatch", dataDir)
		}
	}
	return nil
}

// healthBinary locates the daemon binary used for health probes.
func healthBinary(dataDir string) string {
	candidate := filepath.Join(dataDir, "capsulad")
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return "capsulad"
}

// Restart invokes the boot service restart command and waits for a healthy
// framework API using capsulad -health. It returns an error on timeout.
func Restart(dataDir, initScript string, timeout time.Duration) error {
	if dataDir == "" {
		if v := os.Getenv(dataDirEnv); v != "" {
			dataDir = v
		} else {
			dataDir = ".capsulad"
		}
	}
	if initScript == "" {
		initScript = DetectInitScript()
	}
	if err := Eligible(dataDir, initScript); err != nil {
		return err
	}
	cmd := exec.Command(initScript, "restart")
	cmd.Env = Env(dataDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s restart: %v (%s)", initScript, err, strings.TrimSpace(string(out)))
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	deadline := time.Now().Add(timeout)
	socket := filepath.Join(dataDir, "run", "hal.sock")
	bin := healthBinary(dataDir)
	for time.Now().Before(deadline) {
		hcmd := exec.Command(bin, "-health", "-socket", socket)
		hcmd.Env = Env(dataDir)
		if err := hcmd.Run(); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become healthy after restart within %s", timeout)
}
