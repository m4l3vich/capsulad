package install

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/release"
)

type recordedCall struct {
	Args  []string
	Stdin string
}

type recordedPush struct {
	Local  string
	Remote string
}

type fakeDevice struct {
	t                   *testing.T
	calls               []recordedCall
	pushes              []recordedPush
	connects            int
	certPEM             []byte
	deployLog           string
	deployLogSeq        []string
	deployLogCalls      int
	authInitExit        int
	authSetExit         int
	installedVer        string
	authScheme          string
	verifyExit          int
	migrateExit         int
	noMigrateCLI        bool
	noBase64CLI         bool
	noRearmCue          bool
	startupSoundMissing bool
	certPresent         bool
	sessionPresent      bool
	sessionJSON         string
	wifiConnect         bool
	connectSSID         string
	authStatus          string
	installed           []string
	installFail         map[string]device.Result
	settingsFail        map[string]bool
	settingsJSON        string
	serial              string
	addr                string
	clock               int64
	clockSetExit        int
	clockReadExit       int
	clockReads          int
	clockReadFailAt     int
	clockNoSet          bool
	legacyRoot          bool
	discardArchive      bool
	launchFail          bool
	rebootOnLaunch      bool
	logMissing          bool
	lockPresent         bool
	lockOwner           string
	deployScript        string
}

func newFakeDevice(t *testing.T, certPEM []byte) *fakeDevice {
	return &fakeDevice{
		t:              t,
		certPEM:        certPEM,
		deployLog:      "capsulad deploy: installing\nexit=0\n",
		sessionPresent: true,
		sessionJSON:    `{"session":"sess-1","secret":"sec-1"}`,
		authStatus:     "admin password set: false\n",
		certPresent:    true,
		installFail:    map[string]device.Result{},
		settingsFail:   map[string]bool{},
		serial:         "RK3308-TEST-SERIAL",
		addr:           "192.168.1.20:5555",
	}
}

func (f *fakeDevice) Addr() string { return f.addr }
func (f *fakeDevice) Kind() string { return "adb" }
func (f *fakeDevice) Close() error { return nil }

func (f *fakeDevice) Connect(ctx context.Context) error {
	f.connects++
	return nil
}

func (f *fakeDevice) Push(ctx context.Context, local, remote string) error {
	if _, err := os.Stat(local); err != nil {
		f.t.Fatalf("push of %s: local file missing: %v", remote, err)
	}
	f.pushes = append(f.pushes, recordedPush{Local: local, Remote: remote})
	if strings.HasPrefix(remote, device.RemoteInstallDir+"/deploy-") && strings.HasSuffix(remote, ".sh") {
		body, err := os.ReadFile(local)
		if err != nil {
			f.t.Fatal(err)
		}
		f.deployScript = string(body)
	}
	return nil
}

func (f *fakeDevice) Run(ctx context.Context, cmd device.Command) (device.Result, error) {
	f.calls = append(f.calls, recordedCall{Args: append([]string(nil), cmd.Args...), Stdin: string(cmd.Stdin)})
	out := func(s string) (device.Result, error) {
		return device.Result{Stdout: []byte(s)}, nil
	}
	if len(cmd.Args) == 0 {
		f.t.Fatal("empty command")
	}

	if cmd.Args[0] == "sh" && len(cmd.Args) >= 3 && cmd.Args[1] == "-c" {
		script := cmd.Args[2]
		switch {
		case strings.Contains(script, "capsulad-installer: claim deployment lock"):
			if f.lockOwner != "" {
				return device.Result{ExitCode: 75, Stderr: []byte("the device deployment lock is held by " + f.lockOwner + "; wait for it to finish")}, nil
			}
			for _, line := range strings.Split(script, "\n") {
				if strings.HasPrefix(line, "OWNER=") {
					f.lockOwner = strings.TrimPrefix(line, "OWNER=")
					f.lockPresent = true
					break
				}
			}
			return device.Result{}, nil
		case strings.Contains(script, "capsulad-installer: read deployment lock owner"):
			if !f.lockPresent {
				return device.Result{Stdout: []byte("absent")}, nil
			}
			return device.Result{Stdout: []byte("present:" + f.lockOwner)}, nil
		case strings.Contains(script, "capsulad-installer: release deployment lock"):
			f.lockPresent = false
			f.lockOwner = ""
			return device.Result{}, nil
		case strings.Contains(script, "capsulad-installer: clean deployment attempt"):
			f.lockPresent = false
			f.lockOwner = ""
			return device.Result{}, nil
		case strings.Contains(script, "tar -cf -"):
			if cmd.Stdout == nil {
				f.t.Fatal("backup tar has no stdout sink")
			}
			cmd.Stdout.Write(backupTar(f.t))
			if cmd.Stderr != nil {
				cmd.Stderr.Write([]byte(device.BackupSentinel + "\n"))
			}
			return device.Result{}, nil
		case strings.Contains(script, "printf 'canonical"):
			if f.legacyRoot {
				return out("migrate\n")
			}
			return out("canonical\n")
		case strings.Contains(script, "mkdir -p"):
			return device.Result{}, nil
		}
		f.t.Fatalf("unexpected shell script: %s", script)
	}

	switch cmd.Args[0] {
	case "date":
		if len(cmd.Args) == 3 {
			f.clockReads++
			if f.clockReadFailAt == f.clockReads {
				return device.Result{ExitCode: 1}, nil
			}
			return device.Result{ExitCode: f.clockReadExit, Stdout: []byte(strconv.FormatInt(f.clock, 10) + "\n")}, nil
		}
		if f.clockSetExit != 0 {
			return device.Result{ExitCode: f.clockSetExit}, nil
		}
		if !f.clockNoSet {
			f.clock, _ = strconv.ParseInt(strings.TrimPrefix(cmd.Args[3], "@"), 10, 64)
		}
		return device.Result{}, nil
	case "test":
		if len(cmd.Args) >= 3 && cmd.Args[1] == "-e" && strings.HasSuffix(cmd.Args[2], "security/server.crt") {
			if f.certPresent && len(f.certPEM) > 0 {
				return device.Result{}, nil
			}
			return device.Result{ExitCode: 1}, nil
		}
		if len(f.certPEM) == 0 {
			return device.Result{ExitCode: 1}, nil
		}
		return device.Result{}, nil
	case "cat":
		p := cmd.Args[1]
		switch {
		case p == "/etc/os-release":
			return out("ID=buildroot\nNAME=\"Buildroot\"\n")
		case strings.Contains(p, "device-tree/compatible"):
			return out("rockchip,rk3308-capsula-mini\x00")
		case p == "/proc/device-tree/serial-number":
			return out(f.serial + "\x00")
		case strings.HasPrefix(p, device.RemoteInstallDir+"/deploy-") && strings.HasSuffix(p, ".log"):
			if f.logMissing {
				return device.Result{ExitCode: 1, Stderr: []byte("cat: can't open '" + p + "': No such file or directory")}, nil
			}
			if len(f.deployLogSeq) > 0 {
				i := f.deployLogCalls
				if i >= len(f.deployLogSeq) {
					i = len(f.deployLogSeq) - 1
				}
				f.deployLogCalls++
				return out(f.deployLogSeq[i])
			}
			return out(f.deployLog)
		case strings.HasSuffix(p, "/security/server.crt"):
			return out(string(f.certPEM))
		case p == "/data/voice-agent/session.json":
			if !f.sessionPresent {
				return device.Result{ExitCode: 1, Stderr: []byte("No such file or directory")}, nil
			}
			return out(f.sessionJSON)
		}
		f.t.Fatalf("unexpected cat %s", p)
	case "uname":
		return out("aarch64\n")
	case "hostname":
		return out("capsula-mini\n")
	case "getprop", "devinfo":
		return out("")
	case "stat":
		return device.Result{ExitCode: 127, Stderr: []byte("stat: not found")}, nil
	case "wc":
		return out("6 /data/capsdemo/capsulad\n")
	case "df":
		return out("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/root 1000000 400000 552000 43% /data\n")
	case "chmod", "touch", "rm", "mkdir":
		return device.Result{}, nil
	case "start-stop-daemon", "setsid":
		if f.launchFail {
			return device.Result{}, fmt.Errorf("transport lost while acknowledging the launch")
		}
		if f.rebootOnLaunch {
			// A reboot clears tmpfs: the detached worker, its log and the
			// device-wide lock are all gone when adb answers again.
			f.lockPresent = false
			f.lockOwner = ""
			f.logMissing = true
		}
		return device.Result{}, nil
	}

	if strings.Contains(filepath.Base(cmd.Args[0]), "capsulad-cli") {
		return f.cli(cmd)
	}
	f.t.Fatalf("unexpected command: %v", cmd.Args)
	return device.Result{}, nil
}

func (f *fakeDevice) cli(cmd device.Command) (device.Result, error) {
	args := cmd.Args
	if len(args) == 2 && args[1] == "version" {
		return device.Result{Stdout: []byte("capsulad-cli " + f.installedVer + " (sdk 1.0)\n")}, nil
	}
	if len(args) == 2 && args[1] == "-h" {
		if f.noMigrateCLI {
			return device.Result{Stderr: []byte("usage: capsulad-cli auth <init|set-password|key|status>\n")}, nil
		}
		help := "usage: capsulad-cli auth verify-password -password-stdin\n       capsulad-cli auth migrate-password -password-stdin\n"
		if !f.noBase64CLI {
			help += "       -password-stdin-base64\n"
		}
		return device.Result{Stderr: []byte(help)}, nil
	}
	if len(args) == 3 && args[1] == "deploy" && args[2] == "-h" {
		help := "  -migrate-capsdemo\n    migrate a reviewed stock /data/capsdemo installation and restore its original S99btctl.sh\n"
		if f.discardArchive {
			help += "  -discard-staged-archive\n"
		}
		if !f.noRearmCue {
			help += "  -rearm-startup-cue\n"
		}
		return device.Result{Stderr: []byte(help)}, nil
	}
	// cli -data-dir DIR subcommand...
	i := 0
	for i < len(args) && args[i] != "-data-dir" {
		i++
	}
	if i+1 >= len(args) {
		f.t.Fatalf("CLI command without -data-dir: %v", args)
	}
	tail := args[i+2:]
	if len(tail) == 0 {
		f.t.Fatalf("CLI command without a subcommand: %v", args)
	}
	has := func(word string) bool {
		for _, a := range tail {
			if a == word {
				return true
			}
		}
		return false
	}
	switch {
	case has("auth") && has("status"):
		out := f.authStatus
		if f.authScheme != "" {
			out += "password scheme: " + f.authScheme + "\n"
		}
		return device.Result{Stdout: []byte(out)}, nil
	case has("verify-password") && has("-h"):
		if f.noMigrateCLI {
			return device.Result{ExitCode: 1, Stderr: []byte("unknown auth command\n")}, nil
		}
		help := "  -password-stdin\n    read the password from stdin\n"
		if !f.noBase64CLI {
			help += "  -password-stdin-base64\n    read one base64 line\n"
		}
		return device.Result{Stdout: []byte(help)}, nil
	case has("migrate-password") && has("-h"):
		if f.noMigrateCLI {
			return device.Result{ExitCode: 1, Stderr: []byte("unknown auth command\n")}, nil
		}
		help := "  -password-stdin\n    read the password from stdin\n"
		if !f.noBase64CLI {
			help += "  -password-stdin-base64\n    read one base64 line\n"
		}
		return device.Result{Stdout: []byte(help)}, nil
	case has("auth") && has("verify-password"):
		return device.Result{ExitCode: f.verifyExit, Stderr: []byte("verification failed")}, nil
	case has("auth") && has("migrate-password"):
		if f.migrateExit == 0 {
			f.authScheme = SchemePBKDF2SHA256
		}
		return device.Result{ExitCode: f.migrateExit, Stderr: []byte("migration failed")}, nil
	case has("auth") && has("init"):
		return device.Result{ExitCode: f.authInitExit, Stderr: []byte("auth failed")}, nil
	case has("auth") && has("set-password"):
		if f.authSetExit == 0 {
			f.authScheme = SchemePBKDF2SHA256
		}
		return device.Result{ExitCode: f.authSetExit, Stderr: []byte("set-password failed")}, nil
	case has("cert") && has("init"):
		f.certPresent = true
		return device.Result{Stdout: []byte("certificate created\n")}, nil
	case has("wifi") && has("status"):
		if f.wifiConnect {
			ssid := f.connectSSID
			if ssid == "" {
				ssid = "Home"
			}
			return device.Result{Stdout: []byte(fmt.Sprintf(`{"wifi":{"available":true,"state":"connected","ssid":%q,"ip_address":"192.168.1.21","scan_supported":true}}`, ssid))}, nil
		}
		return device.Result{Stdout: []byte(`{"wifi":{"available":true,"state":"disconnected","ap_active":true,"ap_ssid":"Capsula-Setup","ap_address":"192.168.4.1","ap_portal_url":"http://192.168.4.1","ap_password_hint":"on the label","scan_supported":true}}`)}, nil
	case has("wifi") && has("scan"):
		return device.Result{Stdout: []byte(`{"message":"scan complete","results":[
			{"ssid":"Home","security":"wpa2","signal_dbm":-70,"frequency_mhz":2412,"connected":false},
			{"ssid":"Home","security":"wpa2","signal_dbm":-45,"frequency_mhz":5180,"connected":false},
			{"ssid":"Cafe","security":"","signal_dbm":-60,"frequency_mhz":2412,"connected":false}
		],"wifi":{"state":"disconnected","scan_supported":true}}`)}, nil
	case has("wifi") && has("connect"):
		f.wifiConnect = true
		for i := 0; i+1 < len(tail); i++ {
			if tail[i] == "connect" {
				f.connectSSID = tail[i+1]
				break
			}
		}
		return device.Result{Stdout: []byte(`{"message":"connecting","wifi":{"state":"connecting","scan_supported":true}}`)}, nil
	case has("app") && has("install"):
		remote := ""
		for i := range tail {
			if tail[i] == "install" && i+1 < len(tail) {
				remote = tail[i+1]
				break
			}
		}
		id := appIDFromArchive(remote)
		if failure, ok := f.installFail[id]; ok {
			return failure, nil
		}
		f.installed = append(f.installed, id)
		return device.Result{Stdout: []byte("installed " + id + "\n")}, nil
	case has("app") && has("list"):
		var b strings.Builder
		for _, id := range f.installed {
			fmt.Fprintf(&b, "%s  Display Name  0.1.0  quickjs\n", id)
		}
		return device.Result{Stdout: []byte(b.String())}, nil
	case has("-json") && has("settings") && has("show"):
		return device.Result{Stdout: []byte(f.settingsJSON)}, nil
	case has("settings") && has("startup-sound"):
		if f.startupSoundMissing {
			return device.Result{ExitCode: 1, Stderr: []byte("unknown settings command\n")}, nil
		}
		return device.Result{Stdout: []byte("ok\n")}, nil
	case has("settings"):
		for key, fail := range f.settingsFail {
			if fail && has(key+"@-") {
				return device.Result{ExitCode: 1, Stderr: []byte("settings failed for a secret value")}, nil
			}
		}
		return device.Result{Stdout: []byte("ok\n")}, nil
	}
	f.t.Fatalf("unexpected CLI command: %v", args)
	return device.Result{}, nil
}

func backupTar(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range []struct{ name, body string }{
		{"data/lost+found", "excluded"},
		{"data/voice-agent/session.json", `{"session":"x"}`},
		{"etc/init.d/S99btctl.sh", "# hook"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func appIDFromArchive(remote string) string {
	base := filepath.Base(remote)
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".gz"), ".tar")
	if i := strings.LastIndex(base, "-"); i > 0 {
		return base[:i]
	}
	return base
}

type flowFixture struct {
	inst    *Installer
	dev     *fakeDevice
	root    string
	server  *httptest.Server
	config  string
	release *release.Manifest
}

func TestStockBundleBootPair(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"legacy", map[string]string{"boot/S99btctl.sh": "old"}, false},
		{"service only", map[string]string{"boot/S99capsulad.sh": "service"}, false},
		{"pair", map[string]string{"boot/S99capsulad.sh": "service", "boot/S99sysmon.sh": "dispatcher"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := filepath.Join(t.TempDir(), "bundle.tar.gz")
			makeBundle(t, bundle, tc.files)
			got, err := stockBundleHasBootPair(bundle)
			if err != nil || got != tc.want {
				t.Fatalf("stockBundleHasBootPair = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func newFlowFixture(t *testing.T, withCLI bool, appIDs ...string) *flowFixture {
	t.Helper()
	return newPlatformFlowFixture(t, device.PlatformRockchipStock, withCLI, appIDs...)
}

func newPlatformFlowFixture(t *testing.T, platform device.Platform, withCLI bool, appIDs ...string) *flowFixture {
	t.Helper()
	root := t.TempDir()
	bundleFiles := map[string]string{"capsulad": "daemon", "boot/S99capsulad.sh": "hook", "boot/S99sysmon.sh": "dispatcher"}
	if withCLI {
		bundleFiles["capsulad-cli"] = "cli-bytes"
	}
	makeBundle(t, filepath.Join(root, string(platform), "deploy-bundle.tar.gz"), bundleFiles)
	for _, id := range appIDs {
		makeBundle(t, filepath.Join(root, string(platform), "apps", id+"-0.1.0.tar.gz"), map[string]string{"manifest.toml": "id=\"" + id + "\""})
	}
	m, err := release.DiscoverLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HealthPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	dev := newFakeDevice(t, certPEM)
	configDir := filepath.Join(t.TempDir(), "capsulad-installer")
	inst, err := New(dev, release.NewLocalProvider(root, m), platform, configDir)
	if err != nil {
		t.Fatal(err)
	}
	inst.HealthBaseURL = srv.URL
	inst.HealthTimeout = 5 * time.Second
	inst.ReconnectWindow = 5 * time.Second
	inst.Sleep = func(context.Context, time.Duration) error { return nil }
	return &flowFixture{inst: inst, dev: dev, root: root, server: srv, config: inst.ConfigDir, release: m}
}

type wantCall struct {
	desc  string
	match func(recordedCall) bool
}

func firstArgIs(c recordedCall, name string) bool {
	return len(c.Args) > 0 && c.Args[len(c.Args)-1] != "" && c.Args[0] == name
}

func cliHas(c recordedCall, words ...string) bool {
	if len(c.Args) == 0 || !strings.Contains(filepath.Base(c.Args[0]), "capsulad-cli") {
		return false
	}
	joined := " " + strings.Join(c.Args, " ") + " "
	for _, w := range words {
		if !strings.Contains(joined, " "+w+" ") {
			return false
		}
	}
	return true
}

func assertOrder(t *testing.T, calls []recordedCall, wants []wantCall) {
	t.Helper()
	next := 0
	var found []string
	for _, c := range calls {
		if next >= len(wants) {
			break
		}
		if wants[next].match(c) {
			found = append(found, wants[next].desc)
			next++
		}
	}
	if next != len(wants) {
		var all []string
		for _, c := range calls {
			all = append(all, strings.Join(c.Args, " "))
		}
		t.Fatalf("command sequence is incomplete: found %v, missing %q\ncalls:\n%s",
			found, wants[next].desc, strings.Join(all, "\n"))
	}
}

func TestFakeFlowStockHappyPath(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon", "org.capsulad.marusia")
	ctx := context.Background()
	password := "generated-Password-1234"
	passphrase := "wifi-passphrase-value"

	det, err := device.ConnectAndDetect(ctx, fx.dev)
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if det.Platform != device.PlatformRockchipStock || det.Arch != "aarch64" {
		t.Fatalf("detection = %+v", det)
	}
	if err := device.CheckFirmware(device.FirmwareStock, det.Platform); err != nil {
		t.Fatal(err)
	}

	auth, err := fx.inst.AuthStatus(ctx)
	if err != nil || auth.Configured || !auth.Known {
		t.Fatalf("pre-existing auth = %+v, %v", auth, err)
	}
	hostname := fx.inst.Hostname(ctx)
	if hostname != "capsula-mini" {
		t.Fatalf("hostname = %q", hostname)
	}

	backup, err := fx.inst.Backup(ctx, fx.dev.Addr())
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if _, err := os.Stat(backup.Path); err != nil {
		t.Fatalf("backup file: %v", err)
	}
	if _, err := os.Stat(backup.ManifestPath); err != nil {
		t.Fatalf("backup manifest: %v", err)
	}
	if backup.Entries == 0 || backup.Bytes == 0 {
		t.Fatalf("backup = %+v", backup)
	}
	if !strings.Contains(backup.Path, filepath.Join("capsulad-installer", "backups")) {
		t.Fatalf("backup path = %q", backup.Path)
	}

	space, err := fx.inst.PreflightStock(ctx)
	if err != nil {
		t.Fatalf("stock preflight: %v", err)
	}
	if !space.OK || space.ReserveBytes != StockDeployReserveBytes {
		t.Fatalf("stock preflight = %+v", space)
	}
	if space.StagedDaemon != 6 {
		t.Fatalf("staged daemon size = %d", space.StagedDaemon)
	}
	if space.RequiredBytes != StockDeployReserveBytes {
		t.Fatalf("fresh-device requirement = %d", space.RequiredBytes)
	}
	if space.InstalledDaemon != 6 {
		t.Fatalf("installed daemon size = %d", space.InstalledDaemon)
	}

	dep, err := fx.inst.Deploy(ctx, func(ctx context.Context) error {
		return fx.inst.ApplyPassword(ctx, password, hostname, fx.dev.Addr())
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if dep.Exit != 0 || dep.Unconfirmed || !dep.CredentialsApplied {
		t.Fatalf("deploy result = %+v", dep)
	}
	fp, err := fx.inst.WaitHealthy(ctx)
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if fp == "" {
		t.Fatal("empty certificate fingerprint")
	}

	status, err := fx.inst.WiFiStatus(ctx)
	if err != nil {
		t.Fatalf("wifi status: %v", err)
	}
	if status.Connected() {
		t.Fatalf("fixture should start disconnected: %+v", status)
	}
	if !status.APActive || status.APSSID == "" || status.APPasswordHint == "" || status.APPortalURL == "" {
		t.Fatalf("setup AP details were not parsed: %+v", status)
	}
	nets, err := fx.inst.WiFiScan(ctx)
	if err != nil {
		t.Fatalf("wifi scan: %v", err)
	}
	if len(nets) != 2 || nets[0].SSID != "Home" || nets[0].SignalDBM != -45 {
		t.Fatalf("networks = %+v", nets)
	}
	security := SecurityMode(nets[0].Security)
	w, err := fx.inst.WiFiConnect(ctx, "Home", security, passphrase)
	if err != nil {
		t.Fatalf("wifi connect: %v", err)
	}
	if !w.Connected() || w.IPAddress == "" {
		t.Fatalf("wifi after connect = %+v", w)
	}

	results, err := fx.inst.InstallApps(ctx, map[string]bool{
		"org.capsulad.simon":   true,
		"org.capsulad.marusia": true,
	})
	if err != nil {
		t.Fatalf("install apps: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %+v", results)
	}
	for _, r := range results {
		if r.Status != "installed" {
			t.Fatalf("%s: %+v", r.ID, r)
		}
	}

	mr, err := fx.inst.Marusia(ctx, "")
	if err != nil {
		t.Fatalf("marusia: %v", err)
	}
	if !mr.Migrated || mr.TokenSet {
		t.Fatalf("marusia = %+v", mr)
	}
	var migrations []recordedCall
	for _, c := range fx.dev.calls {
		if cliHas(c, "settings", "app", "org.capsulad.marusia", "session_id@-") ||
			cliHas(c, "settings", "app", "org.capsulad.marusia", "session_secret@-") {
			migrations = append(migrations, c)
		}
	}
	if len(migrations) != 2 {
		t.Fatalf("migration commands = %d", len(migrations))
	}
	for _, c := range migrations {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "sess-1") || strings.Contains(joined, "sec-1") {
			t.Fatalf("migrated secret appeared in argv: %v", c.Args)
		}
	}
	if migrations[0].Stdin != "sess-1\n" || migrations[1].Stdin != "sec-1\n" {
		t.Fatalf("migration stdins = %q, %q", migrations[0].Stdin, migrations[1].Stdin)
	}

	// Secrets never reach argv; they travel on stdin.
	for _, c := range fx.dev.calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, password) {
			t.Fatalf("admin password appeared in argv: %v", c.Args)
		}
		if strings.Contains(joined, passphrase) {
			t.Fatalf("Wi-Fi passphrase appeared in argv: %v", c.Args)
		}
	}
	authInit := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "init", "-password-stdin")
	})
	if authInit == nil || authInit.Stdin != password+"\n" {
		t.Fatalf("auth init stdin = %q", authInitStdin(authInit))
	}
	authSet := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "set-password", "-password-stdin")
	})
	if authSet == nil || authSet.Stdin != password+"\n" {
		t.Fatalf("auth set-password stdin = %q", authInitStdin(authSet))
	}
	connect := findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "wifi", "connect") })
	if connect == nil || connect.Stdin != passphrase+"\n" {
		t.Fatalf("wifi connect stdin = %q", connect.Stdin)
	}
	if !strings.Contains(strings.Join(connect.Args, " "), "wifi connect Home -password-stdin -security wpa2") {
		t.Fatalf("wifi connect args = %v", connect.Args)
	}

	// Pushes: bundle, device CLI, deploy script — in that order.
	if len(fx.dev.pushes) < 3 {
		t.Fatalf("pushes = %+v", fx.dev.pushes)
	}
	if !strings.HasPrefix(filepath.Base(fx.dev.pushes[0].Remote), "bundle-") ||
		!strings.HasSuffix(fx.dev.pushes[0].Remote, ".tar.gz") {
		t.Fatalf("first push = %+v", fx.dev.pushes[0])
	}
	if !strings.Contains(filepath.Base(fx.dev.pushes[1].Remote), "capsulad-cli-") {
		t.Fatalf("second push = %+v", fx.dev.pushes[1])
	}
	if !strings.HasPrefix(filepath.Base(fx.dev.pushes[2].Remote), "deploy-") ||
		!strings.HasSuffix(fx.dev.pushes[2].Remote, ".sh") {
		t.Fatalf("third push = %+v", fx.dev.pushes[2])
	}

	assertOrder(t, fx.dev.calls, []wantCall{
		{"read os-release", func(c recordedCall) bool { return firstArgIs(c, "cat") && c.Args[1] == "/etc/os-release" }},
		{"read compatible", func(c recordedCall) bool { return firstCallHas(c, "cat", "compatible") }},
		{"auth status before changes", func(c recordedCall) bool { return cliHas(c, "auth", "status") }},
		{"backup tar stream", func(c recordedCall) bool { return c.Args[0] == "sh" && strings.Contains(c.Args[2], "tar -cf -") }},
		{"installed daemon size", func(c recordedCall) bool { return callHas(c, "stat", "/data/capsulad/capsulad") }},
		{"installed size fallback", func(c recordedCall) bool { return callHas(c, "wc", "/data/capsulad/capsulad") }},
		{"data filesystem space", func(c recordedCall) bool { return callHas(c, "df", "/data") }},
		{"remote mkdir", func(c recordedCall) bool { return c.Args[0] == "sh" && strings.Contains(c.Args[2], "mkdir -p") }},
		{"auth init before launch", func(c recordedCall) bool { return cliHas(c, "auth", "init", "-password-stdin") }},
		{"auth set-password before launch", func(c recordedCall) bool {
			return cliHas(c, "auth", "set-password", "-password-stdin")
		}},
		{"clear previous deploy log", func(c recordedCall) bool {
			return c.Args[0] == "rm" && strings.Contains(strings.Join(c.Args, " "), "deploy-") && strings.Contains(strings.Join(c.Args, " "), ".log")
		}},
		{"detached launch", func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }},
		{"deploy log", func(c recordedCall) bool {
			return firstArgIs(c, "cat") && strings.HasSuffix(c.Args[1], ".log")
		}},
		{"read device certificate", func(c recordedCall) bool {
			return firstArgIs(c, "cat") && strings.HasSuffix(c.Args[1], "security/server.crt")
		}},
		{"wifi status", func(c recordedCall) bool {
			return cliHas(c, "wifi", "status") && c.Args[0] == "/data/capsulad/capsulad-cli"
		}},
		{"wifi scan", func(c recordedCall) bool { return cliHas(c, "wifi", "scan") }},
		{"wifi connect", func(c recordedCall) bool { return cliHas(c, "wifi", "connect") }},
		{"install marusia", func(c recordedCall) bool {
			return strings.Join(c.Args, " ") == "/data/capsulad/capsulad-cli -data-dir /data/capsulad app install /tmp/capsulad-installer/apps/org.capsulad.marusia-0.1.0.tar.gz -allow-unattested"
		}},
		{"list after marusia", func(c recordedCall) bool { return cliHas(c, "app", "list") }},
		{"install simon", func(c recordedCall) bool {
			return cliHas(c, "app", "install", "-allow-unattested") && strings.Contains(strings.Join(c.Args, " "), "org.capsulad.simon")
		}},
		{"list after simon", func(c recordedCall) bool { return cliHas(c, "app", "list") }},
		{"read stock session", func(c recordedCall) bool {
			return firstArgIs(c, "cat") && c.Args[1] == "/data/voice-agent/session.json"
		}},
		{"migrate session", func(c recordedCall) bool {
			return cliHas(c, "settings", "app", "org.capsulad.marusia", "session_id@-")
		}},
	})
}

func TestStartupSoundUsesTheInstalledCLI(t *testing.T) {
	fx := newFlowFixture(t, true)
	for snapshot, want := range map[string]bool{
		`{"values":{"startup_sound_enabled":true}}`: true,
		`{"values":{}}`:                             false,
		``:                                          false,
	} {
		fx.dev.settingsJSON = snapshot
		if got := fx.inst.StartupSoundEnabled(context.Background()); got != want {
			t.Fatalf("startup sound for %q = %v, want %v", snapshot, got, want)
		}
	}
	if err := fx.inst.SetStartupSound(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "settings", "startup-sound", "on")
	}) == nil {
		t.Fatal("startup jingle keep preference was not sent")
	}
	if err := fx.inst.SetStartupSound(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "settings", "startup-sound", "off")
	}) == nil {
		t.Fatal("startup jingle disable preference was not sent")
	}
}

func TestDeployLogIsEmittedOnlyOncePerLine(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.deployLogSeq = []string{
		"capsulad deploy: installing\n",
		"capsulad deploy: installing\ninstalled app org.capsulad.simon (1.1.0)\n",
		"capsulad deploy: installing\ninstalled app org.capsulad.simon (1.1.0)\nexit=0\n",
	}
	var logs []string
	fx.inst.Log = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	if _, err := fx.inst.Deploy(context.Background(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	text := strings.Join(logs, "\n")
	if got := strings.Count(text, "capsulad deploy: installing"); got != 1 {
		t.Fatalf("first line emitted %d times:\n%s", got, text)
	}
	if got := strings.Count(text, "installed app org.capsulad.simon"); got != 1 {
		t.Fatalf("second line emitted %d times:\n%s", got, text)
	}
}

func firstCallHas(c recordedCall, first, contains string) bool {
	return len(c.Args) > 1 && c.Args[0] == first && strings.Contains(c.Args[1], contains)
}

// callHas matches the command name and every substring anywhere in the argv.
func callHas(c recordedCall, first string, contains ...string) bool {
	if len(c.Args) == 0 || c.Args[0] != first {
		return false
	}
	joined := " " + strings.Join(c.Args, " ") + " "
	for _, s := range contains {
		if !strings.Contains(joined, s) {
			return false
		}
	}
	return true
}

func findCall(calls []recordedCall, match func(recordedCall) bool) *recordedCall {
	for i := range calls {
		if match(calls[i]) {
			return &calls[i]
		}
	}
	return nil
}

func authInitStdin(c *recordedCall) string {
	if c == nil {
		return "<missing>"
	}
	return c.Stdin
}

func TestFakeFlowOpenNetwork(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	w, err := fx.inst.WiFiConnect(context.Background(), "Cafe", "open", "")
	if err != nil {
		t.Fatalf("open wifi connect: %v", err)
	}
	if !w.Connected() || w.SSID != "Cafe" {
		t.Fatalf("wifi after open connect = %+v", w)
	}
	connect := findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "wifi", "connect") })
	if connect == nil {
		t.Fatal("no connect command")
	}
	joined := " " + strings.Join(connect.Args, " ") + " "
	if !strings.Contains(joined, " -security open ") {
		t.Fatalf("open connect lacks -security open: %v", connect.Args)
	}
	if strings.Contains(joined, " -password-stdin ") {
		t.Fatalf("open connect must not request a stdin password: %v", connect.Args)
	}
	if connect.Stdin != "" {
		t.Fatalf("open connect received stdin %q", connect.Stdin)
	}
}

func TestFakeFlowDeployFailure(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	fx.dev.deployLog = "capsulad-cli: staged daemon does not run (fatal error: out of memory allocating heap arena map\n\nruntime stack:\n" + strings.Repeat("runtime frame\n", 50) + "exit=1\n"
	dep, err := fx.inst.Deploy(context.Background(), func(ctx context.Context) error {
		return fx.inst.ApplyPassword(ctx, "generated-Password-1234", "capsula-mini", fx.dev.Addr())
	})
	if err == nil {
		t.Fatal("expected a deploy failure")
	}
	var derr *DeployError
	if !asDeployError(err, &derr) || derr.Exit != 1 || derr.Unconfirmed {
		t.Fatalf("error = %#v (%v)", err, err)
	}
	if !strings.Contains(derr.Log, "runtime stack:") {
		t.Fatalf("log = %q", derr.Log)
	}
	if !derr.CredentialsApplied || !dep.CredentialsApplied {
		t.Fatalf("credentials note missing: %+v / %+v", derr, dep)
	}
	if !strings.Contains(err.Error(), "credentials were written") {
		t.Fatalf("error does not name the credential state: %v", err)
	}
	if !strings.Contains(err.Error(), "out of memory allocating heap arena map") || strings.Contains(err.Error(), "runtime frame") {
		t.Fatalf("error does not summarize the useful first line: %v", err)
	}
}

func TestFakeFlowNegotiatesDisposableRemoteArchive(t *testing.T) {
	for _, supported := range []bool{false, true} {
		fx := newPlatformFlowFixture(t, device.PlatformFatCapsulaStock, true)
		fx.dev.discardArchive = supported
		if _, err := fx.inst.Deploy(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(fx.dev.deployScript, "-discard-staged-archive"); got != supported {
			t.Fatalf("flag sent = %t, staged CLI support = %t", got, supported)
		}
	}
}

func asDeployError(err error, target **DeployError) bool {
	e, ok := err.(*DeployError)
	if ok {
		*target = e
	}
	return ok
}

func TestFakeFlowBundleWithoutCLI(t *testing.T) {
	fx := newFlowFixture(t, false, "org.capsulad.simon")
	_, err := fx.inst.Deploy(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "BUNDLE_CLI=1") {
		t.Fatalf("error = %v", err)
	}
	if len(fx.dev.pushes) != 0 {
		t.Fatalf("pushes before the bundle check = %+v", fx.dev.pushes)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "touch" }) != nil {
		t.Fatal("a refused bundle must not change the device")
	}
}

func TestFakeFlowRefusesLegacyBeforeWrites(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.legacyRoot = true
	credentials := false
	_, err := fx.inst.Deploy(context.Background(), func(context.Context) error {
		credentials = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "legacy stock data root") {
		t.Fatalf("error = %v", err)
	}
	if credentials || len(fx.dev.pushes) != 0 {
		t.Fatal("legacy refusal wrote credentials or pushed files")
	}
}

func TestReviewedLegacyFlowUsesOldCredentialsAndCanonicalDeploy(t *testing.T) {
	for _, platform := range []device.Platform{device.PlatformRockchipStock, device.PlatformFatCapsulaStock, device.PlatformAmlogicStock} {
		t.Run(string(platform), func(t *testing.T) {
			testReviewedLegacyFlow(t, platform)
		})
	}
}

func testReviewedLegacyFlow(t *testing.T, platform device.Platform) {
	t.Helper()
	fx := newPlatformFlowFixture(t, platform, true)
	fx.dev.legacyRoot = true
	fx.dev.authStatus = "admin password set: true\n"
	ctx := context.Background()
	if err := fx.inst.ReviewStockLayout(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fx.inst.VerifyKeptCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return strings.Join(c.Args, " ") == "/data/capsdemo/capsulad-cli -data-dir /data/capsdemo auth status"
	}) == nil {
		t.Fatal("did not check the old install's password")
	}
	if _, err := fx.inst.Deploy(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.dev.deployScript, "-data-dir /data/capsulad deploy") ||
		!strings.Contains(fx.dev.deployScript, "-platform "+string(platform)+" ") ||
		!strings.Contains(fx.dev.deployScript, "-migrate-capsdemo") {
		t.Fatalf("wrong detached deploy plan:\n%s", fx.dev.deployScript)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return c.Args[0] == "sh" && strings.Contains(strings.Join(c.Args, " "), "startup-sound.played")
	}) != nil {
		t.Fatal("the installer must not clear the startup marker before the deploy transaction")
	}
	if !strings.Contains(fx.dev.deployScript, "-rearm-startup-cue") {
		t.Fatal("the reviewed deploy did not negotiate the transactional startup-cue rearm")
	}
	if _, err := fx.inst.ReadServerCert(ctx); err != nil {
		t.Fatal(err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return strings.Join(c.Args, " ") == "cat /data/capsulad/security/server.crt"
	}) == nil {
		t.Fatal("after successful deployment, health checks must use the new root")
	}
}

func TestFakeFlowAuthFailure(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	ctx := context.Background()
	fx.dev.authInitExit = 1
	_, err := fx.inst.Deploy(ctx, func(ctx context.Context) error {
		return fx.inst.ApplyPassword(ctx, "generated-Password-1234", "capsula-mini", fx.dev.Addr())
	})
	if err == nil || !strings.Contains(err.Error(), "auth init") {
		t.Fatalf("error = %v", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) != nil {
		t.Fatal("a failed credential step must not launch the deployment")
	}
	for _, c := range fx.dev.calls {
		if strings.Contains(strings.Join(c.Args, " "), "generated-Password-1234") {
			t.Fatalf("password in argv: %v", c.Args)
		}
	}
}

func TestFakeFlowKeepExistingPassword(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	fx.dev.authStatus = "admin password set: true\n"
	auth, err := fx.inst.AuthStatus(context.Background())
	if err != nil || !auth.Configured || !auth.Known {
		t.Fatalf("auth status = %+v, %v", auth, err)
	}
	if err := fx.inst.VerifyKeptCredentials(context.Background()); err != nil {
		t.Fatalf("verify kept credentials: %v", err)
	}
	dep, err := fx.inst.Deploy(context.Background(), nil)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if dep.CredentialsApplied {
		t.Fatalf("keep-existing must not report applied credentials: %+v", dep)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "auth", "init") || cliHas(c, "auth", "set-password") }) != nil {
		t.Fatal("keep-existing must not run a credential command")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) == nil {
		t.Fatal("keep-existing must still launch the deployment")
	}
}

func TestFakeFlowKeepMissingCertificate(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	fx.dev.authStatus = "admin password set: true\n"
	fx.dev.certPEM = nil
	err := fx.inst.VerifyKeptCredentials(context.Background())
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("error = %v", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) != nil {
		t.Fatal("missing certificate must not launch anything")
	}
}

func TestFakeFlowSetPasswordFailure(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	fx.dev.authSetExit = 1
	_, err := fx.inst.Deploy(context.Background(), func(ctx context.Context) error {
		return fx.inst.ApplyPassword(ctx, "generated-Password-1234", "capsula-mini", fx.dev.Addr())
	})
	if err == nil || !strings.Contains(err.Error(), "auth set-password") {
		t.Fatalf("error = %v", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) != nil {
		t.Fatal("a failed set-password must not launch the deployment")
	}
}

func TestFakeFlowMissingArtifact(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	results, err := fx.inst.InstallApps(context.Background(), map[string]bool{
		"org.capsulad.simon":   true,
		"org.capsulad.marusia": true,
	})
	if err == nil {
		t.Fatal("expected a missing-artifact error")
	}
	if len(results) != 2 {
		t.Fatalf("results = %+v", results)
	}
	for _, r := range results {
		if r.ID == "org.capsulad.marusia" {
			if r.Status != "failed" || !strings.Contains(r.Detail, "artifact unavailable") {
				t.Fatalf("missing artifact was not reported: %+v", r)
			}
		}
	}
}

func TestFakeFlowAppInstallReportsMergedADBDiagnostic(t *testing.T) {
	const appID = "org.capsulad.opencapsula"
	const reason = "app org.capsulad.opencapsula is running (run run_test); stop it before replacing the package"
	fx := newFlowFixture(t, true, appID)
	fx.dev.installFail[appID] = device.Result{ExitCode: 1, Stdout: []byte("\r\ncapsulad-cli: " + reason + "\r\n")}
	var logs []string
	fx.inst.Log = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	results, err := fx.inst.InstallApps(context.Background(), map[string]bool{appID: true})
	if err == nil || len(results) != 1 || results[0].Status != "failed" || !strings.Contains(results[0].Detail, reason) {
		t.Fatalf("app failure lost its device diagnostic: %+v, %v", results, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), reason) {
		t.Fatalf("install log lost its device diagnostic: %v", logs)
	}
}

func TestFakeFlowTokenNeverInArgv(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.marusia")
	fx.dev.sessionPresent = false
	token := "vk-token-value-123"
	mr, err := fx.inst.Marusia(context.Background(), token)
	if err != nil {
		t.Fatalf("marusia: %v", err)
	}
	if !mr.TokenSet || mr.Migrated {
		t.Fatalf("result = %+v", mr)
	}
	secret := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "settings", "app", "org.capsulad.marusia", "vk_access_token@-")
	})
	if secret == nil {
		t.Fatal("no token-setting command")
	}
	if strings.Contains(strings.Join(secret.Args, " "), token) {
		t.Fatalf("token appeared in argv: %v", secret.Args)
	}
	if secret.Stdin != token+"\n" {
		t.Fatalf("token stdin = %q", secret.Stdin)
	}
	if !strings.Contains(strings.Join(secret.Args, " "), "vk_access_token@-") {
		t.Fatalf("token args = %v", secret.Args)
	}
}

func TestFakeFlowMarusiaMigrationFailureDoesNotLeak(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.marusia")
	fx.dev.settingsFail["session_secret"] = true
	_, err := fx.inst.Marusia(context.Background(), "")
	if err == nil {
		t.Fatal("expected a settings failure")
	}
	for _, leak := range []string{"sess-1", "sec-1"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaked the session value %q: %v", leak, err)
		}
	}
}

func TestFakeFlowIdentityMatchAndMismatch(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	ctx := context.Background()
	id, err := device.ReadIdentity(ctx, fx.dev)
	if err != nil || !id.Available() {
		t.Fatalf("identity = %+v, %v", id, err)
	}
	if id.Serial != "RK3308-TEST-SERIAL" || id.Source != "device-tree" {
		t.Fatalf("identity = %+v", id)
	}
	if err := fx.inst.VerifyIdentity(ctx, id); err != nil {
		t.Fatalf("matching identity: %v", err)
	}
	fx.dev.serial = "OTHER-DEVICE"
	err = fx.inst.VerifyIdentity(ctx, id)
	if err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("mismatch = %v", err)
	}
}

func TestFakeFlowIdentityUnavailable(t *testing.T) {
	fx := newFlowFixture(t, true, "org.capsulad.simon")
	fx.dev.serial = ""
	id, err := device.ReadIdentity(context.Background(), fx.dev)
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	if id.Available() {
		t.Fatalf("identity = %+v", id)
	}
	if err := fx.inst.VerifyIdentity(context.Background(), id); err != nil {
		t.Fatalf("unavailable identity should only warn: %v", err)
	}
}

func TestUSBClockBootstrap(t *testing.T) {
	host := time.Unix(1795564800, 0)
	for _, tc := range []struct {
		name                      string
		clock                     int64
		setExit, readExit         int
		noSet, wantSet, wantError bool
	}{
		{"epoch", 0, 0, 0, false, true, false},
		{"within tolerance", host.Unix() - 60, 0, 0, false, false, false},
		{"set fails", 0, 1, 0, false, true, true},
		{"read fails", 0, 0, 1, false, false, true},
		{"readback differs", 0, 0, 0, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := newFakeDevice(t, nil)
			dev.clock, dev.clockSetExit, dev.clockReadExit, dev.clockNoSet = tc.clock, tc.setExit, tc.readExit, tc.noSet
			inst := &Installer{Dev: dev, Now: func() time.Time { return host }}
			err := inst.prepareClock(context.Background())
			if (err != nil) != tc.wantError {
				t.Fatalf("prepareClock error = %v", err)
			}
			set := false
			for _, call := range dev.calls {
				if len(call.Args) == 4 && call.Args[0] == "date" {
					set = true
					if call.Args[3] != "@1795564800" {
						t.Fatalf("date set = %v", call.Args)
					}
				}
			}
			if set != tc.wantSet {
				t.Fatalf("clock set = %v, want %v", set, tc.wantSet)
			}
		})
	}
}

func TestExistingCertificateValidityDoesNotChangeCredentials(t *testing.T) {
	cert := selfSignedCert(t)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	for _, tc := range []struct {
		name      string
		now       time.Time
		wantError bool
	}{
		{"valid", cert.Leaf.NotBefore.Add(time.Minute), false},
		{"expired", cert.Leaf.NotAfter.Add(time.Second), true},
		{"not yet valid", cert.Leaf.NotBefore.Add(-time.Second), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := newFakeDevice(t, certPEM)
			inst := &Installer{Dev: dev, DataDir: "/data/capsdemo", Now: func() time.Time { return tc.now }}
			err := inst.checkExistingCertificate(context.Background())
			if (err != nil) != tc.wantError {
				t.Fatalf("certificate check error = %v", err)
			}
			for _, call := range dev.calls {
				if strings.Contains(filepath.Base(call.Args[0]), "capsulad-cli") {
					t.Fatalf("certificate check changed credentials: %v", call.Args)
				}
			}
		})
	}
	t.Run("non-certificate PEM before leaf", func(t *testing.T) {
		prefix := pem.EncodeToMemory(&pem.Block{Type: "OTHER", Bytes: []byte("ignored")})
		dev := newFakeDevice(t, append(prefix, certPEM...))
		inst := &Installer{Dev: dev, DataDir: "/data/capsdemo", Now: func() time.Time { return cert.Leaf.NotBefore.Add(time.Minute) }}
		if err := inst.checkExistingCertificate(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestClockPreparationPrecedesCredentialsAndLaunch(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.certPEM = nil
	fx.inst.Now = func() time.Time { return time.Unix(1795564800, 0) }
	ctx := context.Background()
	if err := fx.inst.prepareUSBInstall(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := fx.inst.Deploy(ctx, func(ctx context.Context) error {
		return fx.inst.ApplyPassword(ctx, "valid-password-123", "capsula-mini", "")
	})
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(t, fx.dev.calls, []wantCall{
		{"read clock", func(c recordedCall) bool { return strings.Join(c.Args, " ") == "date -u +%s" }},
		{"set clock", func(c recordedCall) bool { return strings.Join(c.Args, " ") == "date -u -s @1795564800" }},
		{"verify clock", func(c recordedCall) bool { return strings.Join(c.Args, " ") == "date -u +%s" }},
		{"check certificate", func(c recordedCall) bool { return firstArgIs(c, "test") }},
		{"auth init", func(c recordedCall) bool { return cliHas(c, "auth", "init") }},
		{"launch", func(c recordedCall) bool { return firstArgIs(c, "start-stop-daemon") }},
	})
}

func TestClockReadbackFailureStopsPreparation(t *testing.T) {
	dev := newFakeDevice(t, nil)
	dev.clockReadFailAt = 2
	inst := &Installer{Dev: dev, Now: func() time.Time { return time.Unix(1795564800, 0) }}
	if err := inst.prepareUSBInstall(context.Background()); err == nil {
		t.Fatal("expected readback failure")
	}
	for _, call := range dev.calls {
		if call.Args[0] != "date" {
			t.Fatalf("continued after failed clock readback: %v", call.Args)
		}
	}
}

func TestDeployHoldsLockThroughCredentialFinalization(t *testing.T) {
	fx := newFlowFixture(t, true)
	ctx := context.Background()
	dep, err := fx.inst.Deploy(ctx, nil)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if !dep.Launched {
		t.Fatal("successful deploy did not report a launched worker")
	}
	if fx.dev.lockOwner != dep.Attempt {
		t.Fatalf("lock owner = %q; want attempt %q", fx.dev.lockOwner, dep.Attempt)
	}
	firstPlan := fx.inst.Plan
	pushesBefore := len(fx.dev.pushes)
	callsBefore := len(fx.dev.calls)
	if _, err := fx.inst.Deploy(ctx, nil); err == nil || !strings.Contains(err.Error(), "device deployment lock is held") {
		t.Fatalf("a competing deployment was not refused during finalization: %v", err)
	}
	if len(fx.dev.pushes) != pushesBefore {
		t.Fatalf("an active deployment must not receive new pushes: %+v", fx.dev.pushes[pushesBefore:])
	}
	if findCall(fx.dev.calls[callsBefore:], func(c recordedCall) bool {
		return c.Args[0] == "start-stop-daemon" || cliHas(c, "auth", "init") || cliHas(c, "auth", "set-password")
	}) != nil {
		t.Fatal("an active deployment must not be overlapped or receive credentials")
	}
	fx.inst.Plan = firstPlan
	password := "replacement-Password-1234"
	if err := fx.inst.SetPasswordInstalled(ctx, password); err != nil {
		t.Fatal(err)
	}
	call := findCall(fx.dev.calls[callsBefore:], func(c recordedCall) bool {
		return cliHas(c, "auth", "set-password", "-password-stdin")
	})
	if call == nil || call.Stdin != password+"\n" || call.Args[0] != "/data/capsulad/capsulad-cli" || !strings.Contains(strings.Join(call.Args, " "), "-data-dir /data/capsulad") {
		t.Fatalf("set-password must use the installed canonical data path: %+v", call)
	}
	if fx.dev.lockOwner != dep.Attempt {
		t.Fatalf("lock was released before credential finalization: %q", fx.dev.lockOwner)
	}
	if err := fx.inst.ReleaseDeployment(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.dev.lockOwner != "" {
		t.Fatalf("lock owner after release = %q", fx.dev.lockOwner)
	}
}

func TestUnconfirmedDeployLeavesLockHeld(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.deployLog = "capsulad deploy: still running\n"
	fx.inst.ReconnectWindow = time.Nanosecond
	dep, err := fx.inst.Deploy(context.Background(), nil)
	if err == nil {
		t.Fatal("expected an unconfirmed deployment")
	}
	derr, ok := err.(*DeployError)
	if !ok || !derr.Unconfirmed {
		t.Fatalf("error = %#v", err)
	}
	if !dep.Launched || !dep.Unconfirmed {
		t.Fatalf("result = %+v", dep)
	}
	if fx.dev.lockOwner != dep.Attempt {
		t.Fatalf("an unconfirmed deployment must retain its lock, owner = %q", fx.dev.lockOwner)
	}
}

// A reboot clears the tmpfs staging that held the detached worker, its log and
// the device-wide lock. The device may answer ADB again, but the attempt can
// never publish a result; the installer must say so promptly instead of
// polling a vanished log for the whole reconnect window.
func TestRebootClearsStagingAndEndsTheWait(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.rebootOnLaunch = true
	fx.inst.ReconnectWindow = time.Hour
	now := time.Unix(1795564800, 0)
	fx.inst.Now = func() time.Time {
		now = now.Add(2 * time.Second)
		return now
	}
	dep, err := fx.inst.Deploy(context.Background(), nil)
	if err == nil {
		t.Fatal("expected an unconfirmed deployment")
	}
	derr, ok := err.(*DeployError)
	if !ok || !derr.Unconfirmed || !dep.Launched || !dep.Unconfirmed {
		t.Fatalf("result = %+v, error = %#v", dep, err)
	}
	if !strings.Contains(err.Error(), "staging was gone") || strings.Contains(err.Error(), "did not answer before the timeout") {
		t.Fatalf("error does not name the cleared staging: %v", err)
	}
	if fx.dev.connects > 3 {
		t.Fatalf("waited %d reconnects instead of ending after the staging disappeared", fx.dev.connects)
	}
	if fx.dev.lockOwner != "" || fx.dev.lockPresent {
		t.Fatalf("cleanup did not clear the reboot-wiped lock: owner=%q present=%t", fx.dev.lockOwner, fx.dev.lockPresent)
	}
}

func TestAmbiguousLaunchNeverTakesPrelaunchCleanup(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.launchFail = true
	dep, err := fx.inst.Deploy(context.Background(), nil)
	if err == nil {
		t.Fatal("expected an unconfirmed launch")
	}
	var derr *DeployError
	if !asDeployError(err, &derr) || !derr.Unconfirmed {
		t.Fatalf("error = %#v (%v)", err, err)
	}
	if dep.Launched || !dep.Unconfirmed {
		t.Fatalf("result = %+v", dep)
	}
	if dep.Attempt == "" || fx.dev.lockOwner != dep.Attempt {
		t.Fatalf("ambiguous launch lost ownership: attempt %q owner %q", dep.Attempt, fx.dev.lockOwner)
	}
	if len(fx.dev.pushes) == 0 {
		t.Fatal("test did not reach the push phase")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return c.Args[0] == "sh" && strings.Contains(c.Args[2], "capsulad-installer: clean deployment attempt")
	}) != nil {
		t.Fatal("an ambiguous launch took the prelaunch cleanup path")
	}
}

func TestRetainedPasswordExceptionalBytesUseBase64Stdin(t *testing.T) {
	fx := newFlowFixture(t, true)
	ctx := context.Background()
	// The released ceiling, containing bytes a single line cannot carry.
	password := strings.Repeat("A", 1000) + "\r\n\t\x00" + strings.Repeat("B", 18) + "\xff\xff"
	if len(password) != MaxRetainedPasswordBytes {
		t.Fatalf("test password is %d bytes", len(password))
	}
	if err := fx.inst.VerifyRetainedPassword(ctx, fx.inst.Plan.CLIPath, password); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := fx.inst.MigrateRetainedPassword(ctx, password); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, sub := range []string{"verify-password", "migrate-password"} {
		call := findCall(fx.dev.calls, func(c recordedCall) bool {
			return cliHas(c, "auth", sub, "-password-stdin-base64")
		})
		if call == nil {
			t.Fatalf("%s did not use the explicit base64 stdin flag", sub)
		}
		if strings.Contains(strings.Join(call.Args, " "), password) {
			t.Fatalf("%s put the retained password in argv: %v", sub, call.Args)
		}
		want := base64.StdEncoding.EncodeToString([]byte(password)) + "\n"
		if call.Stdin != want {
			t.Fatalf("%s stdin is not exactly one canonical base64 line", sub)
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(call.Stdin, "\n"))
		if err != nil || string(decoded) != password {
			t.Fatalf("%s decoded bytes differ from the retained password", sub)
		}
	}
}

func TestBase64RetainedPasswordRequiresCapability(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.noBase64CLI = true
	ctx := context.Background()
	password := "ordinary\rexceptional\x00bytes"
	if err := fx.inst.VerifyRetainedPassword(ctx, fx.inst.Plan.CLIPath, password); !errors.Is(err, ErrBase64PasswordUnsupported) {
		t.Fatalf("verify error = %v, want ErrBase64PasswordUnsupported", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "verify-password") && !cliHas(c, "auth", "verify-password", "-h")
	}) != nil {
		t.Fatal("an unsupported base64 target must not receive the password")
	}
	if err := fx.inst.MigrateRetainedPassword(ctx, password); !errors.Is(err, ErrCredentialMigration) {
		t.Fatalf("migrate error = %v, want ErrCredentialMigration", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "migrate-password") && !cliHas(c, "auth", "migrate-password", "-h")
	}) != nil {
		t.Fatal("an unsupported base64 target must not receive the password on migration")
	}
}

func TestOlderBundleWithoutRearmLeavesTheStartupMarkerAlone(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.noRearmCue = true
	if _, err := fx.inst.Deploy(context.Background(), nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if strings.Contains(fx.dev.deployScript, "-rearm-startup-cue") {
		t.Fatal("an older bundle was told to rearm a marker it does not understand")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return c.Args[0] == "sh" && strings.Contains(strings.Join(c.Args, " "), "startup-sound.played")
	}) != nil {
		t.Fatal("an older bundle must not have its marker written")
	}
}
