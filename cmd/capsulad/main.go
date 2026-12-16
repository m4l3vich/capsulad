// capsulad is the appliance daemon for the Capsula Mini speaker.
package main

import (
	"capsulad/internal/platformslug"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/backend/amlogic"
	"capsulad/internal/backend/profile"
	"capsulad/internal/backend/rockchip"
	"capsulad/internal/backend/syswatchdog"
	"capsulad/internal/bootrestart"
	"capsulad/internal/daemon"
	"capsulad/internal/logbus"
	"capsulad/internal/provenance"
	"capsulad/internal/sandbox"
	"capsulad/internal/version"
	"capsulad/internal/websecurity"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == websecurity.PasswordWorkerCommand {
		if err := websecurity.RunPasswordWorker(os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "restart" {
		dataDir := ""
		platform := ""
		args := os.Args[2:]
		for len(args) > 0 {
			switch args[0] {
			case "-data-dir":
				dataDir = args[1]
				args = args[2:]
			case "-platform":
				platform = args[1]
				args = args[2:]
			default:
				args = args[1:]
			}
		}
		script := bootrestart.InitScriptForPlatform(platform)
		dataDirResolved := dataDir
		if dataDirResolved == "" {
			if v := os.Getenv("CAPSULAD_DATA_DIR"); v != "" {
				dataDirResolved = v
			} else {
				dataDirResolved = ".capsulad"
			}
		}
		if err := bootrestart.Eligible(dataDirResolved, script); err != nil {
			fmt.Fprintln(os.Stderr, "capsulad:", err)
			os.Exit(1)
		}
		if err := bootrestart.Restart(dataDir, script, 45*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "capsulad:", err)
			os.Exit(1)
		}
		fmt.Println("capsulad restarted")
		os.Exit(0)
	}
	ignoreHangup()
	if handled, code := sandbox.HandleHelper(os.Args); handled {
		os.Exit(code)
	}
	cfg := daemon.Config{}
	// Build provenance verification always uses the fixed online verifier; it
	// is not a flag, environment variable or data-dir setting.
	cfg.ProvenanceVerifier = provenance.DefaultOrigin
	rk := profile.RK3308Rev4Stock
	fs := flag.NewFlagSet("capsulad", flag.ExitOnError)
	fs.StringVar(&cfg.Platform, "platform", "simulator", "target platform: simulator, mini-rockchip-stock, fat-rockchip-stock, mini-amlogic-stock, mini-amlogic-alpine")
	fs.StringVar(&cfg.DataDir, "data-dir", os.Getenv("CAPSULAD_DATA_DIR"), "durable state directory (default .capsulad; production: /var/lib/capsulad)")
	fs.StringVar(&cfg.RunDir, "run-dir", "", "runtime directory (default <data-dir>/run)")
	fs.StringVar(&cfg.SocketPath, "socket", "", "framework Unix socket (default <run-dir>/hal.sock)")
	fs.StringVar(&cfg.WebUIAddr, "web-addr", "127.0.0.1:8443", "HTTPS Web UI listen address; empty disables it")
	fs.StringVar(&cfg.AppsDir, "apps-dir", "", "installed applications root (default <data-dir>/apps)")
	fs.StringVar(&cfg.SingleApp, "single-app", "", "start and allow only this application ID; the Web UI stays on unless -web-addr is empty")
	fs.StringVar(&cfg.AssetsDir, "assets-dir", "", "shared read-only assets root (default <data-dir>/assets)")
	fs.StringVar(&cfg.NativeLibDir, "native-lib-dir", "", "shared native SDK runtime directory (default <daemon-dir>/lib, else <daemon-dir>/../lib)")
	fs.StringVar(&cfg.SandboxMode, "sandbox", "auto", "sandbox mode: auto, namespaces, mountns, uid, none")
	fs.IntVar(&cfg.SandboxUIDBase, "sandbox-uid-base", 20000, "first host UID assigned to sandboxed apps")
	fs.StringVar(&cfg.WakewordTrainer, "wakeword-trainer", "", "wakeword training worker executable (default: lib/capsulad-waketrain under data-dir)")
	fs.StringVar(&cfg.LogFile, "log-file", "", "daemon log file for -log-errors-to-disk (default <data-dir>/capsulad.log)")
	fs.BoolVar(&cfg.LogErrorsToDisk, "log-errors-to-disk", true, "write ERROR records to -log-file; false keeps the log in memory only (read it with capsulad-cli logs)")
	fs.IntVar(&cfg.LogErrorContext, "log-error-context", logbus.DefaultErrorContext, "with -log-errors-to-disk, write up to this many preceding in-memory records before each ERROR (byte-budgeted); 0 writes error lines only")
	fs.StringVar(&cfg.LogArchiveDir, "log-archive-dir", filepath.Join(os.TempDir(), "capsulad-logs"), "directory for rotated daemon logs")
	fs.StringVar(&cfg.DevAdminSocket, "dev-admin", "", "development-only admin Unix socket (simulator); empty disables")
	fs.StringVar(&cfg.CatalogFixtureDir, "catalog-fixture", "", "development-only: serve the Web UI app catalog from this directory (apps.json, apps-meta.json, archives) instead of GitHub; requires -platform simulator and -dev-admin")
	fs.StringVar(&cfg.CatalogPlatform, "catalog-platform", "", "release platform the -catalog-fixture catalog is served as (e.g. CAPSULA_MINI_ROCKCHIP_STOCK)")
	fs.IntVar(&cfg.MemLimitMB, "mem-limit-mb", rk.Memory.HeapLimitMB, "soft Go heap limit in MiB (0 disables); keeps the OOM killer away on a 240-256 MiB board")
	fs.StringVar(&cfg.WakewordModel, "wakeword-model", "", "trained keyword classifier (default <data-dir>/wakeword/model.json)")
	fs.StringVar(&cfg.WakewordNegatives, "wakeword-negatives", "", "negative-training corpus (default <data-dir>/wakeword/negatives.bin; training input only)")
	fs.StringVar(&cfg.Supersede, "supersede", "auto", "vendor processes to replace: auto, off, or a comma-separated list")
	fs.BoolVar(&cfg.WakewordTrace, "wakeword-trace", false, "log the wakeword detector score twice a second")
	fs.BoolVar(&cfg.OutputTrace, "output-trace", os.Getenv("CAPSULAD_OUTPUT_TRACE") == "1", "sample rendered LED/display writes up to four times a second per resource")
	fs.StringVar(&cfg.Watchdog, "watchdog", "auto", fmt.Sprintf("hardware watchdog owner: auto (arm %s when present), off, or an explicit device path", rk.Watchdog.Path))
	showVersion := fs.Bool("version", false, "print version and exit")
	health := fs.Bool("health", false, "check a running daemon and exit 0 when it serves the framework API")
	fs.Parse(os.Args[1:])
	cfg.Platform = platformslug.Canonical(cfg.Platform)
	if *showVersion {
		fmt.Printf("capsulad %s (sdk %s)\n", version.Version, version.SDKVersion)
		return
	}
	if *health {
		os.Exit(checkHealth(cfg))
	}
	selected := profile.Simulator
	switch cfg.Platform {
	case "mini-rockchip-stock", "rockchip":
		selected = rk
		cfg.WatchdogOpen = hardwareWatchdog(profile.RK3308Rev4Stock.Watchdog.DefaultTimeout)
		cfg.NewBackend = func(p profile.Profile, warnf, infof func(string, ...any)) (backend.Backend, error) {
			rc := rockchip.ConfigFor(p)
			rc.Warnf = warnf
			rc.Infof = infof
			return rockchip.New(rc)
		}
	case "fat-rockchip-stock", "fat-capsula":
		selected = profile.RK3308FatStock
		cfg.WatchdogOpen = hardwareWatchdog(profile.RK3308FatStock.Watchdog.DefaultTimeout)
		cfg.NewBackend = func(p profile.Profile, warnf, infof func(string, ...any)) (backend.Backend, error) {
			rc := rockchip.ConfigFor(p)
			rc.Warnf = warnf
			rc.Infof = infof
			return rockchip.New(rc)
		}
	case "mini-amlogic-stock":
		selected = profile.AmlogicA113XStock
		cfg.WatchdogOpen = hardwareWatchdog(profile.AmlogicA113XStock.Watchdog.DefaultTimeout)
		cfg.NewBackend = amlogicBackend
	case "mini-amlogic-alpine":
		// The supplied DTB has amlogic,meson-gxbb-wdt and the kernel builds the
		// driver with WATCHDOG_SYSFS; the module may be absent at boot, which the
		// supervisor reports and retries instead of claiming protection.
		selected = profile.AmlogicA113XAlpine
		cfg.WatchdogOpen = hardwareWatchdog(profile.AmlogicA113XAlpine.Watchdog.DefaultTimeout)
		cfg.NewBackend = amlogicBackend
	}
	cfg.Profile = &selected
	executable, err := os.Executable()
	if err != nil {
		log.Fatalf("locate password worker: %v", err)
	}
	cfg.PasswordWorker = executable
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	d, err := daemon.New(ctx, cfg)
	if err != nil {
		log.Fatalf("capsulad: %v", err)
	}
	if err := d.Run(); err != nil {
		log.Fatalf("capsulad: %v", err)
	}
}

// amlogicBackend builds the Amlogic backend for the selected profile.
func amlogicBackend(p profile.Profile, warnf, infof func(string, ...any)) (backend.Backend, error) {
	ac := amlogic.ConfigFor(p)
	ac.Warnf = warnf
	ac.Infof = infof
	return amlogic.New(ac)
}

// hardwareWatchdog adapts the shared Linux watchdog opener to the daemon's
// factory signature. The profile supplies the fallback timeout the driver may
// refuse to report.
func hardwareWatchdog(defaultTimeout time.Duration) func(string) (backend.Watchdog, error) {
	return func(path string) (backend.Watchdog, error) {
		wd, err := syswatchdog.Open(path, defaultTimeout)
		if err != nil {
			return nil, err
		}
		return wd, nil
	}
}
