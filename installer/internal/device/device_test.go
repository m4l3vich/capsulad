package device

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestADBArgConstruction(t *testing.T) {
	if got := strings.Join(ConnectArgs("192.168.1.9:5555"), " "); got != "connect 192.168.1.9:5555" {
		t.Fatalf("connect args = %q", got)
	}
	addr := NewADB("", "192.168.1.9").Addr()
	if addr != "192.168.1.9:5555" {
		t.Fatalf("default port = %q", addr)
	}
	shell := ShellArgs("192.168.1.9:5555", []string{"sh", "-c", "echo hello world"})
	if len(shell) != 4 || shell[0] != "-s" || shell[2] != "shell" {
		t.Fatalf("shell args = %#v", shell)
	}
	if strings.Contains(shell[3], "echo hello") && !strings.Contains(shell[3], "'echo hello world'") {
		t.Fatalf("remote argv was not quoted as one word: %q", shell[3])
	}
	push := PushArgs("dev:5555", "/tmp/a b", "/tmp/c")
	if strings.Join(push, "|") != "-s|dev:5555|push|--|/tmp/a b|/tmp/c" {
		t.Fatalf("push args = %#v", push)
	}
	if got := ShellQuote("a'b"); got != `'a'\''b'` {
		t.Fatalf("quote = %q", got)
	}
}

func TestADBStreamTransport(t *testing.T) {
	a := NewADB("", "10.0.0.9")
	captured := a.commandArgs(context.Background(), Command{Args: []string{"cat", "/etc/os-release"}})
	if len(captured) != 4 || captured[2] != "shell" {
		t.Fatalf("captured args = %#v", captured)
	}
	raw := a.streamArgs(false, []string{"sh", "-c", "tar -cf - | gzip -c"})
	if len(raw) != 4 || raw[2] != "shell" {
		t.Fatalf("raw fallback args = %#v", raw)
	}
	if !strings.Contains(raw[3], "stty raw -echo") || !strings.Contains(raw[3], "2>/dev/null") {
		t.Fatalf("raw fallback does not disable pty translation: %q", raw[3])
	}
	if !strings.Contains(raw[3], "gzip -c") {
		t.Fatalf("raw fallback lost the command: %q", raw[3])
	}
	execOut := a.streamArgs(true, []string{"sh", "-c", "tar -cf - | gzip -c"})
	if len(execOut) != 4 || execOut[2] != "exec-out" {
		t.Fatalf("exec-out args = %#v", execOut)
	}
	if got := ExecOutArgs("dev:5555", []string{"true"}); got[2] != "exec-out" {
		t.Fatalf("ExecOutArgs = %#v", got)
	}
	if got := ShellRawArgs("dev:5555", []string{"true"}); got[2] != "shell" {
		t.Fatalf("ShellRawArgs = %#v", got)
	}
}

func TestADBStates(t *testing.T) {
	if err := classifyADBStateFailure("device unauthorized\n", errors.New("exit 1")); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauthorized = %v", err)
	}
	err := classifyADBStateFailure("device offline\n", errors.New("exit 1"))
	if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("offline = %v", err)
	}
	if err := classifyADBStateFailure("something else", errors.New("exit 1")); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("other = %v", err)
	}
	for out, want := range map[string]ADBState{
		"connected to 10.0.0.2:5555":    ADBConnected,
		"already connected to 10.0.0.2": ADBAlready,
		"failed to connect to 'x'":      ADBFailed,
		"device unauthorized":           ADBUnauthorized,
		"device offline":                ADBOffline,
		"something else":                ADBUnknown,
	} {
		if got := ParseConnectOutput(out); got != want {
			t.Fatalf("ParseConnectOutput(%q) = %s, want %s", out, got, want)
		}
	}
	for out, want := range map[string]ADBState{
		"device\n":       ADBConnected,
		"unauthorized\n": ADBUnauthorized,
		"offline":        ADBOffline,
	} {
		if got := ParseStateOutput(out); got != want {
			t.Fatalf("ParseStateOutput(%q) = %s, want %s", out, got, want)
		}
	}
}

func testPublicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer.PublicKey()
}

func TestKnownHostsTOFUAndMismatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts.json")
	k, err := LoadKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	key := testPublicKey(t)
	status, err := k.Verify("10.0.0.5:22", key)
	if err != nil || status != HostKeyNew {
		t.Fatalf("first verify = %s, %v", status, err)
	}
	if err := k.Accept("10.0.0.5:22", key); err != nil {
		t.Fatal(err)
	}
	// Reload: the pin must survive a new process.
	k2, err := LoadKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := k2.Verify("10.0.0.5:22", key); err != nil || status != HostKeyKnown {
		t.Fatalf("reloaded verify = %s, %v", status, err)
	}
	if fp := FingerprintSHA256(key); !strings.HasPrefix(fp, "SHA256:") {
		t.Fatalf("fingerprint = %q", fp)
	}
	other := testPublicKey(t)
	status, err = k2.Verify("10.0.0.5:22", other)
	if status != HostKeyMismatch || err == nil {
		t.Fatalf("mismatch = %s, %v", status, err)
	}
	if !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("mismatch error must explain the refusal: %v", err)
	}
	// A different host is new, not a mismatch.
	if status, err := k2.Verify("10.0.0.6:22", other); err != nil || status != HostKeyNew {
		t.Fatalf("other host = %s, %v", status, err)
	}
	// The store is private.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("known_hosts mode = %o", info.Mode().Perm())
	}
}

func TestMapPlatform(t *testing.T) {
	cases := []struct {
		name, osr, compat string
		want              Platform
		fail              bool
	}{
		{"rockchip stock", `ID=buildroot\nNAME="Buildroot"`, "rockchip,rk3308-capsula-mini\x00", PlatformRockchipStock, false},
		{"amlogic buildroot", "ID=buildroot", "amlogic,a113x\x00", PlatformAmlogicStock, false},
		{"amlogic alpine", "NAME=\"Alpine Linux\"\nID=alpine", "amlogic,meson-axg\x00", PlatformAmlogicAlpine, false},
		{"rockchip alpine", "ID=alpine", "rockchip,rk3308", "", true},
		{"unknown", "ID=buildroot", "vendor,otherboard", "", true},
		{"empty", "ID=buildroot", "", "", true},
		{"fat exact nul", `ID=buildroot`, "rockchip,rk3308-capsula-mini\x00rockchip,rk3308-evb-dmic-pdm-v13\x00", PlatformFatCapsulaStock, false},
		{"fat exact first", `ID=buildroot`, "rockchip,rk3308-evb-dmic-pdm-v13\x00rockchip,rk3308-capsula-mini\x00", PlatformFatCapsulaStock, false},
		{"fat similar rejected", `ID=buildroot`, "rockchip,rk3308-evb-dmic-pdm-v13-extra\x00", "", true},
		{"fat alpine rejected", `ID=alpine`, "rockchip,rk3308-evb-dmic-pdm-v13\x00", "", true},
		{"generic rk3308 stays mini", `ID=buildroot`, "rockchip,rk3308\x00", PlatformRockchipStock, false},
	}
	for _, c := range cases {
		got, err := MapPlatform(c.osr, c.compat)
		if c.fail {
			if err == nil {
				t.Fatalf("%s: expected an error, got %s", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Fatalf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestFirmwareMismatch(t *testing.T) {
	if err := CheckFirmware(FirmwareStock, PlatformRockchipStock); err != nil {
		t.Fatal(err)
	}
	if err := CheckFirmware(FirmwareStock, PlatformAmlogicStock); err != nil {
		t.Fatal(err)
	}
	if err := CheckFirmware(FirmwareAlpine, PlatformAmlogicAlpine); err != nil {
		t.Fatal(err)
	}
	if err := CheckFirmware(FirmwareAlpine, PlatformRockchipStock); err == nil {
		t.Fatal("expected a mismatch")
	}
	if err := CheckFirmware(FirmwareStock, PlatformAmlogicAlpine); err == nil {
		t.Fatal("expected a mismatch")
	}
}

func TestCheckProduct(t *testing.T) {
	tests := []struct {
		product  Product
		platform Platform
		wantErr  bool
	}{
		{ProductMini, PlatformRockchipStock, false},
		{ProductMini, PlatformAmlogicStock, false},
		{ProductMini, PlatformAmlogicAlpine, false},
		{ProductMini, PlatformFatCapsulaStock, true},
		{ProductFatCapsula, PlatformFatCapsulaStock, false},
		{ProductFatCapsula, PlatformRockchipStock, true},
		{ProductFatCapsula, PlatformAmlogicStock, true},
		{ProductFatCapsula, PlatformAmlogicAlpine, true},
		{ProductFatCapsula, Platform("unknown"), true},
		{Product("unknown"), PlatformRockchipStock, true},
	}
	for _, tc := range tests {
		err := CheckProduct(tc.product, tc.platform)
		if (err != nil) != tc.wantErr {
			t.Errorf("CheckProduct(%q, %q) error = %v, wantErr %v", tc.product, tc.platform, err, tc.wantErr)
		}
	}
}
func TestBackupPathAndCommand(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 34, 56, 0, time.UTC)
	if got := BackupFilename("192.168.1.20:5555", now); got != "192.168.1.20_5555-20261122T123456Z.tar.gz" {
		t.Fatalf("backup name = %q", got)
	}
	if got := BackupFilename("host/with spaces", now); strings.ContainsAny(got, "/ ") {
		t.Fatalf("unsafe backup name %q", got)
	}
	cmd := BackupCommand(PlatformRockchipStock.DataDir())
	script := strings.Join(cmd.Args, " ")
	for _, want := range []string{
		"tar -cf -",
		BackupSentinel,
		"--exclude=data/lost+found",
		"--exclude=data/capsulad",
		"etc/init.d/S99btctl.sh",
		"etc/wpa_supplicant.conf",
		"set -e",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("backup script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "tar -czf") || strings.Contains(script, "| gzip") {
		t.Fatalf("the device streams raw tar; the host gzips it: %s", script)
	}
	if strings.Contains(script, "exec ") {
		t.Fatalf("the sentinel must follow tar, so tar must not replace the shell: %s", script)
	}
	if strings.Contains(script, "-password") || strings.Contains(script, "rm ") {
		t.Fatalf("backup script must not carry secrets or delete: %s", script)
	}

	// Legacy roots are included so the backup preserves their state.
	amlogic := strings.Join(BackupCommand(PlatformAmlogicStock.DataDir()).Args, " ")
	if !strings.Contains(amlogic, "--exclude=data/capsulad") || strings.Contains(amlogic, "--exclude=data/local/capsulad") || strings.Contains(amlogic, "--exclude=data/capsdemo") {
		t.Fatalf("Amlogic exclusions = %s", amlogic)
	}
}

func TestBackupCommandWithMergedStreams(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX shell unavailable")
	}
	raw := makeRawTar(t, map[string]string{"data/config": "preserve this"})
	path := filepath.Join(t.TempDir(), "raw.tar")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Model BusyBox warning between two archive writes over an ADB pty.
	script := `tar() {
		dd if="$RAW_TAR" bs=512 count=1 2>/dev/null || return
		printf 'tar: socket ignored\n' >&2
		dd if="$RAW_TAR" bs=512 skip=1 2>/dev/null || return
		return "$TAR_STATUS"
	}
	` + BackupCommand(PlatformRockchipStock.DataDir()).Args[2]
	run := func(status string) ([]byte, error) {
		cmd := exec.Command(sh, "-c", script)
		cmd.Env = append(os.Environ(), "RAW_TAR="+path, "TAR_STATUS="+status)
		return cmd.CombinedOutput()
	}
	out, err := run("0")
	if want := append(raw, BackupSentinel+"\n"...); err != nil || !bytes.Equal(out, want) {
		t.Fatalf("expected byte-exact archive and success marker, got %d bytes and %v", len(out), err)
	}
	out, err = run("1")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
		!bytes.Equal(out, append(raw, "tar: socket ignored\n"...)) {
		t.Fatalf("failed tar did not preserve its diagnostics and omit the success marker (got %d bytes, %v)", len(out), err)
	}
}

func makeRawTar(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	for _, name := range names {
		body := entries[name]
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(makeRawTar(t, entries)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestValidateBackup(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.tar.gz")
	if err := os.WriteFile(good, makeTarGz(t, map[string]string{
		"data/a":                 "a",
		"etc/init.d/S99btctl.sh": "hook",
		// BusyBox can leave an escaped space in a real vendor filename.
		`data/overlay/upper/var/db/dhcpcd/wlan0-ctOS\040AP.lease`: "lease",
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := ValidateBackup(good)
	if err != nil {
		t.Fatalf("ValidateBackup: %v", err)
	}
	if summary.Entries != 3 || summary.Files != 3 || summary.Bytes == 0 || len(summary.SHA256) != 64 {
		t.Fatalf("summary = %+v", summary)
	}

	truncated := filepath.Join(dir, "trunc.tar.gz")
	data, _ := os.ReadFile(good)
	if err := os.WriteFile(truncated, data[:len(data)-8], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateBackup(truncated); err == nil {
		t.Fatal("expected a truncated archive to fail")
	}

	escape := filepath.Join(dir, "escape.tar.gz")
	if err := os.WriteFile(escape, makeTarGz(t, map[string]string{"../etc/shadow": "x"}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateBackup(escape); err == nil {
		t.Fatal("expected an escaping entry to fail")
	}

	if err := os.WriteFile(truncated, []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateBackup(truncated); err == nil {
		t.Fatal("expected non-gzip to fail")
	}
}

type streamDevice struct {
	data     []byte
	sentinel bool
	merged   bool
	exit     int
}

func (d *streamDevice) Connect(context.Context) error { return nil }
func (d *streamDevice) Run(ctx context.Context, cmd Command) (Result, error) {
	if cmd.Stdout != nil && len(d.data) > 0 {
		if _, err := cmd.Stdout.Write(d.data); err != nil {
			return Result{}, err
		}
	}
	if d.merged && cmd.Stdout != nil {
		if _, err := cmd.Stdout.Write([]byte(BackupSentinel + "\n")); err != nil {
			return Result{}, err
		}
	}
	if d.sentinel && cmd.Stderr != nil {
		if _, err := cmd.Stderr.Write([]byte(BackupSentinel + "\n")); err != nil {
			return Result{}, err
		}
	}
	return Result{ExitCode: d.exit}, nil
}
func (d *streamDevice) Push(context.Context, string, string) error { return nil }
func (d *streamDevice) Addr() string                               { return "dev" }
func (d *streamDevice) Kind() string                               { return "fake" }
func (d *streamDevice) Close() error                               { return nil }

func TestCreateBackupSentinel(t *testing.T) {
	raw := makeRawTar(t, map[string]string{
		"data/a":                 "a",
		"etc/init.d/S99btctl.sh": "hook",
	})
	cases := []struct {
		name string
		dev  *streamDevice
		err  string
	}{
		{"stderr sentinel", &streamDevice{data: raw, sentinel: true}, ""},
		{"merged pty sentinel", &streamDevice{data: raw, merged: true}, ""},
		{"missing sentinel", &streamDevice{data: raw}, "success marker"},
		{"truncated stream", &streamDevice{data: raw[:len(raw)/2]}, "success marker"},
		{"nonzero exit", &streamDevice{data: raw, sentinel: true, exit: 1}, "stream backup failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			res, err := CreateBackup(context.Background(), tc.dev, dir, "dev", PlatformRockchipStock, time.Now())
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateBackup: %v", err)
			}
			if res.Entries != 2 || res.Bytes == 0 {
				t.Fatalf("result = %+v", res)
			}
			if _, err := os.Stat(res.ManifestPath); err != nil {
				t.Fatalf("manifest: %v", err)
			}
			if summary, err := ValidateBackup(res.Path); err != nil || summary.Entries != 2 {
				t.Fatalf("stored backup = %+v, %v", summary, err)
			}
		})
	}
}

func TestDeployScriptRearmStartupCue(t *testing.T) {
	p := NewDeployPlan("/data/capsdemo", PlatformRockchipStock, "deploy-bundle.tar.gz").WithAttempt("abc123")
	p.RearmStartupCue = true
	script := DeployScript(p)
	for _, want := range []string{
		"umask 022",
		"LOCK=/tmp/capsulad-installer/deploy.lock",
		"OWNER=abc123",
		"SCRIPT=/tmp/capsulad-installer/deploy-abc123.sh",
		"RELEASE=/tmp/capsulad-installer/deploy-abc123.release",
		"WORKER=/tmp/capsulad-installer/deploy-abc123.worker",
		"if ! mkdir \"$WORKER\" 2>/dev/null; then exit 76; fi",
		"rm -rf \"$WORKER\"",
		"MAXLOG=16384",
		"[ \"$(cat \"$LOCK/owner\" 2>/dev/null)\" != \"$OWNER\" ]",
		"wait_release",
		"tail -c \"$MAXLOG\" \"$LOG\"",
		"rm -f \"$SCRIPT\" \"$CLI\" \"$BUNDLE\" \"$RELEASE\"",
		"trap 'terminate 143' TERM",
		"/tmp/capsulad-installer/capsulad-cli-abc123 -data-dir /data/capsdemo deploy /tmp/capsulad-installer/bundle-abc123.tar.gz -platform mini-rockchip-stock -staging /run -timeout 180s -rearm-startup-cue > \"$LOG\" 2>&1 &",
		"printf 'exit=%s\\n' \"$1\" >> \"$LOG\"",
		"/tmp/capsulad-installer/deploy-abc123.log",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	launch := DetachedLaunch(p.ScriptPath)
	if strings.Join(launch[0], " ") != "start-stop-daemon -S -b -x /tmp/capsulad-installer/deploy-abc123.sh" {
		t.Fatalf("primary launch = %v", launch[0])
	}
	if len(launch[1]) != 4 || launch[1][0] != "setsid" || launch[1][1] != "sh" || launch[1][2] != "-c" ||
		!strings.Contains(launch[1][3], "deploy-abc123.sh </dev/null >/dev/null 2>&1 &") {
		t.Fatalf("fallback launch = %v", launch[1])
	}

	plain := DeployScript(NewDeployPlan("/data/capsdemo", PlatformRockchipStock, "deploy-bundle.tar.gz").WithAttempt("abc123"))
	if strings.Contains(plain, "-rearm-startup-cue") || strings.Contains(plain, "startup-sound.played") {
		t.Fatalf("an older-bundle plan must not write the startup marker:\n%s", plain)
	}

	log := "step 1\nstep 2\nexit=0\n"
	if code, ok := ParseDeployExit(log); !ok || code != 0 {
		t.Fatalf("exit parse = %d, %v", code, ok)
	}
	if code, ok := ParseDeployExit("still running\n"); ok {
		t.Fatalf("unexpected exit parse %d", code)
	}
	if got := LogTail("a\nb\nc", 2); got != "b\nc" {
		t.Fatalf("tail = %q", got)
	}
}

func TestPlatformContract(t *testing.T) {
	for p, dir := range map[Platform]string{
		PlatformRockchipStock:   "/data/capsulad",
		PlatformFatCapsulaStock: "/data/capsulad",
		PlatformAmlogicStock:    "/data/capsulad",
		PlatformAmlogicAlpine:   "/var/lib/capsulad",
	} {
		if got := p.DataDir(); got != dir {
			t.Fatalf("%s data dir = %q", p, got)
		}
	}
	if !PlatformRockchipStock.Stock() || PlatformAmlogicAlpine.Stock() {
		t.Fatal("Stock() is wrong")
	}
	if PlatformRockchipStock.Rollback() != "/etc/init.d/S99capsulad.sh disable" {
		t.Fatalf("rockchip rollback = %q", PlatformRockchipStock.Rollback())
	}
	if PlatformAmlogicAlpine.SessionFile() != "" {
		t.Fatal("Alpine has no vendor session file")
	}
}

func TestLimitWriter(t *testing.T) {
	var out bytes.Buffer
	l := &limitWriter{w: &out, remaining: 4}
	if _, err := l.Write([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("5")); err == nil || !l.overflow {
		t.Fatalf("overflow = %v, %v", err, l.overflow)
	}
	if out.String() != "1234" {
		t.Fatalf("out = %q", out.String())
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{limit: 4}
	if _, err := b.Write([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("5")); err == nil || !b.overflow {
		t.Fatalf("overflow = %v, %v", err, b.overflow)
	}
}

func TestIdentityFromDevinfo(t *testing.T) {
	raw := "BLOB_CHECK=FAIL\nBLOB_SN=\nDEVICE_ID=abc123\nDEVICE_ID_FULL=:x:y:abc123\nSERIAL=03104B1D40E15C55\nMODEL=Capsula-mini\n"
	if got := identityFromSource("devinfo", raw); got != "03104B1D40E15C55" {
		t.Fatalf("devinfo serial = %q", got)
	}
	if got := identityFromSource("devinfo", "DEVICE_ID=abc123\n"); got != "abc123" {
		t.Fatalf("devinfo device id = %q", got)
	}
	if got := identityFromSource("device-tree", " ABC\x00\n"); got != "ABC" {
		t.Fatalf("device-tree = %q", got)
	}
}

// TestCommandErrorReportsDeviceDiagnostics covers legacy adbd, which merges
// the remote stderr into stdout: dropping stdout would turn a failed remote
// check into a bare "exited 1".
func TestCommandErrorReportsDeviceDiagnostics(t *testing.T) {
	e := &CommandError{
		Args:     []string{"sh", "-c", "check"},
		ExitCode: 1,
		Stdout:   "capsulad-installer: the device shell must be root (uid 501)\n",
	}
	if got := e.Error(); !strings.Contains(got, "must be root (uid 501)") {
		t.Fatalf("error dropped the device diagnostic: %q", got)
	}

	// stderr wins when both streams are present, and newlines fold into one
	// line because the error screen collapses them anyway.
	e = &CommandError{Args: []string{"x"}, ExitCode: 2, Stderr: "first\nsecond\n", Stdout: "noise"}
	got := e.Error()
	if !strings.Contains(got, "first | second") || strings.Contains(got, "noise") {
		t.Fatalf("error = %q", got)
	}
}

func TestADBCheckedExitMarker(t *testing.T) {
	script := deviceShellChecked([]string{"sh", "-c", "exit 7"})
	if !strings.Contains(script, adbExitMarker) {
		t.Fatalf("script = %q", script)
	}
	out := []byte("hello" + "\n" + adbExitMarker + "7\n")
	body, code, ok := splitExitMarker(out)
	if !ok || code != 7 || string(body) != "hello" {
		t.Fatalf("split = %q, %d, %v", body, code, ok)
	}
	// A pty translates LF to CRLF; the code must still parse.
	out = []byte("hello\r\n" + adbExitMarker + "0\r\n")
	body, code, ok = splitExitMarker(out)
	if !ok || code != 0 || string(body) != "hello\r" {
		t.Fatalf("crlf split = %q, %d, %v", body, code, ok)
	}
}

func fakeADB(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "adb")
	logPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ADB_LOG"
case "$*" in
  "devices -l")
    printf '%s\n' 'List of devices attached' 'usb-ready device product:occam model:Nexus_4 transport_id:1 usb:32-3.1' '192.168.1.50:5555 device product:occam model:Nexus_4 transport_id:2' 'usb-unauthorized unauthorized usb:32-3.2' 'usb-offline offline usb:32-3.3'
    ;;
  "-s usb-ready get-state") echo device ;;
  "-s usb-ready shell devinfo") printf 'MODEL=_\nPLATFORM=Capsule-14\n' ;;
  "-s 192.168.1.50:5555 shell devinfo") printf 'PLATFORM=Capsule-15\n' ;;
  "-s usb-unauthorized get-state") echo unauthorized; exit 1 ;;
  "-s usb-offline get-state") echo offline; exit 1 ;;
  "connect 192.168.1.50:5555") echo 'connected to 192.168.1.50:5555' ;;
  "-s 192.168.1.50:5555 get-state") echo device ;;
  "-s usb-ready forward tcp:0 tcp:8443") echo 32123 ;;
  "-s usb-ready forward --remove tcp:32123") echo ;;
  *) echo "unexpected fake adb args: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADB_LOG", logPath)
	return path, logPath
}

func TestParseDevinfoPlatformAndVKCapsulaCheck(t *testing.T) {
	if got := ParseDevinfoPlatform("MODEL=x\nPLATFORM=Capsule-14\r\n"); got != "Capsule-14" {
		t.Fatalf("platform = %q", got)
	}
	if got := ParseDevinfoPlatform("MODEL=x\n"); got != "" {
		t.Fatalf("missing platform = %q", got)
	}
	if !IsVKCapsula("Capsule-14") || !IsVKCapsula("VK Capsula Mini") || IsVKCapsula("Pixel 7") {
		t.Fatal("VK Capsula check is wrong")
	}
}

func TestListADBDevicesVerifiedProbesConnectedDevices(t *testing.T) {
	path, _ := fakeADB(t)
	devices, err := ListADBDevicesVerified(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 4 {
		t.Fatalf("devices = %#v", devices)
	}
	if devices[0].Serial != "usb-ready" || !devices[0].USB || devices[0].Platform != "Capsule-14" {
		t.Fatalf("USB row = %#v", devices[0])
	}
	if devices[1].Serial != "192.168.1.50:5555" || devices[1].USB || devices[1].Platform != "Capsule-15" {
		t.Fatalf("network row = %#v", devices[1])
	}
	if devices[2].Platform != "" || devices[3].Platform != "" {
		t.Fatalf("unauthorised/offline devices were probed: %#v", devices[2:])
	}
}

func TestUSBADBDiscoveryAndPinnedSerialTransport(t *testing.T) {
	path, calls := fakeADB(t)
	ctx := context.Background()
	list, err := ListADBDevices(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].Serial != "usb-ready" || list[0].State != ADBConnected ||
		list[1].Serial != "usb-unauthorized" || list[1].State != ADBUnauthorized ||
		list[2].Serial != "usb-offline" || list[2].State != ADBOffline {
		t.Fatalf("USB devices = %#v", list)
	}

	a := NewUSBADB(path, list[0].Serial)
	if err := a.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	port, err := a.Forward(ctx, 8443)
	if err != nil || port != 32123 {
		t.Fatalf("forward = %d, %v", port, err)
	}
	if err := a.RemoveForward(ctx, port); err != nil {
		t.Fatal(err)
	}
	for _, row := range list[1:] {
		b := NewUSBADB(path, row.Serial)
		err := b.Connect(ctx)
		if row.State == ADBUnauthorized && !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s connect = %v, want unauthorized", row.Serial, err)
		}
		if row.State == ADBOffline && !errors.Is(err, ErrUnreachable) {
			t.Fatalf("%s connect = %v, want unreachable", row.Serial, err)
		}
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	for _, want := range []string{
		"-s usb-ready get-state",
		"-s usb-ready forward tcp:0 tcp:8443",
		"-s usb-ready forward --remove tcp:32123",
		"-s usb-unauthorized get-state",
		"-s usb-offline get-state",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("adb calls missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "\nconnect ") || strings.Contains(log, "192.168.1.50:5555 get-state") {
		t.Fatalf("USB operations used a network peer:\n%s", log)
	}
}

// A reconnect poll runs `adb connect` every few seconds. "already connected"
// is the steady state, not an event: repeating it floods the installer log and
// hides the transitions that matter.
func TestADBConnectDoesNotRepeatAlreadyConnected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "adb")
	logPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ADB_LOG"
case "$*" in
  "connect 10.0.0.2:5555") echo 'already connected to 10.0.0.2:5555' ;;
  "-s 10.0.0.2:5555 get-state") echo device ;;
  "connect 10.0.0.3:5555") echo 'connected to 10.0.0.3:5555' ;;
  "-s 10.0.0.3:5555 get-state") echo device ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADB_LOG", logPath)
	var logged []string
	a := NewADB(path, "10.0.0.2")
	a.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	for range 3 {
		if err := a.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(logged) != 0 {
		t.Fatalf("already-connected polls were logged: %v", logged)
	}
	b := NewADB(path, "10.0.0.3")
	b.Log = a.Log
	if err := b.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "connected to 10.0.0.3:5555") {
		t.Fatalf("a new connection was not reported once: %v", logged)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "connect 10.0.0.3:5555") ||
		!strings.Contains(got, "-s 10.0.0.3:5555 get-state") {
		t.Fatalf("network adb calls = %q", got)
	}
}

func TestUSBTransportBindingRejectsSameSerialReplacement(t *testing.T) {
	dir := t.TempDir()
	adbPath := filepath.Join(dir, "adb")
	logPath := filepath.Join(dir, "log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ADB_LOG"
case "$*" in
  "devices -l") echo 'same device usb:1-1 transport_id:41' ;;
  "-t 41 get-state") if [ -e "$ADB_REPLACED" ]; then echo 'device not found' >&2; exit 1; fi; echo device ;;
  "-s same get-state") echo device ;;
  "-t 41 shell "*) echo 'device not found' >&2; exit 1 ;;
  "-s same shell "*) echo 'replacement was selected'; exit 0 ;;
esac
`
	if err := os.WriteFile(adbPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADB_LOG", logPath)
	replaced := filepath.Join(dir, "replaced")
	t.Setenv("ADB_REPLACED", replaced)
	ctx := context.Background()
	devices, err := ListADBDevices(ctx, adbPath)
	if err != nil || len(devices) != 1 {
		t.Fatalf("discovery = %v, %v", devices, err)
	}
	bound, err := NewUSBADB(adbPath, "same").BindUSBTransport(devices[0].TransportID)
	if err != nil {
		t.Fatal(err)
	}
	if err := bound.Connect(ctx); err != nil {
		t.Fatalf("preparation transport: %v", err)
	}
	if err := os.WriteFile(replaced, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bound.Connect(ctx); err == nil {
		t.Fatal("confirmation must reject replacement with the same serial")
	}
	if _, err := bound.Run(ctx, Command{Args: []string{"date", "-u", "-s", "@1795564800"}}); err == nil {
		t.Fatal("disconnected transport must fail, not select its replacement")
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "-t 41 shell ") || strings.Contains(string(log), "-s same shell ") {
		t.Fatalf("unexpected adb calls: %s", log)
	}
}

func writeDeployAttempt(t *testing.T, p DeployPlan) {
	t.Helper()
	if err := os.WriteFile(p.ScriptPath, []byte(DeployScript(p)), 0o755); err != nil {
		t.Fatal(err)
	}
}

func claimDeployLock(t *testing.T, dir, attempt string) {
	t.Helper()
	lock := DeployLockPath(dir)
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lock, "owner"), []byte(attempt), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitForLogExit(t *testing.T, path, marker string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), marker) {
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not publish %q", path, marker)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDeployScriptSerializesCompetingAttempts(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nsleep 0.4\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	first := base.WithAttempt("aaaaaaaa")
	second := base.WithAttempt("bbbbbbbb")
	for _, pair := range [][2]string{
		{first.ScriptPath, second.ScriptPath},
		{first.LogPath, second.LogPath},
		{first.CLIPath, second.CLIPath},
		{first.BundlePath, second.BundlePath},
		{first.ReleasePath, second.ReleasePath},
	} {
		if pair[0] == pair[1] {
			t.Fatalf("attempt paths are not isolated: %v", pair)
		}
	}
	if DeployLockPath(first.RemoteDir) != DeployLockPath(second.RemoteDir) {
		t.Fatal("attempts must share one device-wide lock")
	}
	first.CLIPath, second.CLIPath = cli, cli
	writeDeployAttempt(t, first)
	writeDeployAttempt(t, second)
	claimDeployLock(t, dir, "aaaaaaaa")

	cmd1 := exec.Command("sh", first.ScriptPath)
	if err := cmd1.Start(); err != nil {
		t.Fatal(err)
	}
	// The first worker publishes its terminal result but keeps the lock until
	// the host releases it.
	if log := waitForLogExit(t, first.LogPath, "exit=0"); strings.Contains(log, "exit=75") {
		t.Fatalf("first log = %q", log)
	}
	if _, err := os.Stat(DeployLockPath(dir)); err != nil {
		t.Fatalf("lock was released before the host release marker: %v", err)
	}

	out, err := exec.Command("sh", second.ScriptPath).CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != WorkerOwnershipLostExit {
		t.Fatalf("competing attempt = %v, %v\n%s", err, exitErr, out)
	}
	if _, err := os.Stat(second.LogPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a late nonowner wrote its log: %v", err)
	}

	if err := os.WriteFile(first.ReleasePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if _, err := os.Stat(DeployLockPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock was not removed after release: %v", err)
	}
}

func TestDeployLockIsNeverAutoReclaimed(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	p := base.WithAttempt("new")
	p.CLIPath = cli
	writeDeployAttempt(t, p)
	claimDeployLock(t, dir, "crashed-attempt")

	out, err := exec.Command("sh", p.ScriptPath).CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != WorkerOwnershipLostExit {
		t.Fatalf("attempt over an existing lock = %v, %v\n%s", err, exitErr, out)
	}
	owner, err := os.ReadFile(filepath.Join(DeployLockPath(dir), "owner"))
	if err != nil || string(owner) != "crashed-attempt" {
		t.Fatalf("existing lock was altered: %q, %v", owner, err)
	}
}

func TestDeployArtifactsRemovedAndLogBoundedAfterRelease(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "fake-cli")
	fake := "#!/bin/sh\ni=0\nwhile [ $i -lt 2000 ]; do echo \"line $i\"; i=$((i+1)); done\nexit 0\n"
	if err := os.WriteFile(cli, []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	p := base.WithAttempt("lifecycle")
	p.CLIPath = cli
	if err := os.WriteFile(p.BundlePath, []byte("bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDeployAttempt(t, p)
	claimDeployLock(t, dir, p.Attempt)

	cmd := exec.Command("sh", p.ScriptPath)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForLogExit(t, p.LogPath, "exit=0")
	if err := os.WriteFile(p.ReleasePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("deployment worker: %v", err)
	}
	for _, path := range []string{p.ScriptPath, p.CLIPath, p.BundlePath, p.ReleasePath, p.WorkerPath, DeployLockPath(dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("artifact %s was not removed: %v", path, err)
		}
	}
	info, err := os.Stat(p.LogPath)
	if err != nil {
		t.Fatalf("diagnostic log missing: %v", err)
	}
	if info.Size() > MaxDiagnosticLogBytes {
		t.Fatalf("log size = %d; limit = %d", info.Size(), MaxDiagnosticLogBytes)
	}
}

func TestDeployScriptRejectsDuplicateWrapperWithoutWritingResult(t *testing.T) {
	dir := t.TempDir()
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	p := base.WithAttempt("single-use")
	writeDeployAttempt(t, p)
	claimDeployLock(t, dir, p.Attempt)
	if err := os.Mkdir(p.WorkerPath, 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := exec.Command("sh", p.ScriptPath).CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != WorkerClaimedExit {
		t.Fatalf("duplicate wrapper = %v, %v", err, exitErr)
	}
	if _, err := os.Stat(p.LogPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("duplicate wrapper wrote the shared result log: %v", err)
	}
}

func TestDetachedFallbackBackgroundsUnderExecInPlaceSetsid(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// BusyBox setsid execs its command in place instead of forking.
	if err := os.WriteFile(filepath.Join(bin, "setsid"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "started")
	pidPath := filepath.Join(dir, "worker.pid")
	worker := filepath.Join(dir, "worker.sh")
	script := "#!/bin/sh\necho $$ > " + pidPath + "\necho started > " + marker +
		"\necho output-that-would-block-if-not-redirected\nexec sleep 2\n"
	if err := os.WriteFile(worker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	launch := DetachedLaunch(worker)[1]
	cmd := exec.Command(filepath.Join(bin, launch[0]), launch[1:]...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fallback launch: %v\n%s", err, out)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("exec-in-place setsid blocked for %s", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSignalLeavesDeploymentUnconfirmedAndOwned(t *testing.T) {
	for _, tc := range []struct {
		name        string
		signalChild bool
	}{
		{"wrapper", false},
		{"direct child", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cli := filepath.Join(dir, "fake-cli")
			pidPath := filepath.Join(dir, "cli.pid")
			fake := "#!/bin/sh\necho $$ > " + pidPath + "\nexec sleep 5\n"
			if err := os.WriteFile(cli, []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
			base.RemoteDir = dir
			p := base.WithAttempt("signalled")
			p.CLIPath = cli
			writeDeployAttempt(t, p)
			claimDeployLock(t, dir, p.Attempt)

			cmd := exec.Command("sh", p.ScriptPath)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			var childPID int
			for {
				data, err := os.ReadFile(pidPath)
				if err == nil {
					childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
					if childPID > 0 {
						break
					}
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("deployer child did not start")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if tc.signalChild {
				if err := syscall.Kill(childPID, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("worker wrapper: %v", err)
			}
			log, err := os.ReadFile(p.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(log), "exit=") {
				t.Fatalf("signal published a releasable terminal result: %q", log)
			}
			if !strings.Contains(string(log), "outcome unconfirmed") {
				t.Fatalf("signal did not leave an unconfirmed diagnostic: %q", log)
			}
			for _, path := range []string{DeployLockPath(dir), p.WorkerPath, p.ScriptPath} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("signal must retain ownership for recovery: %s: %v", path, err)
				}
			}
		})
	}
}

func TestCleanupInvalidatesTokenBeforeWorkerClaim(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Delay exactly the worker-claim removal so a late wrapper arrives after
	// the owner token is gone but before cleanup has finished.
	fakeRM := "#!/bin/sh\ncase \"$*\" in *.worker*) sleep 0.5 ;; esac\nexec /bin/rm \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "rm"), []byte(fakeRM), 0o755); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	p := base.WithAttempt("delayed-wrap")
	p.CLIPath = cli
	writeDeployAttempt(t, p)
	claimDeployLock(t, dir, p.Attempt)

	cmd := exec.Command("sh", p.ScriptPath)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForLogExit(t, p.LogPath, "exit=0")
	accepted, err := os.ReadFile(p.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.ReleasePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ownerPath := filepath.Join(DeployLockPath(dir), "owner")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(ownerPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("cleanup did not invalidate the owner token")
		}
		time.Sleep(10 * time.Millisecond)
	}

	late := exec.Command("sh", p.ScriptPath)
	_, err = late.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != WorkerOwnershipLostExit {
		t.Fatalf("late wrapper = %v, %v", err, exitErr)
	}
	after, err := os.ReadFile(p.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(accepted) {
		t.Fatalf("late nonowner touched the accepted log:\nbefore=%q\nafter=%q", accepted, after)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cleanup worker: %v", err)
	}
}

func TestTerminalResultSurvivesSignalUntilHostRelease(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "fake-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := NewDeployPlan(dir, PlatformRockchipStock, "bundle")
	base.RemoteDir = dir
	p := base.WithAttempt("terminal-signal")
	p.CLIPath = cli
	writeDeployAttempt(t, p)
	claimDeployLock(t, dir, p.Attempt)

	cmd := exec.Command("sh", p.ScriptPath)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForLogExit(t, p.LogPath, "exit=0")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(DeployLockPath(dir)); err != nil {
		t.Fatalf("signal after terminal success released the lock before the host marker: %v", err)
	}
	if _, err := os.Stat(p.WorkerPath); err != nil {
		t.Fatalf("signal after terminal success removed the worker claim: %v", err)
	}
	if err := os.WriteFile(p.ReleasePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("worker after release: %v", err)
	}
	if _, err := os.Stat(DeployLockPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock was not removed after host release: %v", err)
	}
}
