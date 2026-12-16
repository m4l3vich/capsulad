// Package daemon wires the framework together: backend, routing, app
// supervision, buses, audio, input, settings, gRPC and the Web UI.
package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/appcontrol"
	"capsulad/internal/assets"
	"capsulad/internal/audio"
	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
	"capsulad/internal/bluetooth"
	"capsulad/internal/bus"
	"capsulad/internal/discovery"
	"capsulad/internal/firstparty"
	"capsulad/internal/grpcpeer"
	"capsulad/internal/ids"
	"capsulad/internal/input"
	"capsulad/internal/logbus"
	"capsulad/internal/manifest"
	"capsulad/internal/presentations"
	"capsulad/internal/presets"
	"capsulad/internal/provenance"
	"capsulad/internal/registry"
	"capsulad/internal/routing"
	"capsulad/internal/sandbox"
	"capsulad/internal/settings"
	"capsulad/internal/supervisor"
	"capsulad/internal/uichanges"
	"capsulad/internal/version"
	"capsulad/internal/wakeword"
	"capsulad/internal/websecurity"
	"capsulad/internal/webui"
	"capsulad/internal/wifi"
)

// BackendFactory constructs a hardware backend from a device profile. The log
// hooks are optional; a nil hook discards the message.
type BackendFactory func(profile.Profile, func(format string, args ...any), func(format string, args ...any)) (backend.Backend, error)

type Config struct {
	// Profile is the device description selected by the composition root. A
	// nil profile means the neutral simulator profile.
	Profile *profile.Profile
	// NewBackend constructs the hardware backend for the selected profile.
	// The daemon passes its diagnostic hooks so backend messages reach the
	// rotated daemon log and the Web UI; nil selects the simulator.
	NewBackend BackendFactory
	// WatchdogOpen opens the hardware liveness timer. The composition root
	// supplies the platform implementation; nil disables the supervisor.
	WatchdogOpen func(path string) (backend.Watchdog, error)

	Platform   string
	DataDir    string
	RunDir     string
	SocketPath string
	WebUIAddr  string
	AppsDir    string
	// SingleApp restricts the daemon to one application: it is the only app
	// started at boot (regardless of manifest boot flags) and Launch refuses
	// every other ID. Empty keeps the normal multi-app policy; the Web UI and
	// MCP listener are unaffected.
	SingleApp       string
	AssetsDir       string
	SandboxMode     string
	SandboxUIDBase  int
	PasswordWorker  string
	WakewordTrainer string
	DeviceModel     string
	DeviceID        string
	LogFile         string
	// LogErrorsToDisk mirrors ERROR records to LogFile (default
	// <data-dir>/capsulad.log). False opens no log file or archive at all.
	// Either way every record stays in the in-memory ring that WatchLogs,
	// `capsulad-cli logs` and the Web UI read.
	LogErrorsToDisk bool
	// LogErrorContext is how many unpersisted ring records preceding each
	// ERROR are written to LogFile before it (budgeted by logbus); 0 writes
	// error lines only.
	LogErrorContext int
	// LogArchiveDir receives rotated daemon logs. Empty means
	// filepath.Join(os.TempDir(), "capsulad-logs").
	LogArchiveDir  string
	DevAdminSocket string
	// CatalogFixtureDir serves the official Web UI app catalog from a local
	// directory (apps.json, optional apps-meta.json, package archives) instead
	// of GitHub. Development only: New refuses it unless Platform is simulator
	// and DevAdminSocket is set.
	CatalogFixtureDir string
	// CatalogPlatform is the release slug a catalog fixture is served as. The
	// daemon backend stays on simulator; only the catalog lookup uses it. New
	// normalizes it to a manifest slug.
	CatalogPlatform string
	// WakewordModel is a legacy single-classifier path. It is imported once
	// into <data-dir>/wakeword/models/<id>.json on the first scan and then
	// ignored; the live store is always the models directory. Empty means
	// <data-dir>/wakeword/model.json, and a missing file simply means no
	// keyword is installed.
	WakewordModel string
	// WakewordNegatives overrides the license-clean negative-training corpus.
	// Empty means <data-dir>/wakeword/negatives.bin. The corpus is training
	// input only, never an inference dependency, so it can live outside the
	// device's 78.5 MiB /data partition.
	WakewordNegatives string
	// WakewordTrace logs the detector's peak score continuously.
	WakewordTrace bool
	// OutputTrace samples successful rendered hardware writes in the bounded
	// daemon log. Ownership and brightness transitions are always logged.
	OutputTrace bool
	// MemLimitMB bounds the daemon's Go heap. The RK3308 has 240 MiB in total
	// and the stock vendor stack coexists with framework apps, so an unbounded
	// heap lets the kernel OOM-kill the supervisor (which resets the board).
	MemLimitMB int
	// Watchdog selects the hardware liveness timer owner: "auto" arms
	// /dev/watchdog when the node exists, "off" leaves it to the vendor agent,
	// any other value is an explicit device path.
	Watchdog string
	// Supersede selects the vendor processes the framework replaces: "auto"
	// stops the stock assistant stack on stock platforms, "off" leaves it
	// running, any other value is a comma-separated process list.
	Supersede string
	// NativeLibDir is the host directory holding the shared libcapsulad runtime
	// and capsulad-native.json. Empty means the launcher resolves it next to the
	// daemon binary (<daemon-dir>/lib, else <daemon-dir>/../lib).
	NativeLibDir string
	// DiscoveryServices overrides the platform mDNS service manager. Tests
	// inject a fake; nil selects the Avahi-backed (or explicitly unsupported)
	// manager for Platform.
	DiscoveryServices discovery.ServiceManager
	// ProvenanceVerifier is the online build-provenance verifier origin. The
	// composition root sets it to provenance.DefaultOrigin; it stays internal
	// so tests can leave it empty or point at a fixture server. Empty means no
	// online verifier in this build.
	ProvenanceVerifier string
}

// logOptions keeps only errors on flash: routine records live in the ring.
func logOptions(cfg Config, clock *ids.Clock) logbus.Options {
	opts := logbus.Options{Clock: clock, MaxEntries: 6000}
	if !cfg.LogErrorsToDisk {
		return opts
	}
	opts.Path = cfg.LogFile
	if opts.Path == "" {
		opts.Path = filepath.Join(cfg.DataDir, "capsulad.log")
	}
	opts.ArchiveDir = cfg.LogArchiveDir
	opts.FileMinLevel = logbus.Error
	opts.ErrorContext = cfg.LogErrorContext
	return opts
}

func DefaultConfig() Config {
	base := ".capsulad"
	run := filepath.Join(base, "run")
	sim := profile.Simulator
	return Config{
		Profile:         &sim,
		Platform:        "simulator",
		DataDir:         base,
		RunDir:          run,
		SocketPath:      filepath.Join(run, "hal.sock"),
		WebUIAddr:       "127.0.0.1:8443",
		AppsDir:         filepath.Join(base, "apps"),
		AssetsDir:       filepath.Join(base, "assets"),
		SandboxMode:     "auto",
		SandboxUIDBase:  20000,
		MemLimitMB:      sim.Memory.HeapLimitMB,
		Watchdog:        "auto",
		DeviceModel:     sim.Model.ModelFallback,
		LogErrorsToDisk: true,
		LogErrorContext: logbus.DefaultErrorContext,
	}
}

type Daemon struct {
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc

	clock          *ids.Clock
	logs           *logbus.Bus
	bootID         string
	hardwareSerial string
	pidPath        string
	dev            backend.Backend
	bt             bluetooth.Manager
	wifiMgr        wifi.Manager

	resources map[string]*frameworkv1.ResourceInfo
	resOrder  []string
	// ringSubmission is published without holding a lock across hardware I/O.
	ringSubmission ringSubmissionState

	pres     *presentations.Manager
	builtins *builtinProviders
	router   *routing.Router

	systemMu         sync.Mutex
	systemApps       map[string]*SystemApp
	systemRunMu      sync.Mutex
	systemFailMu     sync.Mutex
	systemFailures   map[string]int
	systemRestarting map[string]bool
	appValidatorMu   sync.RWMutex
	appValidators    map[string]func(values map[string]json.RawMessage) error

	user       *settings.UserStore
	autoMu     sync.Mutex
	autoLvl    map[string]float64
	autoWake   chan struct{} // wakes autoBrightnessLoop on a brightness-mode change
	appCfg     *settings.AppStore
	reg        *registry.Registry
	sup        *supervisor.Supervisor
	launcher   *sandbox.Launcher
	bus        *bus.Bus
	discovery  discovery.Manager
	mdns       discovery.ServiceManager
	appControl *appcontrol.Manager
	// mdnsPubs tracks publications by app/run so an unpublish cannot remove
	// another app's registration and run exit releases everything it owned.
	mdnsMu   sync.Mutex
	mdnsPubs map[string]mdnsPublication
	audio    *audio.Manager
	input    *input.Manager
	// physicalMic* tracks the read-only switch independently of the software
	// preference. An unknown physical state fails closed.
	physicalMicMu sync.Mutex
	// micMuteApplyMu serializes audio, wakeword and indicator transitions.
	micMuteApplyMu      sync.Mutex
	micMuteRequests     chan struct{}
	micMuteDone         chan struct{}
	micStateInitialized bool
	micPhysicalResolved bool
	physicalMicKnown    bool
	physicalMicMuted    bool
	sysMedia            *systemMediaController
	wake                *wakeword.Manager
	wd                  *watchdogSupervisor
	wakeCancel          func()
	// live is the core runtime's progress gauge. The hardware watchdog feeds
	// the timer only while the output loop keeps stepping, so a hung daemon
	// resets the board instead of being kept alive by a live goroutine.
	live *liveness
	// wkArtifacts caches the scanned model directory: settings writes are
	// frequent and only an install/delete changes the installed set.
	wkArtifacts wakewordCache
	wkSampleMu  sync.Mutex
	recording   bool
	assets      *assets.Catalog
	websec      *websecurity.Store

	// prov is nil when no verifier origin is configured. provCache binds each
	// install-time result to the registry's current *App, so a replacement can
	// never reuse evidence computed for different bytes, and provSem bounds
	// concurrent install-time hashing/online work across all callers.
	provReceipts *provenance.ReceiptStore
	prov         *provenance.Client
	provSem      chan struct{}
	provMu       sync.Mutex
	provCache    map[string]*provCacheEntry

	// pkgMu serialises starting an application against replacing or removing
	// its package. One lock, not one per app: the registry rescan a package
	// mutation performs is global, and package operations are rare compared
	// with the launches they protect.
	pkgMu sync.Mutex

	// installSlot bounds package staging to one tree at a time (see
	// admitInstall): the data partition cannot hold two unpacked packages
	// beside the installed set.
	installSlot chan struct{}
	// installIdleBudget is how long an upload may go silent before the daemon
	// ends the RPC and releases the staging slot. New seeds it; focused tests
	// may shorten it before Run starts.
	installIdleBudget time.Duration

	grpcSrv *grpc.Server
	grpcLis net.Listener
	web     *webui.Server
	// uiChanges invalidates Web UI topics that have no framework watch stream.
	uiChanges *uichanges.Hub

	// internalToken proves a caller is a connection the daemon itself opened
	// (Web UI backend and compiled-in system apps). It is minted per boot and
	// never leaves this process, so supervised apps cannot reach private
	// system-app services over the app bus.
	internalToken string

	invMu       sync.Mutex
	invocations map[string]*invocationRecord
	pending     map[string][]*invocationRecord
	// delivery records each run's invocation-routing state under invMu. The
	// zero value (absent) is STARTING, where launches queue; APP_READY flips it
	// to deliveryReady before pending is drained, and run cleanup flips it to
	// deliveryEnded so a late launch cannot append an invocation nothing will
	// flush. Launch routing and the append share invMu with both transitions.
	delivery map[string]runDelivery
	lastSel  map[string]string

	// activations records framework-issued assistant activations so microphone
	// pre-roll is attached only to a real activation delivered to that app, not
	// to an arbitrary ID supplied by any caller.
	actMu                sync.Mutex
	activations          map[string]activationGrant
	speakerConversations map[string]speakerConversation

	runMu   sync.Mutex
	runSubs map[int]chan supervisor.Run
	nextSub int

	indicatorMu      sync.Mutex
	recIndMu         sync.Mutex
	selMu            sync.Mutex
	micCaptureID     string
	micIndicator     *presentations.Presentation
	micTopCaptureID  string
	micIndicatorTop  *presentations.Presentation
	recCaptureID     string
	recIndicator     *presentations.Presentation
	micParams        presets.Params
	micRingLevel     float64
	micRingDimmed    bool
	osdMu            sync.Mutex
	osdPres          *presentations.Presentation
	osdCapture       string
	osdRingPres      *presentations.Presentation
	osdRingCapture   string
	osdMicAdmissions int
	osdTimer         *time.Timer
	osdGen           uint64
	stockVolume      *stockVolumeAnimation
	outputWake       chan struct{}
	// routingChanged is closed per resource on every routing recompute, so
	// WatchRouting streams follow changes without polling.
	routingChanged   changeSignal
	stockVolumeState stockVolumeState
	// startupMu guards the boot introduction's presentation, capture and
	// generation. Its fade callback must never outlive or overwrite a newer
	// ring owner.
	startupMu         sync.Mutex
	startupPres       *presentations.Presentation
	startupCapture    string
	startupTopPres    *presentations.Presentation
	startupTopCapture string
	startupGen        uint64
	// ringIndicatorExtend mirrors the Ring app's rendered effect by one extra
	// logical pixel on the top indicator. It is a fallback below any selected
	// indicator presentation.
	ringIndicatorExtend atomic.Bool
	cueMu               sync.Mutex
	lastCue             time.Time
	micGen              uint64
	micTimer            *time.Timer
	lastMuted           bool
	lastApplied         *settings.UserSettings
	// volumeMu serializes the canonical master-volume path. Physical keys,
	// Bluetooth sync, the Web UI's audio control and the AirPlay 2 receiver's
	// sender volume can arrive together; the durable write and the mixer apply
	// must settle in the same order for all of them.
	volumeMu sync.Mutex
	// Restore only while no other master-volume write superseded our mute.
	speakerMuteRevision uint64
	speakerMutePrevious float64

	btMu           sync.Mutex
	btInit         bool
	btIncoming     bool
	btDiscoverable bool
	btApplyGen     uint64
	btApplyMu      sync.Mutex
	btRouteMu      sync.Mutex
	btRoutes       map[string]string
	btNative       bool
	btGain         float64
	btGainSet      bool
	// Volume mirror: the coalesced level still to write to the source, and the
	// echo memory that keeps its report of that write from moving the master.
	btMirrorLevel    float64
	btMirrorGen      uint64
	btMirrorBusy     bool
	btEchoes         [bluetoothVolumeEchoMemory]bluetoothVolumeEcho
	btEchoNext       int
	btNoVolumeLogged bool
	btStreamMu       sync.Mutex
	btStream         *a2dpStream
	btStreamGen      uint64
	btStreamStart    bool
	btStreamAgain    *btAcquireRequest
	// btReceiveRuns numbers receiving runs across every A2DP stream: a run
	// starts with the first packet after a silence longer than the receipt
	// grace (or a new stream). See bluetoothReceiveRun.
	btReceiveRuns atomic.Uint64

	touchActivation string
	touchAssistant  string
	touchActMu      sync.Mutex

	adminSrv  *httpAdmin
	closing   chan struct{}
	closeOnce sync.Once
}

type invocationRecord struct {
	ID         string
	AppID      string
	RunID      string
	Arguments  map[string]string
	QueuedAtNS uint64
	Delivered  bool
	Accepted   *bool
	Detail     string
}

// applyMemoryBudget keeps the Go heap inside the device budget: the soft limit
// makes the GC work harder instead of letting the kernel kill the daemon. The
// limit itself stays a Config value because -mem-limit-mb 0 must disable it;
// the profile supplies the CLI default and the GC target.
func applyMemoryBudget(cfg Config, prof *profile.Profile) {
	if cfg.MemLimitMB > 0 {
		debug.SetMemoryLimit(int64(cfg.MemLimitMB) << 20)
	}
	debug.SetGCPercent(prof.Memory.GCPercent)
}

// profileOrDefault resolves the device profile. The composition root normally
// sets it; tests and embedders that only name a platform get the matching
// profile.
func profileOrDefault(p *profile.Profile, platform string) *profile.Profile {
	if p != nil {
		return p
	}
	switch platform {
	case "mini-rockchip-stock", "rockchip":
		v := profile.RK3308Rev4Stock
		return &v
	case "fat-rockchip-stock", "fat-capsula":
		v := profile.RK3308FatStock
		return &v
	case "mini-amlogic-stock":
		v := profile.AmlogicA113XStock
		return &v
	case "mini-amlogic-alpine":
		v := profile.AmlogicA113XAlpine
		return &v
	}
	v := profile.Simulator
	return &v
}

func New(parent context.Context, cfg Config) (*Daemon, error) {
	if cfg.Platform == "" {
		cfg.Platform = "simulator"
	}
	if cfg.CatalogFixtureDir != "" {
		if cfg.Platform != "simulator" {
			return nil, fmt.Errorf("catalog fixture is only available with -platform simulator")
		}
		if cfg.DevAdminSocket == "" {
			return nil, fmt.Errorf("catalog fixture requires -dev-admin")
		}
		platform, err := firstparty.NormalizePlatform(cfg.CatalogPlatform)
		if err != nil {
			return nil, fmt.Errorf("catalog fixture platform: %w", err)
		}
		cfg.CatalogPlatform = platform
	} else if cfg.CatalogPlatform != "" {
		return nil, fmt.Errorf("-catalog-platform requires -catalog-fixture")
	}
	cfg.Profile = profileOrDefault(cfg.Profile, cfg.Platform)
	applyMemoryBudget(cfg, cfg.Profile)
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultConfig().DataDir
	}
	if cfg.RunDir == "" {
		cfg.RunDir = filepath.Join(cfg.DataDir, "run")
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = filepath.Join(cfg.RunDir, "hal.sock")
	}
	if cfg.AppsDir == "" {
		cfg.AppsDir = filepath.Join(cfg.DataDir, "apps")
	}
	if cfg.AssetsDir == "" {
		cfg.AssetsDir = filepath.Join(cfg.DataDir, "assets")
	}
	if cfg.SandboxMode == "" {
		cfg.SandboxMode = "auto"
	}
	if cfg.SandboxUIDBase == 0 {
		cfg.SandboxUIDBase = 20000
	}
	abs := func(v string) string {
		if v == "" {
			return v
		}
		if a, err := filepath.Abs(v); err == nil {
			return a
		}
		return v
	}
	cfg.DataDir, cfg.RunDir = abs(cfg.DataDir), abs(cfg.RunDir)
	cfg.SocketPath, cfg.AppsDir, cfg.AssetsDir = abs(cfg.SocketPath), abs(cfg.AppsDir), abs(cfg.AssetsDir)
	cfg.LogFile, cfg.LogArchiveDir = abs(cfg.LogFile), abs(cfg.LogArchiveDir)
	ctx, cancel := context.WithCancel(parent)
	if cfg.WakewordTrainer == "" {
		cfg.WakewordTrainer = filepath.Join(cfg.DataDir, "lib", "capsulad-waketrain")
	}
	cfg.WakewordTrainer = abs(cfg.WakewordTrainer)
	clock := ids.NewClock()
	for _, dir := range []string{cfg.DataDir, cfg.RunDir, cfg.AppsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			cancel()
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}
	if err := os.MkdirAll(cfg.AssetsDir, 0o755); err != nil {
		cancel()
		return nil, fmt.Errorf("create %s: %w", cfg.AssetsDir, err)
	}
	if err := os.Chmod(cfg.AssetsDir, 0o755); err != nil {
		cancel()
		return nil, fmt.Errorf("set %s mode: %w", cfg.AssetsDir, err)
	}
	logs, err := logbus.Open(logOptions(cfg, clock))
	if err != nil {
		cancel()
		return nil, err
	}
	internalToken, err := newInternalToken()
	if err != nil {
		_ = logs.Close()
		cancel()
		return nil, err
	}
	serialPath := hardwareSerialPath
	serialFields := cfg.Profile.Serial.Fields
	if cfg.Profile.Serial.Path != "" {
		serialPath = cfg.Profile.Serial.Path
	}
	if len(serialFields) == 0 {
		serialFields = hardwareSerialFields
	}
	d := &Daemon{
		cfg: cfg, ctx: ctx, cancel: cancel, clock: clock, logs: logs, bootID: ids.New("boot"),
		hardwareSerial:   readHardwareSerialAt(serialPath, serialFields),
		internalToken:    internalToken,
		invocations:      map[string]*invocationRecord{},
		pending:          map[string][]*invocationRecord{},
		delivery:         map[string]runDelivery{},
		activations:      map[string]activationGrant{},
		lastSel:          map[string]string{},
		runSubs:          map[int]chan supervisor.Run{},
		closing:          make(chan struct{}),
		uiChanges:        uichanges.New(),
		installSlot:      make(chan struct{}, 1),
		physicalMicKnown: !cfg.Profile.Input.PhysicalMicSwitch,
		provSem:          make(chan struct{}, provenanceConcurrency),
		provCache:        map[string]*provCacheEntry{},
	}
	if cfg.ProvenanceVerifier != "" {
		verifier, err := provenance.NewClient(cfg.ProvenanceVerifier)
		if err != nil {
			logs.Warnf("provenance", "", "verifier disabled: %v", err)
		} else {
			d.prov = verifier
		}
	}
	if cfg.Profile.LED.StockVolumeAnimation != "" {
		d.stockVolume, err = loadStockVolumeAnimation(
			cfg.Profile.LED.StockVolumeAnimation,
			cfg.Profile.LED.StockVolumeMuteAnimation,
			cfg.Profile.LED.StockVolumeFrameEntries,
		)
		if err != nil {
			logs.Warnf("daemon", "", "stock volume ring unavailable: %v", err)
		}
	}

	switch cfg.Platform {
	case "simulator", "":
		d.dev = backend.NewSimulator(backend.SimulatorOptions{DeviceID: cfg.DeviceID, Model: cfg.DeviceModel})
	case "mini-rockchip-stock", "rockchip", "fat-rockchip-stock", "fat-capsula", "mini-amlogic-stock", "mini-amlogic-alpine":
		if cfg.NewBackend == nil {
			logs.Close()
			cancel()
			return nil, fmt.Errorf("platform %q has no backend factory", cfg.Platform)
		}
		// Backend audio diagnostics must reach the same rotated log and Web UI
		// as the rest of the daemon; the backend itself never writes to the
		// process logger.
		dev, err := cfg.NewBackend(*cfg.Profile,
			func(format string, args ...any) { logs.Warnf("audio", "", format, args...) },
			func(format string, args ...any) { logs.Infof("audio", "", format, args...) })
		if err != nil {
			logs.Close()
			cancel()
			return nil, err
		}
		d.dev = dev
	default:
		logs.Close()
		cancel()
		return nil, fmt.Errorf("unknown platform %q (simulator, mini-rockchip-stock, fat-rockchip-stock, mini-amlogic-stock, mini-amlogic-alpine)", cfg.Platform)
	}

	if cfg.Platform == "simulator" {
		d.bt = bluetooth.NewMemory()
	} else {
		btCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		bt, err := bluetooth.Open(btCtx)
		cancel()
		if err != nil {
			logs.Warnf("bluetooth", "", "unavailable: %v", err)
		} else {
			d.bt = bt
		}
	}

	d.buildResources()
	logs.Infof("daemon", "", "platform=%s model=%s backends=%d", d.dev.Platform(), d.dev.Info().Model, len(d.dev.Capabilities()))

	if d.reg, err = registry.Open(cfg.AppsDir, logs); err != nil {
		return nil, err
	}
	d.user, err = settings.OpenUser(filepath.Join(cfg.DataDir, "settings.json"), logs, d.validateUserSettings)
	if err != nil {
		return nil, err
	}
	if cfg.Platform == "simulator" {
		d.wifiMgr = wifi.NewSimulator(wifi.SimulatorOptions{Detail: "the simulator has no Wi-Fi radio"})
	} else if manager, err := wifi.Open(wifi.Config{
		DataDir: cfg.DataDir, RunDir: cfg.RunDir, Logs: logs, APName: d.wifiAPName,
		StockConfigPaths:  cfg.Profile.Wifi.StockConfigPaths,
		StockCtrlDirs:     cfg.Profile.Wifi.StockCtrlDirs,
		RestoreConfigPath: cfg.Profile.Wifi.RestoreConfigPath,
		AdoptStock:        cfg.Profile.Wifi.AdoptStock,
		OnChange:          func() { d.uiChanges.Publish(uichanges.Wifi) },
	}); err != nil {
		logs.Warnf("wifi", "", "unavailable: %v", err)
		d.wifiMgr = wifi.NewSimulator(wifi.SimulatorOptions{Detail: err.Error()})
	} else {
		d.wifiMgr = manager
	}
	d.appCfg, err = settings.OpenApps(filepath.Join(cfg.DataDir, "app-settings"), logs, d.manifestSchema)
	if err != nil {
		return nil, err
	}
	d.assets, err = assets.Open(cfg.AssetsDir)
	if err != nil {
		return nil, err
	}
	authOptions := websecurity.DefaultOptions()
	authOptions.PasswordWorker = cfg.PasswordWorker
	d.websec = websecurity.Open(filepath.Join(cfg.DataDir, "security"), authOptions)
	if err := d.websec.Load(); err != nil {
		return nil, err
	}
	d.watchWebCredentials()
	d.outputWake = make(chan struct{}, 1)
	d.pres = presentations.NewManager(clock, logs, func(resourceID string) {
		d.router.Recompute(resourceID, "presentation changed")
	})
	d.pres.SetContentChanged(d.wakeOutput)
	stockRing, stockRingErrs := loadStockAssistantRings(cfg.Profile.LED)
	for _, err := range stockRingErrs {
		logs.Warnf("daemon", "", "stock assistant ring unavailable: %v", err)
	}
	d.pres.SetStockRingAnimations(stockRing)
	d.router = routing.New(clock, logs, d.pres)
	d.router.SetOnChange(d.applyRouting)
	for resourceID, info := range d.resources {
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY:
			d.router.SetResourceClass(resourceID, "display")
		case frameworkv1.ResourceKind_RESOURCE_LED_RING:
			d.router.SetResourceClass(resourceID, "ring")
		case frameworkv1.ResourceKind_RESOURCE_INDICATOR:
			d.router.SetResourceClass(resourceID, "indicator")
		case frameworkv1.ResourceKind_RESOURCE_TOUCH:
			d.router.SetResourceClass(resourceID, "touch")
		case frameworkv1.ResourceKind_RESOURCE_VOICE_ASSISTANT_ROLE:
			d.router.SetResourceClass(resourceID, "assistant")
		case frameworkv1.ResourceKind_RESOURCE_AUDIO_INPUT, frameworkv1.ResourceKind_RESOURCE_AUDIO_OUTPUT:
			d.router.SetResourceClass(resourceID, "audio")
		default:
			d.router.SetResourceClass(resourceID, "sensor")
		}
	}
	d.launcher = sandbox.New(sandbox.Config{
		Mode: cfg.SandboxMode, SocketPath: cfg.SocketPath, AssetsDir: cfg.AssetsDir,
		UIDBase: cfg.SandboxUIDBase, Seccomp: true, LibraryDir: cfg.NativeLibDir,
		DeviceSerial: d.hardwareSerial,
	})
	d.sup = supervisor.New(ctx, logs, clock, cfg.SocketPath, d.launcher)
	d.appControl = appcontrol.New(logs, appcontrol.Policy{ReservedPorts: webUIPorts(cfg.WebUIAddr)})
	d.sup.SetControlChannel(d.appControl.Channel)
	d.mdns = cfg.DiscoveryServices
	if d.mdns == nil {
		// Cheap and lazy: Avahi is contacted only when an app publishes or
		// browses. Simulator/other platforms get an explicit unsupported
		// manager.
		d.mdns = discovery.OpenServices(logs, cfg.Platform)
	}
	d.bus = bus.New(logs, func(runID string) (string, int, bool) {
		run, ok := d.sup.Get(runID)
		if !ok || (run.State != supervisor.Starting && run.State != supervisor.Ready) {
			return "", 0, false
		}
		return run.AppID, run.PID, true
	}, bus.Hooks{
		OnReady:            d.onAppReady,
		OnDisconnect:       d.onAppDisconnect,
		OnInvocationResult: d.onInvocationResult,
		OnActionResult:     d.onActionResult,
	})
	d.bus.SetInternalAuthorizer(d.authorizeInternalBusCall)
	d.sup.SetCallbacks(d.onRunState, d.onRunExit)
	d.sup.SetRestartPolicy(d.isSelectedDefault)
	d.sup.SetRestartStart(d.restartPackage)
	// System apps share the registry, supervisor and app-bus routing table with
	// supervised packages. They are constructed here, after those exist, and
	// started by Run before external boot applications.
	d.builtins = newBuiltins(d)
	// Built-ins share the registry, so stale provider reconciliation must run
	// after they are registered or a selected built-in would look uninstalled.
	d.reconcileStaleSelections()
	d.appCfg.SetValidator(d.validateAppSettings)
	d.registerAssistantSettingsValidator()

	d.audio = audio.NewManager(ctx, clock, logs, d.dev.Audio(), audio.Options{
		OutputFormat: backend.AudioFormat{
			Format:   backend.SampleFormat(cfg.Profile.Audio.PlaybackFormat),
			RateHz:   cfg.Profile.Audio.PlaybackRateHz,
			Channels: cfg.Profile.Audio.PlaybackChannels,
		},
		StockVolumeCurve: cfg.Profile.Audio.StockVolumeCurve,
		IndicationActive: d.indicationActive,
		IndicationCue:    d.audibleMicIndication,
		// The Fat ring proof becomes ready only after the output loop writes
		// the first frame of a just-opened presentation (16.6 ms cadence).
		// Give admission a few ticks to observe it before denying the app.
		IndicationWaitMS: 500,
		DefaultAssistantEligible: func(appID string) bool {
			return d.router.IsUncapturedDefault("role.voice_assistant", appID)
		},
		WatchdogGraceMS: 5000,
		// Delivery is also checked per chunk; the 250 ms poll bounds how long a
		// lost indication can keep a capture alive before termination.
		WatchdogPollMS: 250,
	})
	d.sysMedia = newSystemMediaController(d)
	d.input = input.NewManager(ctx, clock, logs, touchCaps(d.dev.Touch()), d.touchState, input.Handlers{
		VolumeUp:               func() bool { return d.adjustVolume(5) },
		VolumeDown:             func() bool { return d.adjustVolume(-5) },
		MicToggle:              func() { d.setMuted(!d.user.Get().Values.MicrophoneMuted) },
		MicSwitch:              func(state int) { d.handlePhysicalMicSwitch(state) },
		CoordinatePanel:        d.dev.Platform() == backend.PlatformFatCapsulaStock,
		CoordinateCenterRadius: cfg.Profile.Input.CoordinateCenterRadius,
		Activation:             func(origin string) { d.wake.Trigger(origin, "") },
		Release:                d.sendTouchRelease,
		HoldToTalk:             func() bool { return d.user.Get().Values.TouchHoldMode == settings.HoldToTalk },
		DismissAlert:           d.dismissFrameworkAlerts,
		DismissAssistant:       func() bool { return d.dismissAssistantTurn() },
		PrimaryActive:          d.clockPrimaryActive,
		PrimaryGesture:         d.clockPrimaryGesture,
		MediaToggle:            d.sysMedia.Toggle,
		MediaPrevious:          d.sysMedia.Previous,
		MediaNext:              d.sysMedia.Next,
	})
	go d.sysMedia.Run(ctx)
	d.wake = wakeword.NewManager(ctx, clock, logs, d.wakeModels())
	d.wake.SetOnFire(d.deliverActivation)
	d.audio.SetMuted(d.effectiveMicMuted())
	d.wake.SetMuted(d.effectiveMicMuted())
	d.startWakewordEngine()

	d.autoLvl = map[string]float64{}
	d.autoWake = make(chan struct{}, 1)
	d.live = newLiveness()
	d.wd = newWatchdogSupervisor(cfg.RunDir, logs, cfg.Watchdog, cfg.Profile.Watchdog, cfg.WatchdogOpen, d.live)

	if err := d.audio.Start(); err != nil {
		logs.Warnf("daemon", "", "audio service unavailable: %v", err)
	}
	d.micMuteRequests = make(chan struct{}, 1)
	d.micMuteDone = make(chan struct{})
	go d.runPhysicalMicMute()
	if store, err := provenance.OpenReceiptStore(cfg.DataDir); err == nil {
		d.provReceipts = store
		go d.restoreInstallProvenance()
	} else {
		logs.Warnf("provenance", "", "receipt store unavailable: %v", err)
	}
	return d, nil
}

// dismissFrameworkAlerts silences a sounding framework alert (clock timer or
// alarm) from a physical control and reports whether one was showing. The
// input manager uses that result to consume the press instead of summoning the
// assistant, so one button press cannot both dismiss and activate.
func (d *Daemon) dismissFrameworkAlerts() bool {
	if d.builtins == nil || d.builtins.clock == nil {
		return false
	}
	return d.builtins.clock.dismissAlert("")
}

// dismissAssistantTurn ends the selected assistant's in-flight turn from the
// circle/play-pause key. The turn is identified by the resources the assistant
// currently owns: the ring presentation it holds for the whole turn (including
// the reply delay and playback) and its audio streams. Dismissal goes through
// the app's declared "dismiss" action, so the app stops playback, closes its
// ring/microphone streams and returns to idle without being killed. A turn is
// always consumed even when the app does not implement the action, so the same
// press cannot start a second turn on top of it.
func (d *Daemon) dismissAssistantTurn() bool {
	appID := d.voiceTurnOwner()
	if appID == "" {
		return false
	}
	if _, err := d.TriggerAction(appID, "dismiss"); err != nil {
		// Consume the press anyway: a second activation on top of a turn the
		// app cannot dismiss is worse than an unresponsive provider.
		d.logs.Warnf("input", appID, "dismiss action: %v", err)
		return true
	}
	d.logs.Infof("input", appID, "assistant turn dismissed by the circle key")
	return true
}

// voiceTurnOwner names the app that currently owns a turn: the one holding a
// capture or playback stream, else the one holding a ring/segment presentation.
// Candidates are the selected assistant and every app a wake word is bound to,
// because a bound word can start a turn the selected assistant never sees.
func (d *Daemon) voiceTurnOwner() string {
	candidates := d.voiceAppIDs()
	if d.audio != nil {
		for _, st := range d.audio.ActiveStreams() {
			for _, appID := range candidates {
				if st.AppID == appID {
					return appID
				}
			}
		}
	}
	for _, appID := range candidates {
		if d.assistantTurnOwned(appID) {
			return appID
		}
	}
	return ""
}

// assistantTurnOwned reports whether the assistant currently owns a visible or
// audible resource. The ring presentation is the stable marker for the whole
// turn; streams cover a turn whose presentation failed to open.
func (d *Daemon) assistantTurnOwned(appID string) bool {
	if appID == "" || d.router == nil {
		return false
	}
	if d.audio != nil {
		for _, st := range d.audio.ActiveStreams() {
			if st.AppID == appID {
				return true
			}
		}
	}
	for resourceID, info := range d.resources {
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY,
			frameworkv1.ResourceKind_RESOURCE_LED_RING:
		default:
			continue
		}
		if sel, _ := d.router.State(resourceID); sel.SelectedAppID == appID {
			return true
		}
	}
	return false
}

// clockPrimaryActive reports whether a running stopwatch owns the primary
// button, so a tap pauses it instead of summoning the assistant.
func (d *Daemon) clockPrimaryActive() bool {
	if d.builtins == nil || d.builtins.clock == nil {
		return false
	}
	return d.builtins.clock.stopwatchEngaged()
}

// clockPrimaryGesture routes a framework-owned primary gesture to the clock.
func (d *Daemon) clockPrimaryGesture(kind string) bool {
	if d.builtins == nil || d.builtins.clock == nil {
		return false
	}
	return d.builtins.clock.primaryGesture(kind)
}

func touchCaps(t backend.TouchDevice) backend.TouchCaps {
	if t == nil {
		return backend.TouchCaps{}
	}
	return t.Caps()
}

// simulatorManualWakeModel is the virtual backend's manual trigger. It is a
// framework test hook rather than an installed artifact, so it stays advertised
// alongside any bundled or trained word on the simulator.
func simulatorManualWakeModel() wakeword.Model {
	return wakeword.Model{
		ID: "sim.wakeword.manual", DisplayName: "Manual trigger (simulator)",
		Language: "any", EngineID: "sim.manual", Available: true, Enabled: true,
	}
}

func (d *Daemon) wakeModels() []wakeword.Model {
	if d.dev.Platform() == backend.PlatformSimulator {
		return []wakeword.Model{simulatorManualWakeModel()}
	}
	return []wakeword.Model{{
		ID: "word.personal", DisplayName: "Record a personal wakeword",
		EngineID: "framework.embedding-mlp", Available: false,
	}}
}

// pidFileName is written into the run directory so the boot service and the
// upgrade CLI stop exactly the daemon they started rather than any same-named
// process. A crashed daemon leaves a stale file; readers must check the PID.
const pidFileName = "capsulad.pid"

func (d *Daemon) writePIDFile() {
	path := filepath.Join(d.cfg.RunDir, pidFileName)
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		d.logs.Warnf("daemon", "", "pid file: %v", err)
		return
	}
	d.pidPath = path
}

// profile returns the selected device profile; a Daemon built directly in a
// test without one behaves as the simulator.
func (d *Daemon) profile() *profile.Profile {
	if d.cfg.Profile != nil {
		return d.cfg.Profile
	}
	v := profile.Simulator
	return &v
}

// Run starts servers, boot applications and background loops; it blocks until
// the context is cancelled or a fatal server error occurs.
func (d *Daemon) Run() error {
	// Single-app mode is a launch policy, not a reconfiguration: refuse an
	// unknown ID before serving so a typo cannot look like a quiet device.
	if d.cfg.SingleApp != "" {
		if _, ok := d.reg.Get(d.cfg.SingleApp); !ok {
			return fmt.Errorf("single-app %q is not installed", d.cfg.SingleApp)
		}
	}
	d.writePIDFile()
	if err := d.launcher.Probe(d.ctx); err != nil {
		d.logs.Warnf("sandbox", "", "probe: %v", err)
	}
	d.logs.Infof("sandbox", "", "mode=%s (%s)", d.launcher.Mode(), d.launcher.Detail())

	if t := d.dev.Touch(); t != nil {
		go func() {
			if err := t.Start(d.ctx, d.input.Handle); err != nil {
				d.logs.Warnf("input", "", "touch backend stopped: %v", err)
			}
		}()
	}
	// Register the A2DP sink endpoint before the API or Web UI can expose a
	// connectable adapter. Pairing settings are applied later, after this
	// registration, so no source observes a half-initialized adapter.
	d.initBluetoothAudio()
	if err := d.startGRPC(); err != nil {
		return err
	}
	d.discovery = discovery.Open(d.logs, string(d.dev.Platform()))
	if err := d.discovery.Start(d.ctx); err != nil {
		d.logs.Warnf("mdns", "", "start responder monitor: %v", err)
	}
	if d.cfg.WebUIAddr != "" && d.websec.Ready() {
		tlsCfg, err := d.websec.TLSConfig()
		if err != nil {
			d.logs.Errorf("webui", "", "TLS configuration failed: %v", err)
		} else if web, err := webui.New(d.cfg.WebUIAddr, tlsCfg, d.localClientConn(), d.logs, string(d.dev.Platform()), d.websec, d.discovery, d.uiChanges); err != nil {
			d.logs.Errorf("webui", "", "init failed: %v", err)
		} else {
			web.Apps = d.reg
			web.InstallOfficial = func(ctx context.Context, r io.Reader, id, version, confirmedSHA string) (*frameworkv1.InstallApplicationResult, error) {
				out, err := d.installPackageStream(ctx, r, nil, id, version, confirmedSHA)
				if err != nil {
					return nil, err
				}
				return &frameworkv1.InstallApplicationResult{Application: d.appProto(out.App), Replaced: out.Replaced, PreviousVersion: out.PreviousVersion}, nil
			}
			web.DataDir = d.cfg.DataDir
			web.CatalogFixtureDir = d.cfg.CatalogFixtureDir
			web.CatalogPlatform = d.cfg.CatalogPlatform
			web.UserSettings = d.user
			web.Assets = d.assets
			web.Wifi = d.wifiMgr
			web.Bluetooth = d.bt
			web.Wakeword = d.wake
			web.SaveFalseDetection = d.saveFalseDetection
			d.web = web
			go func() {
				if err := web.Run(d.ctx); err != nil {
					d.logs.Errorf("webui", "", "server stopped: %v", err)
				}
			}()
		}
	} else if d.cfg.WebUIAddr != "" {
		d.logs.Warnf("webui", "", "HTTPS disabled: run `capsulad-cli auth init` (self-signed certificate + admin password)")
	}
	if d.cfg.DevAdminSocket != "" {
		d.adminSrv = d.startAdmin(d.cfg.DevAdminSocket)
	}

	d.seedDefaults()
	d.applySettings(d.user.Get())
	// The output loop is the only physical writer. Start it before the startup
	// introduction so its bounded lifetime is never spent before the first
	// tick: on a cold device, spawning the boot apps below can take long enough
	// to clip the fade-in or the whole introduction while the jingle still
	// plays. Every state the loop reads (resources, presentations, routing,
	// brightness) is already initialized here.
	go d.outputLoop()
	d.maybePlayStartupCue()
	d.startSystemApps()
	d.startBootApps()
	go d.runWifi()
	go d.watchBluetooth()
	go d.watchSettings()
	go d.autoBrightnessLoop()
	// Arm the hardware timer only after the daemon is serving: on a nowayout
	// driver an armed timer cannot be disarmed, so a startup failure must not
	// leave the board in a reset loop.
	// Start the retry loop first (it does not block): it cannot open
	// /dev/watchdog while the vendor still holds it, and the moment the vendor
	// exits it takes over.
	d.wd.Start(d.ctx)
	d.supersedeVendor()

	<-d.ctx.Done()
	d.shutdown()
	return nil
}

func (d *Daemon) startGRPC() error {
	if err := os.MkdirAll(filepath.Dir(d.cfg.SocketPath), 0o750); err != nil {
		return err
	}
	_ = os.Remove(d.cfg.SocketPath)
	lis, err := net.Listen("unix", d.cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", d.cfg.SocketPath, err)
	}
	// The cooperative threat model relies on unguessable run IDs plus peer
	// credentials, not socket-group ACLs; sandboxed apps use distinct UIDs and
	// would otherwise be unable to connect.
	if err := os.Chmod(d.cfg.SocketPath, 0o666); err != nil {
		d.logs.Warnf("daemon", "", "chmod socket: %v", err)
	}
	d.grpcLis = &grpcpeer.Listener{Listener: lis}
	d.grpcSrv = grpc.NewServer(
		grpc.MaxRecvMsgSize(8<<20),
		grpc.MaxSendMsgSize(8<<20),
	)
	d.registerServices(d.grpcSrv)
	go func() {
		if err := d.grpcSrv.Serve(d.grpcLis); err != nil {
			d.logs.Infof("daemon", "", "gRPC server stopped: %v", err)
		}
	}()
	d.logs.Infof("daemon", "", "framework socket %s", d.cfg.SocketPath)
	return nil
}

// localClientConn dials the daemon's own Unix socket for the Web UI, keeping
// the browser backend on the same API surface as every other client.
func (d *Daemon) localClientConn() *grpc.ClientConn {
	conn, err := grpc.NewClient("passthrough:///capsulad",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(internalTokenAuth{token: d.internalToken}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", d.cfg.SocketPath)
		}),
	)
	if err != nil {
		panic(err)
	}
	return conn
}

// internalTokenKey carries the daemon's per-boot internal-caller proof. Only
// conns created by localClientConn attach it; it is not a user credential and
// is never written to disk or logs.
const internalTokenKey = "capsulad-internal-token"

type internalTokenAuth struct{ token string }

func (a internalTokenAuth) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{internalTokenKey: a.token}, nil
}

// RequireTransportSecurity is false because the framework socket is a local
// Unix socket with filesystem permissions, not a network transport.
func (internalTokenAuth) RequireTransportSecurity() bool { return false }

func newInternalToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate internal caller token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// isInternalPeer reports whether ctx carries the current per-boot token. The
// comparison is constant time; a stale token from a previous daemon process is
// rejected even if the caller somehow learned it.
func (d *Daemon) isInternalPeer(ctx context.Context) bool {
	if d.internalToken == "" {
		return false
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	want := []byte(d.internalToken)
	for _, v := range md.Get(internalTokenKey) {
		if subtle.ConstantTimeCompare([]byte(v), want) == 1 {
			return true
		}
	}
	return false
}

// authorizeInternalBusCall gates routed calls to compiled-in system-app
// targets. A service the target app publicly declares through its manifest
// equivalent (registry interfaces) is reachable exactly like an installed
// app's declared interface; anyone can discover it through
// AppInterfaceService. Undeclared services remain denied, and caller identity
// is still resolved by the bus from the run ID and socket peer credentials.
func (d *Daemon) authorizeInternalBusCall(ctx context.Context, targetAppID, service string) error {
	if d.isInternalPeer(ctx) {
		return nil
	}
	if app, ok := d.reg.Get(targetAppID); ok {
		if _, declared := app.InterfacesFor(service); declared {
			return nil
		}
	}
	d.logs.Warnf("bus", "", "denied undeclared app-bus target %s/%s from an application connection", targetAppID, service)
	return status.Error(codes.PermissionDenied, "this app-bus service is not exposed to application callers")
}

// isSupervisedPID reports whether pid belongs to an external supervised run.
// Compiled-in runs share the daemon's PID and are therefore never matched;
// their callers prove identity with the internal token instead.
func (d *Daemon) isSupervisedPID(pid int) bool {
	_, ok := d.runForPID(pid)
	return ok
}

// runForPID resolves a process ID to the external supervised run that owns it.
// It is the single PID rule behind both caller identity and the app guards, so
// they can never disagree about which processes are applications.
//
// A compiled-in system app executes inside this process: its virtual run
// records the daemon's own PID, and so does every connection the daemon opens
// to its own socket. Matching a virtual run here would attribute the Web UI's
// administrator reads to whichever built-in was registered first, so only a
// non-virtual run can be found by PID. Built-in identities are explicit (run ID
// plus the per-boot internal token) and are resolved before this fallback.
func (d *Daemon) runForPID(pid int) (supervisor.Run, bool) {
	if pid <= 0 || pid == os.Getpid() || d.sup == nil {
		return supervisor.Run{}, false
	}
	for _, run := range d.sup.List("") {
		if !run.Virtual && run.PID == pid {
			return run, true
		}
	}
	return supervisor.Run{}, false
}

func (d *Daemon) shutdown() {
	d.closeOnce.Do(func() {
		close(d.closing)
		d.logs.Infof("daemon", "", "shutting down")
		if d.adminSrv != nil {
			d.adminSrv.Close()
		}
		if d.grpcSrv != nil {
			stopped := make(chan struct{})
			go func() { d.grpcSrv.GracefulStop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				d.grpcSrv.Stop()
			}
		}
		d.sup.Shutdown(5 * time.Second)
		<-d.micMuteDone
		// The boot introduction owns a system capture; release it through the
		// router before the presentation manager tears every stream down.
		d.stopStartupRing("shutdown")
		d.hideVolumeOSD()
		d.pres.CloseAll()
		d.audio.Close()
		d.wake.Close()
		d.input.Close()
		d.sysMedia.Close()
		if d.discovery != nil {
			_ = d.discovery.Close()
		}
		if d.mdns != nil {
			_ = d.mdns.Close()
		}
		if d.appControl != nil {
			d.appControl.Close()
		}
		d.bus.Close()
		if d.wifiMgr != nil {
			_ = d.wifiMgr.Close()
		}
		d.stopBluetoothStream()
		d.resetBluetoothRoutes()
		if d.bt != nil {
			_ = d.bt.Close()
		}
		if err := d.user.FlushMasterVolume(); err != nil {
			d.logs.Warnf("settings", "", "saving master volume at shutdown: %v", err)
		}
		if d.wd != nil {
			// disarm is a barrier and Wait covers an open or release that was
			// still in flight: the process must not exit between arming the
			// hardware timer and giving it an owner.
			d.wd.disarm()
			d.wd.Wait()
		}
		if d.pidPath != "" {
			_ = os.Remove(d.pidPath)
		}
		_ = d.dev.Close()
		d.cancel()
		_ = d.logs.Close()
	})
}

// --- resource catalog ------------------------------------------------------

func (d *Daemon) buildResources() {
	add := func(info *frameworkv1.ResourceInfo) {
		d.resources[info.ResourceId] = info
		d.resOrder = append(d.resOrder, info.ResourceId)
	}
	if d.resources == nil {
		d.resources = map[string]*frameworkv1.ResourceInfo{}
	}
	if seg := d.dev.Segment(); seg != nil {
		caps := seg.Caps()
		add(&frameworkv1.ResourceInfo{
			ResourceId: seg.ResourceID(), Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY,
			Routing:   frameworkv1.ResourceRouting_ROUTING_DEFAULT_WITH_CAPTURE,
			Available: true, BackendName: "backend.segment",
			Details: &frameworkv1.ResourceInfo_Segment{Segment: &frameworkv1.SegmentCapabilities{
				DigitCount: uint32(caps.DigitCount), SupportsColon: caps.SupportsColon,
				SupportsDecimalPoints: caps.SupportsDecimal,
			}},
		})
	}
	if ring := d.dev.Ring(); ring != nil {
		caps := ring.Caps()
		add(&frameworkv1.ResourceInfo{
			ResourceId: ring.ResourceID(), Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING,
			Routing:   frameworkv1.ResourceRouting_ROUTING_DEFAULT_WITH_CAPTURE,
			Available: true, BackendName: "backend.ring",
			Details: &frameworkv1.ResourceInfo_Ring{Ring: &frameworkv1.RingCapabilities{
				PixelCount: uint32(caps.PixelCount), SupportsRgb: caps.SupportsRGB,
			}},
		})
	}
	if indicator := d.dev.Indicator(); indicator != nil {
		caps := indicator.Caps()
		add(&frameworkv1.ResourceInfo{
			ResourceId: indicator.ResourceID(), Kind: frameworkv1.ResourceKind_RESOURCE_INDICATOR,
			Routing:   frameworkv1.ResourceRouting_ROUTING_CAPTURE_ONLY,
			Available: true, BackendName: "backend.indicator",
			Details: &frameworkv1.ResourceInfo_Indicator{Indicator: &frameworkv1.IndicatorCapabilities{
				SupportsRgb: caps.SupportsRGB,
			}},
		})
	}
	if touch := d.dev.Touch(); touch != nil {
		caps := touch.Caps()
		add(&frameworkv1.ResourceInfo{
			ResourceId: "touch.panel.main", Kind: frameworkv1.ResourceKind_RESOURCE_TOUCH,
			Routing:   frameworkv1.ResourceRouting_ROUTING_DEFAULT_WITH_CAPTURE,
			Available: true, BackendName: "backend.touch",
			Details: &frameworkv1.ResourceInfo_Touch{Touch: &frameworkv1.TouchCapabilities{
				PartialGesturesAvailable: caps.PartialGestures,
				FullRawAvailable:         caps.FullRaw,
				FullPanelAvailable:       caps.FullPanel,
				CoordinatesAvailable:     caps.Coordinates,
				PressureAvailable:        caps.Pressure,
				SemanticGestures:         append([]string(nil), caps.SemanticGestures...),
			}},
		})
	}
	if d.dev.Audio() != nil {
		add(&frameworkv1.ResourceInfo{
			ResourceId: "audio.input.microphone", Kind: frameworkv1.ResourceKind_RESOURCE_AUDIO_INPUT,
			Routing:   frameworkv1.ResourceRouting_ROUTING_SHARED_STREAMS,
			Available: true, BackendName: "backend.audio",
			Features: []string{"fanout", "preroll"},
		})
		add(&frameworkv1.ResourceInfo{
			ResourceId: "audio.output.speaker", Kind: frameworkv1.ResourceKind_RESOURCE_AUDIO_OUTPUT,
			Routing:   frameworkv1.ResourceRouting_ROUTING_SHARED_STREAMS,
			Available: true, BackendName: "backend.audio",
			Features: []string{"mixing", "ducking"},
		})
	}
	add(&frameworkv1.ResourceInfo{
		ResourceId: "role.voice_assistant", Kind: frameworkv1.ResourceKind_RESOURCE_VOICE_ASSISTANT_ROLE,
		Routing:   frameworkv1.ResourceRouting_ROUTING_DEFAULT_WITH_CAPTURE,
		Available: true, BackendName: "framework",
	})
	if sensors := d.dev.Sensors(); sensors != nil {
		for _, s := range sensors.List() {
			add(&frameworkv1.ResourceInfo{
				ResourceId: s.ID, Kind: frameworkv1.ResourceKind_RESOURCE_SENSOR,
				Routing:   frameworkv1.ResourceRouting_ROUTING_READ_ONLY,
				Available: true, BackendName: "backend.sensor", Features: []string{"unit:" + s.Unit},
			})
		}
	}
	for _, cap := range d.dev.Capabilities() {
		if cap.Status == backend.Unverified || cap.Status == backend.Partial {
			if info, ok := d.resources[resourceForSubsystem(cap.Subsystem)]; ok {
				info.Features = append(info.Features, "backend_"+strings.ToLower(string(cap.Status)))
			}
		}
	}
}

func resourceForSubsystem(subsystem string) string {
	switch subsystem {
	case "segment":
		return "display.segment.front"
	case "ring":
		return "light.ring.main"
	case "indicator":
		return "light.indicator.top"
	case "touch":
		return "touch.panel.main"
	case "audio":
		return "audio.input.microphone"
	default:
		return ""
	}
}

// --- helpers used by service handlers -------------------------------------

func (d *Daemon) platformProto() frameworkv1.TargetPlatform {
	switch d.dev.Platform() {
	case backend.PlatformSimulator:
		return frameworkv1.TargetPlatform_TARGET_PLATFORM_UNSPECIFIED
	case backend.PlatformRockchipStock:
		return frameworkv1.TargetPlatform_CAPSULA_MINI_ROCKCHIP_STOCK
	case backend.PlatformFatCapsulaStock:
		return frameworkv1.TargetPlatform_FAT_ROCKCHIP_STOCK
	case backend.PlatformAmlogicStock:
		return frameworkv1.TargetPlatform_CAPSULA_MINI_AMLOGIC_STOCK
	case backend.PlatformAmlogicAlpine:
		return frameworkv1.TargetPlatform_CAPSULA_MINI_AMLOGIC_ALPINE
	default:
		return frameworkv1.TargetPlatform_TARGET_PLATFORM_UNSPECIFIED
	}
}

func (d *Daemon) deviceInfo(bootID string) *frameworkv1.DeviceInfo {
	info := d.dev.Info()
	out := &frameworkv1.DeviceInfo{
		DeviceId: info.DeviceID, Model: info.Model, BoardRevision: info.BoardRevision,
		Soc: info.SoC, Kernel: info.Kernel, Firmware: info.Firmware,
		DaemonVersion: version.Version, BootId: bootID, TargetPlatform: d.platformProto(),
		HardwareSerial: d.hardwareSerial,
	}
	for _, cap := range d.dev.Capabilities() {
		out.SubsystemBackends = append(out.SubsystemBackends, &frameworkv1.BackendAvailability{
			Subsystem: cap.Subsystem, BackendId: cap.BackendID,
			Status: backendStatusProto(cap.Status), Detail: cap.Detail,
		})
	}
	if d.wd != nil && d.profile().Watchdog.StatusID != "" {
		st := d.wd.State()
		status := backend.Unavailable
		switch {
		case st.armed && st.healthy:
			status = backend.Available
		case st.armed, st.enabled:
			status = backend.Partial
		}
		detail := st.detail
		switch {
		case st.armed && st.healthy && st.timeout > 0:
			detail = fmt.Sprintf("%s armed, timeout %s; the framework feeds the hardware timer while the daemon makes progress instead of the vendor agent", st.path, st.timeout)
		case st.armed && !st.healthy:
			detail = fmt.Sprintf("%s armed but no longer fed; the board will reset: %s", st.path, st.detail)
		}
		out.SubsystemBackends = append(out.SubsystemBackends, &frameworkv1.BackendAvailability{
			Subsystem: "watchdog", BackendId: d.profile().Watchdog.StatusID,
			Status: backendStatusProto(status), Detail: detail,
		})
	}
	return out
}

func backendStatusProto(s backend.Status) frameworkv1.BackendStatus {
	switch s {
	case backend.Available:
		return frameworkv1.BackendStatus_BACKEND_AVAILABLE
	case backend.Partial:
		return frameworkv1.BackendStatus_BACKEND_PARTIAL
	case backend.Unverified:
		return frameworkv1.BackendStatus_BACKEND_UNVERIFIED
	default:
		return frameworkv1.BackendStatus_BACKEND_UNAVAILABLE
	}
}

func (d *Daemon) resourceList() []*frameworkv1.ResourceInfo {
	out := make([]*frameworkv1.ResourceInfo, 0, len(d.resOrder))
	for _, id := range d.resOrder {
		out = append(out, d.resources[id])
	}
	return out
}

func (d *Daemon) installedApp(appID string) (*registry.App, bool) {
	return d.reg.Get(appID)
}

func (d *Daemon) manifestSchema(appID string) (*settings.ManifestSchema, bool) {
	app, ok := d.reg.Get(appID)
	if !ok {
		return nil, false
	}
	schema := &settings.ManifestSchema{AppID: appID}
	for _, s := range app.Manifest.Settings {
		def := settings.SchemaSetting{Key: s.Key, Type: s.Type, Required: s.Required}
		if s.Default != nil {
			if raw, err := manifest.ValueJSON(s.Default); err == nil {
				def.DefaultJSON = raw
			}
		}
		schema.Settings = append(schema.Settings, def)
	}
	return schema, true
}

func (d *Daemon) validateUserSettings(v settings.UserSettings, changed []string) error {
	whole := len(changed) == 0
	if whole || ownsUpdateField(changed, "default_app_by_resource") {
		for resourceID, appID := range v.DefaultAppByResource {
			info, ok := d.resources[resourceID]
			if !ok {
				return fmt.Errorf("unknown resource %s", resourceID)
			}
			if info.Kind != frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY && info.Kind != frameworkv1.ResourceKind_RESOURCE_LED_RING {
				return fmt.Errorf("resource %s does not accept a default application", resourceID)
			}
			if appID == "" {
				continue
			}
			if _, ok := d.reg.Get(appID); !ok {
				return fmt.Errorf("application %s is not installed", appID)
			}
		}
	}
	if (whole || ownsUpdateField(changed, "default_assistant_app_id")) && v.DefaultAssistantAppID != "" {
		if _, ok := d.reg.Get(v.DefaultAssistantAppID); !ok {
			return fmt.Errorf("assistant application %s is not installed", v.DefaultAssistantAppID)
		}
	}
	return nil
}

func (d *Daemon) wakeModelsProto() []*frameworkv1.WakewordModelInfo {
	models := d.wake.Models()
	out := make([]*frameworkv1.WakewordModelInfo, 0, len(models))
	for _, m := range models {
		info := &frameworkv1.WakewordModelInfo{
			ModelId: m.ID, DisplayName: m.DisplayName, Language: m.Language,
			EngineId: m.EngineID, Available: m.Available,
			Enabled: m.Enabled, AppId: m.AppID, Detail: m.Detail,
		}
		// The recorded gate certificate, when the artifact has one. The browser
		// displays these numbers; it never recomputes them.
		if m.Gate != nil {
			info.Metrics = gateMetricsProto(m.Gate.Splits)
			info.Threshold = float32(m.Gate.Threshold)
		}
		out = append(out, info)
	}
	return out
}

// webUIPorts returns the configured Web UI port as a listener reservation.
// An unparseable or empty address reserves nothing; the daemon simply has no
// Web UI listener to protect.
func webUIPorts(addr string) []int {
	if addr == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return nil
	}
	return []int{n}
}
