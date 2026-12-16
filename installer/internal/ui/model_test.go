package ui

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
	"capsulad/installer/internal/release"
)

func TestDeviceSelectsRouteToFirmwareAndAddress(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40

	// Moving the cursor does not change the checked product; space does.
	m.devFocus = 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp}); m.fatCapsula {
		t.Fatal("moving the product cursor checked Fat Capsula")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); !m.fatCapsula || m.screen != screenDevice {
		t.Fatalf("select Fat Capsula: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "[x] "+m.cat.deviceOriginal) || !strings.Contains(view, "[ ] "+m.cat.deviceMini) {
		t.Fatalf("the device select does not reflect the checked product: %q", view)
	}
	if !strings.Contains(view, "jailbroken") {
		t.Fatalf("the jailbroken-firmware note is missing from the device select: %q", view)
	}

	// The product select never submits, including on Enter.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenDevice {
		t.Fatalf("product select submitted on enter: screen=%v", m.screen)
	}
	// Only the Next button submits.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("tab did not focus the Next button")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.firmware != device.FirmwareStock {
		t.Fatalf("Fat Next: screen=%v firmware=%v", m.screen, m.firmware)
	}
	if !strings.Contains(m.View(), "<address>:5555") {
		t.Fatal("Fat Capsula should use the stock ADB address path")
	}

	// The language cursor changes only on space; pressing it does not submit.
	m.screen = screenDevice
	m.devFocus = 0
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.lang != langEN {
		t.Fatalf("moving the language cursor checked %v", m.lang)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.lang != langRU || m.screen != screenDevice {
		t.Fatalf("language select: lang=%v screen=%v", m.lang, m.screen)
	}
	m.devFocus = 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); !m.fatCapsula {
		t.Fatal("moving the product cursor unchecked Mini")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.fatCapsula || m.screen != screenDevice {
		t.Fatalf("select Mini: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("tab did not focus Next from the product select")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware || m.fatCapsula {
		t.Fatalf("Mini Next: screen=%v fatCapsula=%v", m.screen, m.fatCapsula)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.firmwareIx != 0 {
		t.Fatalf("moving the firmware cursor checked option %d", m.firmwareIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.firmwareIx != 1 {
		t.Fatalf("Mini firmware check = %d, want Alpine option", m.firmwareIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware {
		t.Fatalf("firmware enter submitted instead of checking: screen=%v", m.screen)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("tab did not focus the firmware Continue button")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.firmware != device.FirmwareAlpine {
		t.Fatalf("Mini Alpine route: screen=%v firmware=%v", m.screen, m.firmware)
	}
}

func TestFatCapsulaRouteShowsDetectedPlatformBeforeInstall(t *testing.T) {
	m := newModel(Options{ConfigDir: t.TempDir()})
	m.width, m.height = 100, 40
	m.devFocus = 1
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if !m.fatCapsula {
		t.Fatal("Fat Capsula was not selected")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.screen != screenAddress || m.firmware != device.FirmwareStock {
		t.Fatalf("Fat Next: screen=%v firmware=%v", m.screen, m.firmware)
	}
	inst, err := install.New(noopDevice{}, nil, device.PlatformFatCapsulaStock, m.opts.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	space := install.SpaceCheck{AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true}
	if _, _ = m.Update(opDoneMsg{
		kind: opPrepare, inst: inst, space: &space,
		det:      device.Detection{Platform: device.PlatformFatCapsulaStock, Arch: "aarch64"},
		auth:     install.AuthState{Configured: false, Known: true},
		host:     "capsula-fat",
		identity: device.Identity{Serial: "FAT12345", Hostname: "capsula-fat"},
	}); m.screen != screenConfirm {
		t.Fatalf("prepare -> %v, want options", m.screen)
	}
	m.focusButtons()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue -> %v, want installation summary", m.screen)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, m.platformLabel(device.PlatformFatCapsulaStock)) {
		t.Fatalf("installation summary does not show the detected Fat Capsula platform: %q", view)
	}
}

func TestCustomPasswordEditing(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passGenerate
	m.passwordReady = true

	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.formIx != 1 {
		t.Fatalf("down selected row %d, want custom password", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.passEditing {
		t.Fatal("enter on 'Set my own' should start custom-password editing")
	}
	if m.focusedInput() == nil {
		t.Fatal("custom-password field is not focused")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a-long-password")}); m.customPass.Value() != "a-long-password" {
		t.Fatalf("typed password = %q", m.customPass.Value())
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.passwordReady || m.passEditing {
		t.Fatalf("password not captured: ready=%v editing=%v", m.passwordReady, m.passEditing)
	}
}

func TestAbortConfirmation(t *testing.T) {
	newBusy := func(op opKind) *model {
		m := newModel(Options{})
		m.width, m.height = 100, 40
		m.screen = screenWorking
		m.busy = true
		m.op = op
		m.cancel = func() {}
		return m
	}

	t.Run("decline with n", func(t *testing.T) {
		m := newBusy(opNone)
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort {
			t.Fatalf("screen = %v, want abort confirmation", m.screen)
		}
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}); m.screen != screenWorking {
			t.Fatalf("declining abort returned to %v", m.screen)
		}
	})

	t.Run("enter defaults to continue", func(t *testing.T) {
		m := newBusy(opWiFiStatus)
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort {
			t.Fatalf("screen = %v, want abort", m.screen)
		}
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking || m.aborted {
			t.Fatalf("enter on default option: screen=%v aborted=%v", m.screen, m.aborted)
		}
	})

	t.Run("second ctrl+c stops non-deploy", func(t *testing.T) {
		m := newBusy(opNone)
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); m.screen != screenAbort || m.prevScreen != screenWorking {
			t.Fatalf("first ctrl+c: screen=%v prev=%v", m.screen, m.prevScreen)
		}
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
		if cmd == nil || !m.aborted || m.abortedDeploy {
			t.Fatalf("second ctrl+c: aborted=%v abortedDeploy=%v cmd=%v", m.aborted, m.abortedDeploy, cmd)
		}
	})

	t.Run("esc then y tags deploy abort", func(t *testing.T) {
		m := newBusy(opDeploy)
		if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenAbort {
			t.Fatalf("esc on working: screen = %v, want abort", m.screen)
		}
		if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}); cmd == nil || !m.aborted || !m.abortedDeploy {
			t.Fatalf("deploy abort: aborted=%v abortedDeploy=%v cmd=%v", m.aborted, m.abortedDeploy, cmd)
		}
	})
}

func TestAllScreensRender(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.hostKey = &hostKeyMsg{host: "10.0.0.2:22", fingerprint: "SHA256:abc", reply: make(chan bool, 1)}

	for _, s := range []screen{
		screenDevice, screenFirmware, screenAddress, screenConfirm, screenReview, screenWorking,
		screenShowPassword, screenChangePassword, screenWiFi, screenWiFiPass, screenWiFiManual, screenApps,
		screenMarusia, screenSummary, screenError, screenHostKey, screenAbort,
	} {
		m.screen = s
		view := m.View()
		if strings.TrimSpace(view) == "" {
			t.Fatalf("screen %v rendered nothing", s)
		}
		if got := len(strings.Split(view, "\n")); got != m.height {
			t.Fatalf("screen %v rendered %d lines, want %d", s, got, m.height)
		}
	}
}

func TestOSC52HasNoNewline(t *testing.T) {
	if strings.ContainsAny(osc52("secret"), "\r\n") {
		t.Fatal("OSC 52 payload must stay one line")
	}
}

type noopDevice struct{}

func (noopDevice) Connect(context.Context) error { return nil }
func (noopDevice) Run(context.Context, device.Command) (device.Result, error) {
	return device.Result{}, nil
}
func (noopDevice) Push(context.Context, string, string) error { return nil }
func (noopDevice) Addr() string                               { return "192.168.1.20:5555" }
func (noopDevice) Kind() string                               { return "adb" }
func (noopDevice) Close() error                               { return nil }

// blockingReviewDevice prevents deployment from advancing beyond its first
// identity read, without contacting or modifying a device.
type blockingReviewDevice struct {
	noopDevice
	started chan struct{}
	once    sync.Once
}

func (d *blockingReviewDevice) Run(ctx context.Context, _ device.Command) (device.Result, error) {
	d.once.Do(func() { close(d.started) })
	<-ctx.Done()
	return device.Result{}, ctx.Err()
}

type reviewObservation struct {
	screen screen
	view   string
}

// observeReviewModel runs the real model in Bubble Tea's event loop while
// recording what the user can see after each key.
type observeReviewModel struct {
	model *model
	keys  chan reviewObservation
}

func (o *observeReviewModel) Init() tea.Cmd { return o.model.Init() }
func (o *observeReviewModel) View() string  { return o.model.View() }
func (o *observeReviewModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	_, cmd := o.model.Update(msg)
	if _, ok := msg.(tea.KeyMsg); ok {
		o.keys <- reviewObservation{o.model.screen, o.model.View()}
	}
	return o, cmd
}

func TestKeepPasswordReviewRemainsResponsive(t *testing.T) {
	for _, stopKey := range []tea.KeyType{tea.KeyEsc, tea.KeyCtrlC} {
		t.Run(tea.KeyMsg{Type: stopKey}.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			programCtx, cancelProgram := context.WithCancel(context.Background())
			defer cancel()
			defer cancelProgram()
			dev := &blockingReviewDevice{started: make(chan struct{})}
			inst, err := install.New(dev, nil, device.PlatformRockchipStock, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m := newModel(Options{})
			m.ctx, m.cancel = ctx, cancel
			m.width, m.height = 100, 40
			m.inst = inst
			m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
			m.authState = install.AuthState{Configured: true, Known: true}
			m.passMode = passKeep
			m.screen = screenConfirm
			m.focusButtons()
			observed := &observeReviewModel{model: m, keys: make(chan reviewObservation, 4)}
			p := tea.NewProgram(observed, tea.WithContext(programCtx), tea.WithInput(nil), tea.WithOutput(io.Discard))
			m.prog = p
			done := make(chan struct{})
			var runErr error
			go func() {
				_, runErr = p.Run()
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				cancelProgram()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("installer program did not exit during cleanup")
				}
			})

			press := func(key tea.KeyType) reviewObservation {
				t.Helper()
				go p.Send(tea.KeyMsg{Type: key})
				select {
				case got := <-observed.keys:
					return got
				case <-time.After(2 * time.Second):
					t.Fatal("installer stopped responding to keyboard input")
					return reviewObservation{}
				}
			}
			if got := press(tea.KeyEnter); got.screen != screenReview || !strings.Contains(got.view, "Install capsulad") {
				t.Fatalf("continue did not show installation review: %+v", got)
			}
			select {
			case <-dev.started:
				t.Fatal("device accessed before installation was confirmed")
			default:
			}
			if got := press(tea.KeyEsc); got.screen != screenConfirm {
				t.Fatalf("escape from review returned to %v", got.screen)
			}
			if got := press(tea.KeyEnter); got.screen != screenReview {
				t.Fatalf("return to review: screen %v", got.screen)
			}
			if got := press(tea.KeyEnter); got.screen != screenWorking || !strings.Contains(got.view, m.cat.opDeploy) {
				t.Fatalf("install did not show deployment progress: %+v", got)
			}
			select {
			case <-dev.started:
			case <-time.After(2 * time.Second):
				t.Fatal("deployment did not reach the identity check")
			}
			if got := press(stopKey); got.screen != screenAbort {
				t.Fatalf("stop key did not open stop dialog: screen %v", got.screen)
			}
			press(tea.KeyCtrlC)
			select {
			case <-done:
				if runErr != nil {
					t.Fatalf("installer program exited: %v", runErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("installer program did not quit after confirming stop")
			}
		})
	}
}

type uiReleaseProvider struct {
	bundle release.Artifact
}

func (p *uiReleaseProvider) Version() string { return "test" }
func (p *uiReleaseProvider) Bundle(context.Context, string) (release.Artifact, error) {
	return p.bundle, nil
}
func (p *uiReleaseProvider) App(context.Context, string, string) (release.Artifact, error) {
	return release.Artifact{}, errors.New("unexpected app fetch")
}
func (p *uiReleaseProvider) Apps(string) ([]release.AppRef, error) { return nil, nil }

type stockPreflightDevice struct{ noopDevice }

func (stockPreflightDevice) Run(_ context.Context, cmd device.Command) (device.Result, error) {
	if len(cmd.Args) > 0 && cmd.Args[0] == "df" {
		return device.Result{Stdout: []byte("Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/data 1000000 100 900000 1% /data\n")}, nil
	}
	return device.Result{}, nil
}

func TestMissingOptionalAppsManifestFallsBackToCoreProviderForStockPreflight(t *testing.T) {
	bundlePath := filepath.Join(t.TempDir(), "bundle.tar.gz")
	file, err := os.Create(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "capsulad", Typeflag: tar.TypeReg, Mode: 0o755, Size: 6}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("daemon")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	core := &uiReleaseProvider{bundle: release.Artifact{Path: bundlePath}}
	appsErr := errors.New("optional app manifest unavailable")
	provider, err := selectAppProvider(core, nil, appsErr, false)
	if err != nil {
		t.Fatalf("optional app manifest error: %v", err)
	}
	if provider != core {
		t.Fatal("missing optional app manifest should retain the core provider")
	}
	if got, err := selectAppProvider(core, nil, appsErr, true); err != appsErr || got != nil {
		t.Fatalf("explicit app channel error = (%v, %v), want (nil, original error)", got, err)
	}

	inst, err := install.New(stockPreflightDevice{}, provider, device.PlatformRockchipStock, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	space, err := inst.PreflightStock(context.Background())
	if err != nil {
		t.Fatalf("stock preflight with core provider fallback: %v", err)
	}
	if !space.OK || space.StagedDaemon != 6 {
		t.Fatalf("stock preflight = %+v", space)
	}
}

func TestOpDoneTransitions(t *testing.T) {
	m := newModel(Options{ConfigDir: t.TempDir()})
	m.width, m.height = 100, 40
	inst, err := install.New(noopDevice{}, nil, device.PlatformRockchipStock, m.opts.ConfigDir)
	if err != nil {
		t.Fatal(err)
	}
	space := install.SpaceCheck{AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true}
	if _, _ = m.Update(opDoneMsg{
		kind: opPrepare, inst: inst, space: &space,
		det:      device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"},
		auth:     install.AuthState{Configured: false, Known: true},
		jingle:   true,
		host:     "capsula-mini",
		identity: device.Identity{Serial: "SN12345", Hostname: "capsula-mini"},
	}); m.screen != screenConfirm {
		t.Fatalf("prepare -> %v, want confirm", m.screen)
	}
	if m.generated == "" {
		t.Fatal("prepare did not generate a password")
	}
	if !strings.Contains(m.View(), "Installation options") {
		t.Fatal("options form missing")
	}
	if !strings.Contains(ansi.Strip(m.View()), "[x] "+m.cat.optJingle) {
		t.Fatal("options did not preselect the enabled startup jingle")
	}
	// The form is step 4; continuing opens the separate installation summary.
	m.focusButtons()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue -> %v, want installation summary", m.screen)
	}
	if !strings.Contains(m.View(), "Install capsulad") {
		t.Fatal("installation summary missing")
	}

	if _, _ = m.Update(opDoneMsg{kind: opDeploy, deploy: &install.DeployResult{Exit: 0}, fingerprint: "AA:BB"}); m.screen != screenShowPassword {
		t.Fatalf("deploy -> %v, want password", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{
		kind:     opWiFiStatus,
		wifi:     install.WiFi{State: "disconnected", APActive: true, APSSID: "Capsula", APPasswordHint: "hint"},
		networks: []install.Network{{SSID: "Home", Security: "wpa2", SignalDBM: -40}},
	}); m.screen != screenWiFi {
		t.Fatalf("wifi status -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opWiFiConnect, wifi: install.WiFi{State: "connected", SSID: "Home", IPAddress: "192.168.1.21"}}); m.screen != screenApps {
		t.Fatalf("wifi connect -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opApps, results: []install.AppResult{{ID: "org.capsulad.simon", Name: "Simon Says", Status: "installed"}}}); m.screen != screenSummary {
		t.Fatalf("apps -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaProbe, marusia: install.MarusiaResult{Skipped: true}}); m.screen != screenMarusia {
		t.Fatalf("marusia probe -> %v", m.screen)
	}
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaToken, marusia: install.MarusiaResult{TokenSet: true}}); m.screen != screenSummary {
		t.Fatalf("marusia token -> %v", m.screen)
	}
	m.screen = screenChangePassword
	m.pendingPass = "a-long-password"
	if _, _ = m.Update(opDoneMsg{kind: opChangePassword}); m.screen != screenShowPassword || m.generated != "a-long-password" {
		t.Fatalf("change password -> %v, generated=%q", m.screen, m.generated)
	}
	if m.pendingPass != "" {
		t.Fatal("pending password was not cleared")
	}

	if _, _ = m.Update(opDoneMsg{kind: opDeploy, err: errors.New("boom")}); m.screen != screenError {
		t.Fatalf("deploy error -> %v", m.screen)
	}
	if !m.errCanAddr {
		t.Fatal("deploy error should offer address re-entry")
	}
	if !m.errCanBack || m.backScreen != screenReview {
		t.Fatalf("deploy error back target = %v (canBack=%v), want installation summary", m.backScreen, m.errCanBack)
	}
}

func TestWiFiSecuritySelection(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40

	// Enter only checks the network; the Join button submits.
	m.screen = screenWiFi
	m.networks = []install.Network{{SSID: "Cafe", Security: "", SignalDBM: -50}}
	m.wifiIx = 0
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFi || m.wifiIx != 0 {
		t.Fatalf("open selection submitted: security=%q screen=%v", m.wifiSecurity, m.screen)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("tab did not focus the Wi-Fi Join button")
	}
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.wifiSecurity != "open" || m.screen != screenWorking {
		t.Fatalf("open selection: security=%q screen=%v cmd=%v", m.wifiSecurity, m.screen, cmd)
	}

	// A secured scan result keeps its mode and asks for a passphrase.
	m.busy = false
	m.screen = screenWiFi
	m.networks = []install.Network{{SSID: "Home", Security: "WPA2", SignalDBM: -40}}
	m.wifiIx = 0
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFi {
		t.Fatalf("secured Enter submitted to %v", m.screen)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("tab did not focus the Wi-Fi Join button")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass || m.wifiSecurity != "WPA2" {
		t.Fatalf("secured selection: security=%q screen=%v", m.wifiSecurity, m.screen)
	}

	// Manual open entry also passes open explicitly.
	m.screen = screenWiFiManual
	m.wifiManual = true
	m.wifiOpen = true
	m.wifiSSIDInput.SetValue("Cafe")
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.wifiSecurity != "open" || m.screen != screenWorking {
		t.Fatalf("manual open: security=%q screen=%v cmd=%v", m.wifiSecurity, m.screen, cmd)
	}

	// Manual secured entry leaves the backend's WPA2 default.
	m.busy = false
	m.wifiOpen = false
	m.screen = screenWiFiManual
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass || m.wifiSecurity != "" {
		t.Fatalf("manual secured: security=%q screen=%v", m.wifiSecurity, m.screen)
	}
}

func TestFirstScreenSelectOrderAndLanguage(t *testing.T) {
	m := newModel(Options{})
	if m.lang != langEN || m.devFocus != 0 {
		t.Fatalf("defaults: lang=%v focus=%d", m.lang, m.devFocus)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.lang != langEN {
		t.Fatalf("down changed language without space: %v", m.lang)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.lang != langRU || m.screen != screenDevice {
		t.Fatalf("space selected language %v screen %v", m.lang, m.screen)
	}
	if !strings.Contains(m.View(), "Выберите язык и устройство") {
		t.Fatal("Russian catalog was not applied")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyUp}); m.lang != langRU {
		t.Fatalf("up changed language without space: %v", m.lang)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.lang != langEN {
		t.Fatalf("row = %v, want English", m.lang)
	}
	m.devFocus = 1
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); !m.buttonFocus {
		t.Fatal("down did not focus Next")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware {
		t.Fatalf("next on Mini -> %v, want firmware", m.screen)
	}
}

func TestDeviceArrowOnlyNavigation(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	if m.screen != screenDevice || m.devFocus != 0 || m.buttonFocus {
		t.Fatalf("initial device state: screen=%v focus=%d/%v", m.screen, m.devFocus, m.buttonFocus)
	}

	// Move through the language rows, then cross to the device select.
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.lang != langEN || m.devFocus != 0 {
		t.Fatalf("language down changed the check: lang=%v focus=%d", m.lang, m.devFocus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if m.lang != langRU || m.devFocus != 0 {
		t.Fatalf("language space: lang=%v focus=%d", m.lang, m.devFocus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.devFocus != 1 || m.buttonFocus || m.productSelect.index() != 0 {
		t.Fatalf("language bottom did not enter the device select at its top: focus=%d/%v index=%d", m.devFocus, m.buttonFocus, m.productSelect.index())
	}

	// Walk the device list from its top row and then into Next.
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.productSelect.index() != 1 || m.buttonFocus {
		t.Fatalf("device down: index=%d focus=%v", m.productSelect.index(), m.buttonFocus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("device bottom did not reach Next: focus=%v/%d", m.buttonFocus, m.buttonIx)
	}

	// Left/right traverse the sections without Tab.
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if m.buttonFocus || m.devFocus != 1 {
		t.Fatalf("left from Next: focus=%v/%d", m.buttonFocus, m.devFocus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if !m.buttonFocus {
		t.Fatal("right did not return to Next")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.buttonFocus || m.devFocus != 1 {
		t.Fatalf("up from Next: focus=%v/%d", m.buttonFocus, m.devFocus)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if m.devFocus != 0 || m.buttonFocus {
		t.Fatalf("left did not reach language: focus=%d/%v", m.devFocus, m.buttonFocus)
	}

	// Down walks the device list from its top and then reaches the button.
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus {
		t.Fatal("down did not focus Next")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenFirmware {
		t.Fatalf("arrow-only Next -> %v, want firmware", m.screen)
	}
}

func TestDeviceSectionLabelsAreNotSelectRows(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	view := m.View()
	for _, label := range []string{"Language:", "Device:"} {
		if !strings.Contains(view, label) {
			t.Fatalf("section label %q missing: %q", label, view)
		}
		if strings.Contains(view, "▸ "+label) {
			t.Fatalf("section label %q is styled as a selected row", label)
		}
	}
	m.screen = screenAddress
	m.firmware = device.FirmwareStock
	view = m.View()
	if !strings.Contains(view, "Connected ADB devices:") {
		t.Fatal("ADB section label is missing its heading styling")
	}
}

func TestUnfocusedListsHideCursorArrow(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	language := "▸ [x] English (UK)"
	product := "▸ [x] Capsula Mini"
	check := func(stage string, languageArrow, productArrow bool) {
		view := ansi.Strip(m.View())
		if strings.Contains(view, language) != languageArrow {
			t.Fatalf("%s: language arrow = %v, want %v", stage, !languageArrow, languageArrow)
		}
		if strings.Contains(view, product) != productArrow {
			t.Fatalf("%s: product arrow = %v, want %v", stage, !productArrow, productArrow)
		}
	}
	check("language focused", true, false)
	m.devFocus = 1
	check("product focused", false, true)
	m.buttonFocus = true
	check("buttons focused", false, false)
}

func TestListRowsUseCheckboxColumn(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "[x] English") || !strings.Contains(view, "[ ] Русский") {
		t.Fatalf("language checkboxes are missing: %q", view)
	}

	m.screen = screenFirmware
	m.firmwareIx = 0
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "[x] "+m.cat.firmwareStock) || !strings.Contains(view, "[ ] "+m.cat.firmwareAlpine) {
		t.Fatalf("firmware checkboxes are missing: %q", view)
	}

	m.screen = screenAddress
	m.firmware = device.FirmwareStock
	m.adbDevices = []device.ADBDevice{
		{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"},
		{Serial: "192.168.1.50:5555", State: device.ADBConnected, Platform: "Capsule-15"},
	}
	m.addrRow = 0
	view = ansi.Strip(m.View())
	usb := strings.Index(view, "[x] usb-one")
	tcp := strings.Index(view, "[ ] "+m.cat.adbUseTCP)
	if usb < 0 || tcp < 0 || usb > tcp || !strings.Contains(view, "Capsule-14") {
		t.Fatalf("ADB/TCP rows missing or out of order (usb=%d tcp=%d): %q", usb, tcp, view)
	}
	m.addrRow = 2
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "[x] "+m.cat.adbUseTCP) {
		t.Fatalf("TCP checkbox is missing when selected: %q", view)
	}

	m.screen = screenApps
	m.appSelected[install.Catalogue[0].ID] = true
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "[x] "+install.Catalogue[0].Name) {
		t.Fatalf("app checkbox is missing: %q", view)
	}
}

func TestWiFiAndADBListsCheckWithSpace(t *testing.T) {
	for _, key := range []tea.KeyType{tea.KeySpace, tea.KeyEnter} {
		t.Run(tea.KeyMsg{Type: key}.String(), func(t *testing.T) {
			m := newModel(Options{})
			m.width, m.height = 100, 40
			m.screen = screenWiFi
			m.networks = []install.Network{
				{SSID: "one", Security: "WPA2", SignalDBM: -40},
				{SSID: "two", Security: "WPA2", SignalDBM: -50},
			}
			m.wifiIx = 0
			m.View()
			m.Update(tea.KeyMsg{Type: tea.KeyDown})
			if m.wifiIx != 0 {
				t.Fatalf("wifi cursor move checked %d", m.wifiIx)
			}
			m.Update(tea.KeyMsg{Type: key})
			if m.wifiIx != 1 || m.screen != screenWiFi {
				t.Fatalf("wifi %v checked=%d screen=%v", key, m.wifiIx, m.screen)
			}

			m.screen = screenAddress
			m.firmware = device.FirmwareStock
			m.adbDevices = []device.ADBDevice{
				{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"},
				{Serial: "usb-two", State: device.ADBConnected, USB: true, TransportID: "2", Platform: "Capsule-15"},
			}
			m.addrRow = 0
			m.View()
			m.Update(tea.KeyMsg{Type: tea.KeyDown})
			if m.addrRow != 0 {
				t.Fatalf("ADB cursor move checked row %d", m.addrRow)
			}
			m.Update(tea.KeyMsg{Type: key})
			if m.addrRow != 1 || m.screen != screenAddress || m.op != opNone {
				t.Fatalf("ADB %v checked row=%d screen=%v op=%v", key, m.addrRow, m.screen, m.op)
			}

			m.screen = screenApps
			m.appIx = 0
			m.appSelected = map[string]bool{}
			m.View()
			m.Update(tea.KeyMsg{Type: tea.KeyDown})
			if m.appIx != 1 || m.appSelected[install.Catalogue[0].ID] {
				t.Fatalf("app cursor move checked index=%d", m.appIx)
			}
			m.Update(tea.KeyMsg{Type: key})
			if !m.appSelected[install.Catalogue[1].ID] || m.screen != screenApps {
				t.Fatalf("app %v checked=%v screen=%v", key, m.appSelected, m.screen)
			}
		})
	}
}

func TestActionButtonsSubmitAfterListChecks(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenAddress
	m.firmware = device.FirmwareStock
	m.adbDevices = []device.ADBDevice{{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"}}
	m.selectADBRow(0)
	m.View()
	m.buttonFocus = true
	m.buttonIx = 0
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.op != opPrepare {
		t.Fatalf("address Connect button: op=%v cmd=%v", m.op, cmd)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenApps
	m.View()
	m.buttonFocus = true
	m.buttonIx = 0
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil || m.screen != screenWorking || m.op != opApps {
		t.Fatalf("apps Install button: screen=%v op=%v cmd=%v", m.screen, m.op, cmd)
	}
}

func TestListBottomReachesButtons(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40

	m.screen = screenFirmware
	m.firmwareIx = 0
	m.View()
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("firmware bottom did not reach buttons: focus=%v/%d", m.buttonFocus, m.buttonIx)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenAddress
	m.firmware = device.FirmwareStock
	m.adbDevices = []device.ADBDevice{{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"}}
	m.addrRow = 0
	m.View()
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("address bottom did not reach buttons: focus=%v/%d", m.buttonFocus, m.buttonIx)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	m.networks = []install.Network{{SSID: "one", Security: "WPA2", SignalDBM: -40}, {SSID: "two", Security: "WPA2", SignalDBM: -50}}
	m.wifiIx = 0
	m.View()
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("Wi-Fi bottom did not reach buttons: focus=%v/%d", m.buttonFocus, m.buttonIx)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenApps
	m.appIx = len(install.Catalogue) - 1
	m.View()
	m.appsSelect.selectIndex(m.appIx)
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("apps bottom did not reach buttons: focus=%v/%d", m.buttonFocus, m.buttonIx)
	}

}

func TestArrowsFocusButtonsOnPagesWithoutLists(t *testing.T) {
	for _, screen := range []screen{screenReview, screenShowPassword, screenSummary, screenWorking} {
		m := newModel(Options{})
		m.width, m.height = 100, 40
		m.screen = screen
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
		if !m.buttonFocus {
			t.Fatalf("screen %v: down did not focus the buttons", m.screen)
		}
	}

	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.View()
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus {
		t.Fatal("form continue row did not lead down to the buttons")
	}
}

func TestOptionsTakeSelectAndCheckboxStyles(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passGenerate
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.formIx = m.formRowIndex(rowPassGenerate)
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "▸ [x] "+m.cat.passGenerate) || !strings.Contains(view, "[ ] "+m.cat.passCustom) {
		t.Fatalf("password options are not the shared select style: %q", view)
	}
	if got := strings.Count(view, m.cat.buttonContinue); got != 1 {
		t.Fatalf("options screen shows %d Continue labels, want only the action bar", got)
	}

	m.formIx = m.formRowIndex(rowJingle)
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "[ ] "+m.cat.optJingle) {
		t.Fatalf("startup jingle is not an unchecked checkbox: %q", view)
	}
	m.Update(tea.KeyMsg{Type: tea.KeySpace})
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "[x] "+m.cat.optJingle) {
		t.Fatalf("startup jingle did not toggle its checkbox: %q", view)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); !m.buttonFocus {
		t.Fatal("down from the last form row did not focus the action bar")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("action-bar Continue landed on %v", m.screen)
	}
}

func TestModalActionRowsMatchStopStyle(t *testing.T) {
	for _, s := range []screen{screenError, screenHostKey, screenAbort} {
		m := newModel(Options{})
		m.screen = s
		if got := len(m.buttons()); got != 0 {
			t.Fatalf("screen %v has %d bottom buttons, want 0", s, got)
		}
	}

	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.showError(opDoneMsg{kind: opDeploy, err: errors.New("boom")})
	actions := m.errorActions()
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "▸ "+actions[0].label) {
		t.Fatalf("error action is not the shared pointer style: %q", view)
	}
	if strings.Contains(view, "[ "+actions[0].label+" ]") {
		t.Fatalf("error action is still styled as a boxed button: %q", view)
	}

	m.screen = screenHostKey
	m.hostKey = &hostKeyMsg{host: "capsula", fingerprint: "SHA256:test", reply: make(chan bool, 1)}
	view = ansi.Strip(m.View())
	if !strings.Contains(view, "▸ "+m.cat.trustContinue) || strings.Contains(view, "[y]") {
		t.Fatalf("host-key choices are not the shared pointer style: %q", view)
	}
}

func TestSoleQuitButtonAlwaysFocused(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenSummary
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.buttonIx != 0 || len(m.buttons()) != 1 {
		t.Fatalf("sole quit button focus=%v/%d buttons=%d", m.buttonFocus, m.buttonIx, len(m.buttons()))
	}
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyUp}, {Type: tea.KeyLeft}, {Type: tea.KeyRight}, {Type: tea.KeyTab},
	} {
		m.Update(key)
		if !m.buttonFocus || m.buttonIx != 0 {
			t.Fatalf("%s moved focus away from the sole quit button", key.String())
		}
	}
	if !strings.Contains(ansi.Strip(m.View()), m.cat.hintComplete) {
		t.Fatal("sole quit screen does not show the quit hint")
	}
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil {
		t.Fatal("enter on the sole quit button did not quit")
	}
}

func TestMarusiaTokenFocus(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWorking
	if _, _ = m.Update(opDoneMsg{kind: opMarusiaProbe, marusia: install.MarusiaResult{Skipped: true}}); m.screen != screenMarusia {
		t.Fatalf("screen = %v, want Marusia", m.screen)
	}
	if m.focusedInput() == nil {
		t.Fatal("Marusia token field was not focused")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("tok")}); m.marusiaToken.Value() != "tok" {
		t.Fatalf("token value = %q", m.marusiaToken.Value())
	}
}

func TestChangePasswordKeepsAppliedValue(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenShowPassword
	m.passMode = passCustom
	m.customPass.SetValue("applied-password")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}); m.screen != screenChangePassword {
		t.Fatalf("screen = %v, want change password", m.screen)
	}
	if m.passMode != passGenerate || m.generated != "applied-password" {
		t.Fatalf("applied value lost: mode=%v generated=%q", m.passMode, m.generated)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenShowPassword {
		t.Fatalf("screen = %v, want password", m.screen)
	}
	if m.chosenPassword() != "applied-password" {
		t.Fatalf("chosen password = %q", m.chosenPassword())
	}
}

func TestIdentityAcknowledgement(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 50
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.identity = device.Identity{Hostname: "capsula-mini"}
	m.identityRequired = true
	m.passMode = passGenerate
	m.generated = "generated-password-1234"
	m.passwordReady = true

	// Letter shortcuts are gone; only arrow navigation and enter work.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}); m.identityAck {
		t.Fatal("x should not toggle the identity row")
	}

	m.focusButtons()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenConfirm {
		t.Fatalf("continue without identity acknowledgement -> %v", m.screen)
	}
	if !strings.Contains(m.status, "stable serial") {
		t.Fatalf("status = %q", m.status)
	}
	if m.formIx != m.formRowIndex(rowIdentityAck) {
		t.Fatalf("cursor moved to %d, want the identity row", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.identityAck {
		t.Fatal("enter did not acknowledge the identity warning")
	}
	m.focusButtons()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenReview {
		t.Fatalf("continue after acknowledgement -> %v, want summary", m.screen)
	}
}

func TestSanitizesUntrustedTerminalText(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 50
	m.screen = screenWiFi
	m.networks = []install.Network{{
		SSID:      "evil\x1b]52;c;Zm9v\x07Home",
		Security:  "wpa2\x1b[31m",
		SignalDBM: -40,
	}}
	view := m.View()
	if strings.Contains(view, "\x1b]52") || strings.Contains(view, "\x07") {
		t.Fatalf("control sequence reached the view: %q", view)
	}
	if !strings.Contains(view, "evil") || !strings.Contains(view, "Home") {
		t.Fatalf("sanitising dropped the visible text: %q", view)
	}

	m.screen = screenShowPassword
	m.passMode = passGenerate
	m.generated = "pass\x1b[31m"
	view = m.View()
	if strings.Contains(view, "pass\x1b[31m") || !strings.Contains(view, `pass\x1b[31m`) {
		t.Fatalf("password control bytes were not escaped: %q", view)
	}
	if got := escapeControls("a\x1b\x07b"); got != `a\x1b\x07b` {
		t.Fatalf("escapeControls = %q", got)
	}

	m.logs = nil
	m.appendLog("line\x1b]52;c;bad\x07ok")
	if strings.Contains(strings.Join(m.logs, "\n"), "\x1b") || strings.Contains(strings.Join(m.logs, "\n"), "\x07") {
		t.Fatalf("log retained controls: %q", m.logs)
	}
}

func TestManualSSIDThenPassphraseTyping(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	m.networks = nil
	m.wifiIx = 0

	// The Manual action opens the SSID form; Enter on an empty list only checks.
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFi {
		t.Fatalf("enter on an empty Wi-Fi list submitted to %v", m.screen)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")}); m.screen != screenWiFiManual {
		t.Fatalf("screen = %v, want manual SSID", m.screen)
	}
	if m.focusedInput() != &m.wifiSSIDInput {
		t.Fatal("SSID field is not focused")
	}

	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("HomeNet")})
	if m.wifiSSIDInput.Value() != "HomeNet" {
		t.Fatalf("SSID value = %q", m.wifiSSIDInput.Value())
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiPass {
		t.Fatalf("screen = %v, want passphrase", m.screen)
	}
	// Regression: the passphrase field must receive focus after the manual
	// SSID form, otherwise every typed character is dropped.
	if m.focusedInput() != &m.wifiPassInput {
		t.Fatal("passphrase field is not focused after manual SSID entry")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("secret-pass")})
	if m.wifiPassInput.Value() != "secret-pass" {
		t.Fatalf("passphrase value = %q", m.wifiPassInput.Value())
	}
}

func TestFormAndSummaryFitSmallTerminal(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 80, 24
	m.screen = screenConfirm
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.passMode = passGenerate
	m.backup = &device.BackupResult{
		Path:    "/Users/me/.config/capsulad-installer/backups/capsula-mini-20261123.tar.gz",
		Bytes:   12 << 20,
		Entries: 34,
	}
	m.space = &install.SpaceCheck{
		AvailableBytes: 1 << 30, RequiredBytes: 8 << 20, OK: true,
		ReserveBytes: 8 << 20, BundleBytes: 24 << 20, AppBytes: 40 << 20,
	}

	// Step 4: the options form and its continue action.
	view := m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("form view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation options", "Continue"} {
		if !strings.Contains(view, want) {
			t.Fatalf("form hides %q at 24 rows", want)
		}
	}

	// Step 5: the installation summary and its install action.
	m.screen = screenReview
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("summary view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation summary", "Install capsulad"} {
		if !strings.Contains(view, want) {
			t.Fatalf("summary hides %q at 24 rows", want)
		}
	}

	// Step 6: the completion summary states what was preserved.
	m.screen = screenSummary
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("completion view is %d lines, terminal is %d", len(lines), m.height)
	}
	for _, want := range []string{"Installation complete", "Nothing was deleted"} {
		if !strings.Contains(view, want) {
			t.Fatalf("completion hides %q at 24 rows", want)
		}
	}
	m.screen = screenReview

	// A shorter terminal clips, and then says how to scroll.
	m.height = 12
	view = m.View()
	if lines := strings.Split(view, "\n"); len(lines) > m.height {
		t.Fatalf("short view is %d lines, terminal is %d", len(lines), m.height)
	}
	if !strings.Contains(strings.Split(view, "\n")[len(strings.Split(view, "\n"))-1], "pgup/pgdn") {
		t.Fatalf("clipped view has no scroll hint: %q", view)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgDown}); m.scroll == 0 {
		t.Fatal("pgdown did not scroll the body")
	}
}

func TestAppInstallDiagnosticWrapsInSummary(t *testing.T) {
	m := newModel(Options{})
	m.appResults = []install.AppResult{{
		Name: "OpenCapsula", Status: "failed",
		Detail: "install: app org.capsulad.opencapsula is running; stop it before replacing the package",
	}}
	summary := m.viewSummary(48)
	if !strings.Contains(strings.Join(strings.Fields(summary), " "), "stop it before replacing the package") {
		t.Fatalf("missing actionable diagnostic:\n%s", summary)
	}
	for _, line := range strings.Split(summary, "\n") {
		if strings.Contains(line, "OpenCapsula") && strings.Contains(line, "replacing the package") {
			t.Fatalf("app diagnostic was not wrapped:\n%s", summary)
		}
	}
}

func TestErrorScreenMenuSelectsAction(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.showError(opDoneMsg{kind: opDeploy, err: errors.New("boom")})
	if m.screen != screenError {
		t.Fatalf("screen = %v, want error", m.screen)
	}
	acts := m.errorActions()
	if acts[0].key != "r" {
		t.Fatalf("first action = %q, want retry", acts[0].key)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); acts[m.errIx].key != "a" {
		t.Fatalf("down selected %q, want change-address", acts[m.errIx].key)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace}); m.screen != screenAddress || m.fieldIx != 0 {
		t.Fatalf("space on change-address: screen=%v field=%d", m.screen, m.fieldIx)
	}

	m.showError(opDoneMsg{kind: opDeploy, err: errors.New("boom")})
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress || m.fieldIx != 0 {
		t.Fatalf("enter on change-address: screen=%v field=%d", m.screen, m.fieldIx)
	}
}

func TestAddressTabMovesInputFocus(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenAddress
	m.firmware = device.FirmwareAlpine
	m.focusField()
	if m.focusedInput() != &m.addrInput {
		t.Fatal("address field is not focused on entry")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); m.fieldIx != 1 || m.focusedInput() != &m.sshUserInput {
		t.Fatalf("tab: field=%d focused=%v", m.fieldIx, m.focusedInput() == &m.sshUserInput)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if m.sshUserInput.Value() == "root" {
		t.Fatalf("typing went to the wrong field: ssh user = %q", m.sshUserInput.Value())
	}
}

func TestTextFieldsMoveFocusWithArrows(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenAddress
	m.firmware = device.FirmwareAlpine
	m.focusField()
	if m.focusedInput() != &m.addrInput {
		t.Fatal("address field is not focused")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.fieldIx != 1 || m.focusedInput() != &m.sshUserInput {
		t.Fatalf("down moved to field %d (%v)", m.fieldIx, m.focusedInput() == &m.sshUserInput)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.fieldIx != 0 || m.focusedInput() != &m.addrInput {
		t.Fatalf("up moved to field %d", m.fieldIx)
	}

	m.screen = screenWiFiPass
	m.focusField()
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if !m.buttonFocus || m.focusedInput() != nil {
		t.Fatalf("Wi-Fi pass down: button=%v input=%v", m.buttonFocus, m.focusedInput())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.buttonFocus || m.focusedInput() != &m.wifiPassInput {
		t.Fatalf("Wi-Fi pass up: button=%v input=%v", m.buttonFocus, m.focusedInput() == &m.wifiPassInput)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.formIx = m.formRowIndex(rowPassCustom)
	m.passMode = passCustom
	m.passEditing = true
	m.customPass.SetValue("a-long-password")
	m.focusField()
	m.Update(tea.KeyMsg{Type: tea.KeyDown})
	if m.passEditing || m.formIx != m.formRowIndex(rowJingle) {
		t.Fatalf("custom password down: editing=%v row=%d", m.passEditing, m.formIx)
	}
}

func TestCatalogsComplete(t *testing.T) {
	check := func(c *catalog, name string) {
		v := reflect.ValueOf(*c)
		for i := range v.NumField() {
			f := v.Field(i)
			field := v.Type().Field(i).Name
			switch f.Kind() {
			case reflect.String:
				if strings.TrimSpace(f.String()) == "" {
					t.Errorf("%s.%s is empty", name, field)
				}
			case reflect.Int:
				if f.Int() <= 0 {
					t.Errorf("%s.%s = %d", name, field, f.Int())
				}
			case reflect.Map:
				if f.IsNil() || f.Len() == 0 {
					t.Errorf("%s.%s is empty", name, field)
				}
			}
		}
	}
	check(&enCatalog, "en")
	check(&ruCatalog, "ru")
	for id := range enCatalog.appDescriptions {
		if ruCatalog.appDescriptions[id] == "" {
			t.Errorf("missing Russian app description for %s", id)
		}
	}
	for p := range enCatalog.platformLabels {
		if ruCatalog.platformLabels[p] == "" {
			t.Errorf("missing Russian platform label for %s", p)
		}
	}
}

func TestAppMetadataOverridesCatalogueText(t *testing.T) {
	m := newModel(Options{})
	radio, ok := install.AppByID("org.capsulad.radio")
	if !ok {
		t.Fatal("radio missing from catalogue")
	}
	m.appMeta = map[string]release.AppMeta{
		"org.capsulad.radio": {Name: "Radio From Package", Description: "Full package description."},
	}

	if got := m.appName(radio); got != "Radio From Package" {
		t.Fatalf("English name = %q", got)
	}
	if got := m.appDescription(radio); got != "Full package description." {
		t.Fatalf("English description = %q", got)
	}

	m.lang = langRU
	m.cat = catalogFor(langRU)
	if got := m.appDescription(radio); got != "Воспроизведение интернет-радио" {
		t.Fatalf("Russian description = %q", got)
	}

	// With no package metadata, the built-in catalogue remains the fallback.
	m.appMeta = nil
	if got := m.appDescription(radio); got != "Воспроизведение интернет-радио" {
		t.Fatalf("Russian fallback = %q", got)
	}
	m.lang = langEN
	m.cat = catalogFor(langEN)
	if got := m.appDescription(radio); got != "Play internet radio stations" {
		t.Fatalf("English fallback = %q", got)
	}
}

func TestAppMenuRowsStayBounded(t *testing.T) {
	m := newModel(Options{})
	m.appMeta = map[string]release.AppMeta{
		"org.capsulad.radio": {
			Name:        "Internet Radio",
			Description: "Internet radio player: keeps a station list, fetches and decodes one MP3 stream in-process through the shared capsulad network stack.",
		},
	}
	radio, _ := install.AppByID("org.capsulad.radio")
	got := clipText(m.appDescription(radio), appDescWidth)
	if ansi.StringWidth(got) > appDescWidth {
		t.Fatalf("menu description = %q (%d cells)", got, ansi.StringWidth(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("long description was not clipped: %q", got)
	}
}

func TestRussianRenderingAndInputPreserved(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 80, 30
	m.addrInput.SetValue("192.168.1.42")
	m.setLanguage(langRU)
	if m.addrInput.Value() != "192.168.1.42" {
		t.Fatal("switching language cleared the address")
	}
	if got := m.addrInput.Placeholder; got != ruCatalog.addrPlaceholder {
		t.Fatalf("placeholder = %q", got)
	}
	if !strings.Contains(m.View(), "Язык") || !strings.Contains(m.View(), "Устройство") {
		t.Fatal("Russian first screen missing")
	}
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.generated = "generated-password-1234"
	m.passwordReady = true
	if !strings.Contains(m.View(), "Параметры установки") || !strings.Contains(m.View(), "Далее") {
		t.Fatal("Russian options form missing")
	}
	m.screen = screenReview
	m.det = device.Detection{Platform: device.PlatformRockchipStock, Arch: "aarch64"}
	if !strings.Contains(m.View(), "Сводка установки") || !strings.Contains(m.View(), "Установить capsulad") {
		t.Fatal("Russian installation summary missing")
	}
}

func TestFormHasNoLetterShortcuts(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.formIx = m.formRowIndex(rowJingle)
	jingle := m.keepJingle
	for _, ch := range []string{"j", "a", "f", "x", "1", "2", "3"} {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(ch)})
	}
	if m.keepJingle != jingle || m.forceInstall || m.passEditing || m.formIx != m.formRowIndex(rowJingle) {
		t.Fatal("a letter shortcut changed the form")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.keepJingle == jingle {
		t.Fatal("enter on the jingle row did not toggle it")
	}
	m.identityRequired = true
	m.formIx = m.formRowIndex(rowIdentityAck)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" ")}); !m.identityAck {
		t.Fatal("space on the acknowledgement row did not toggle it")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnd}); m.formIx != m.formRowIndex(rowIdentityAck) {
		t.Fatalf("end selected row %d, want the last form row", m.formIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyHome}); m.formIx != 0 {
		t.Fatalf("home selected row %d, want the first row", m.formIx)
	}
}

func TestManualSSIDRejectsUnsafeValue(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFiManual
	m.wifiManual = true
	m.wifiSSIDInput.SetValue("-evil")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWiFiManual {
		t.Fatalf("unsafe manual SSID advanced to %v", m.screen)
	}
	if !strings.Contains(m.status, "starts with") {
		t.Fatalf("status = %q", m.status)
	}
}

func TestADBDiscoveryListsDevicesWithoutAutoStarting(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	m.adbDevices = []device.ADBDevice{
		{Serial: "usb-one", State: device.ADBConnected, USB: true, TransportID: "1", Platform: "Capsule-14"},
		{Serial: "usb-two", State: device.ADBConnected, USB: true, TransportID: "2", Platform: "Capsule-15"},
	}
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverADB, adbDevices: m.adbDevices})
	if m.screen != screenAddress {
		t.Fatalf("discovery changed screen to %v", m.screen)
	}
	if m.op != opNone {
		t.Fatalf("discovery started operation %v without user confirmation", m.op)
	}
	if len(m.adbDevices) != 2 || m.usbSerial != "usb-one" {
		t.Fatalf("devices = %+v serial=%q", m.adbDevices, m.usbSerial)
	}
	m.selectADBRow(1)
	if m.usbSerial != "usb-two" || m.usbTransportID != "2" {
		t.Fatalf("second device not selected: %+v", m)
	}
	if _, cmd := m.startSelectedADB(); cmd == nil || m.op != opPrepare {
		t.Fatalf("selecting a connected device did not start prepare: op=%v cmd=%v", m.op, cmd)
	}
}

func TestADBDiscoverySelectsManualTCPForEmptyList(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverADB, adbDevices: nil})
	if !m.addrEditing || m.focusedInput() != &m.addrInput {
		t.Fatal("empty discovery should focus the TCP address field")
	}
	if m.usbTransport {
		t.Fatal("manual TCP unexpectedly selected a USB transport")
	}
}

func TestADBDiscoveryErrorStaysOnAddressScreen(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	_, _ = m.applyOpDone(opDoneMsg{kind: opDiscoverADB, err: errors.New("adb missing")})
	if m.screen != screenAddress || m.adbScanning {
		t.Fatalf("discovery error screen=%v scanning=%v", m.screen, m.adbScanning)
	}
	if !strings.Contains(m.status, "adb missing") {
		t.Fatalf("status = %q", m.status)
	}
}

func TestUSBWiFiSummaryKeepsDeviceLocalCLIEndpoint(t *testing.T) {
	m := newModel(Options{})
	m.firmware = device.FirmwareStock
	m.usbTransport = true
	m.usbSerial = "usb-one"
	m.inst = &install.Installer{WebURL: "https://127.0.0.1:8443", CertificateNames: []string{"capsula.local"}}
	m.screen = screenWorking
	_, _ = m.applyOpDone(opDoneMsg{kind: opWiFiConnect, wifi: install.WiFi{
		State: "connected", SSID: "Home", IPAddress: "192.168.2.4",
	}})
	m.screen = screenSummary
	if m.inst.WebURL != "https://127.0.0.1:8443" {
		t.Fatalf("device CLI endpoint changed: %q", m.inst.WebURL)
	}
	summary := m.viewSummary(100)
	if !strings.Contains(summary, "https://capsula.local:8443") || strings.Contains(summary, "https://192.168.2.4:8443") || strings.Contains(summary, "https://usb-one") {
		t.Fatalf("USB Wi-Fi summary = %q", summary)
	}
	m.inst.CertificateNames = []string{"192.168.2.4"}
	if !strings.Contains(m.viewSummary(100), "https://192.168.2.4:8443") {
		t.Fatal("matching certificate IP SAN not displayed")
	}
	m.inst.CertificateNames = []string{"192.168.2.99"}
	if strings.Contains(m.viewSummary(100), "https://192.168.2.99:8443") {
		t.Fatal("stale certificate IP must not be advertised")
	}
	m.inst.CertificateNames = nil // loopback-only certificate has no network SANs
	summary = m.viewSummary(100)
	if !strings.Contains(summary, m.cat.usbNoWebAddress) || strings.Contains(summary, "https://localhost") {
		t.Fatalf("loopback-only certificate summary = %q", summary)
	}
	m.wifi = install.WiFi{}
	summary = m.viewSummary(100)
	if !strings.Contains(summary, m.cat.usbNoWebAddress) || strings.Contains(summary, "https://127.0.0.1:8443") {
		t.Fatalf("USB-only summary = %q", summary)
	}
}

func TestUSBDiscoveryErrorCanRetryOrReturnToTransport(t *testing.T) {
	m := newModel(Options{})
	m.showError(opDoneMsg{kind: opDiscoverADB, err: errors.New("adb unavailable")})
	actions := m.errorActions()
	if len(actions) < 3 || actions[0].key != "r" || actions[len(actions)-1].key != "q" {
		t.Fatalf("USB discovery recovery actions = %#v", actions)
	}
	if !m.errCanBack || m.backScreen != screenAddress {
		t.Fatal("discovery error cannot return to transport selection")
	}
	m.runErrAction("b")
	if m.screen != screenAddress {
		t.Fatalf("back went to screen %v", m.screen)
	}
}

func TestUSBReplacementAfterPreparationStopsBeforeWrites(t *testing.T) {
	dir := t.TempDir()
	adbPath := filepath.Join(dir, "adb")
	logPath := filepath.Join(dir, "calls")
	replaced := filepath.Join(dir, "replaced")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ADB_LOG"
case "$*" in
  "-t 41 get-state") if [ -e "$ADB_REPLACED" ]; then echo 'device not found' >&2; exit 1; fi; echo device ;;
  "-s same get-state") echo device ;;
  *) echo unexpected >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(adbPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADB_LOG", logPath)
	t.Setenv("ADB_REPLACED", replaced)
	adb, err := device.NewUSBADB(adbPath, "same").BindUSBTransport("41")
	if err != nil {
		t.Fatal(err)
	}
	if err := adb.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	inst, err := install.New(adb, nil, device.PlatformRockchipStock, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replaced, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel(Options{})
	m.ctx = context.Background()
	m.inst = inst
	msg := m.deployCmd()().(opDoneMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "rediscover") {
		t.Fatalf("expected actionable reprepare error, got %v", msg.err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if line != "-t 41 get-state" {
			t.Fatalf("unexpected command after replacement: %s", calls)
		}
	}
}

func TestLegacyUpgradePromptsForRetainedPassword(t *testing.T) {
	newMigrationReview := func() *model {
		m := newModel(Options{})
		m.width, m.height = 100, 40
		m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
		m.authState = install.AuthState{Configured: true, Known: true}
		m.passMode = passKeep
		m.screen = screenReview
		return m
	}

	m := newMigrationReview()
	if _, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenKeptPassword || cmd != nil {
		t.Fatalf("expected the retained-password screen, got %v (cmd %v)", m.screen, cmd)
	}
	secret := "existing-Secret-123"
	m.keepPass.SetValue(secret)
	if strings.Contains(m.View(), secret) {
		t.Fatal("the retained password must never be rendered")
	}
	m.keepPass.SetValue("")
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.status != m.cat.statusKeptPassRequired {
		t.Fatalf("empty retained password status = %q", m.status)
	}
	m.keepPass.SetValue(secret)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != secret || m.keepPass.Value() != "" {
		t.Fatalf("retained password was not captured or the field was not cleared")
	}
	if m.screen != screenWorking || !m.busy || m.op != opDeploy {
		t.Fatalf("deployment did not start: screen=%v busy=%v op=%v", m.screen, m.busy, m.op)
	}

	// Retry with an already-captured retained password starts immediately.
	m = newMigrationReview()
	m.retainedPass = secret
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking {
		t.Fatalf("a retry with the retained password did not start a deployment, screen=%v", m.screen)
	}

	// Explicit password replacement does not prompt for the retained password.
	m = newMigrationReview()
	m.passMode = passCustom
	m.customPass.SetValue("new-Password-1234")
	m.passwordReady = true
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking {
		t.Fatalf("an explicit replacement must not ask for the retained password, screen=%v", m.screen)
	}
}

func TestPasswordReplacementDeferredOnConfiguredDevice(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured bool
		mode       passwordMode
		want       bool
	}{
		{"fresh custom", false, passCustom, false},
		{"fresh generate", false, passGenerate, false},
		{"keep", true, passKeep, false},
		{"configured custom, same version", true, passCustom, true},
		{"configured generate, upgrade", true, passGenerate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deferPasswordReplacement(tc.configured, tc.mode); got != tc.want {
				t.Fatalf("deferPasswordReplacement = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestRetainedPasswordAcceptsReleasedByteCeiling(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	long := strings.Repeat("A", install.MaxRetainedPasswordBytes)
	m.keepPass.SetValue(long)
	if got := len(m.keepPass.Value()); got != install.MaxRetainedPasswordBytes {
		t.Fatalf("input truncated a %d-byte password to %d", install.MaxRetainedPasswordBytes, got)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != long {
		t.Fatal("the full retained password was not captured")
	}
}

func TestRetainedPasswordOrdinaryModeDoesNotInterpretEscapes(t *testing.T) {
	m := newModel(Options{})
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.focusField()
	literal := `first\nsecond`
	m.keepPass.SetValue(literal)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != literal {
		t.Fatalf("ordinary input was interpreted: %q", m.retainedPass)
	}
	if m.retainedPass == "first\nsecond" {
		t.Fatal("an ordinary backslash-n must stay two literal bytes, not become a line break")
	}
}

func TestViewFitsEightyColumnsAndIsCentred(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 140, 40
	m.screen = screenDevice
	view := m.View()
	if got := len(strings.Split(view, "\n")); got != m.height {
		t.Fatalf("view has %d lines, want exactly %d", got, m.height)
	}
	left := len(view) - len(strings.TrimLeft(view, " "))
	if left == 0 {
		t.Fatal("view is not horizontally centred")
	}
	for i, line := range strings.Split(view, "\n") {
		if w := lipgloss.Width(strings.TrimRight(line, " ")); w > left+80 {
			t.Fatalf("line %d is %d columns wide: %q", i, w, line)
		}
	}
	if !strings.HasPrefix(view, "          ") {
		t.Fatalf("block was not centred on a 140-column terminal: %q", view[:min(40, len(view))])
	}

	m.width = 60
	view = m.View()
	left = len(view) - len(strings.TrimLeft(view, " "))
	for i, line := range strings.Split(view, "\n") {
		if w := lipgloss.Width(strings.TrimRight(line, " ")); w > left+58 {
			t.Fatalf("narrow line %d is %d columns wide: %q", i, w, line)
		}
	}
}

func TestButtonsAreKeyboardFocusableWithTabAndArrows(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenFirmware
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus || m.buttonIx != 0 {
		t.Fatalf("tab focus = %v/%d", m.buttonFocus, m.buttonIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight}); m.buttonIx != 1 {
		t.Fatalf("right focus = %d", m.buttonIx)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft}); m.buttonIx != 0 {
		t.Fatalf("left focus = %d", m.buttonIx)
	}
	if !strings.Contains(m.View(), m.cat.hintButtons) {
		t.Fatal("button focus hint is missing")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenAddress {
		t.Fatalf("focused Continue landed on %v", m.screen)
	}
	m.screen = screenWorking
	m.resetDeploySteps()
	m.markStep(stepInstall, stepActive, m.cat.detailInstall)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab}); !m.buttonFocus {
		t.Fatal("working screen buttons did not take focus")
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); !m.showLog {
		t.Fatal("focused Show log button did not open the log")
	}
}

func TestWorkingStepperHidesLogByDefaultAndToggles(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWorking
	m.status = m.cat.opDeploy
	m.resetInstallSteps()
	m.markStep(stepRelease, stepDone, "")
	m.markStep(stepConnect, stepDone, "")
	m.markStep(stepCheck, stepActive, m.cat.detailCheck)

	view := m.View()
	if !strings.Contains(view, m.cat.progressHeading) || !strings.Contains(view, m.cat.progressCheck) || !strings.Contains(view, m.cat.progressSpace) {
		t.Fatalf("stepper is missing current/next items: %q", view)
	}
	if strings.Contains(view, m.cat.logHeading) {
		t.Fatal("details log is visible by default")
	}
	if !strings.Contains(view, "[ "+m.cat.buttonDetails+" ]") {
		t.Fatal("Show log button is missing")
	}
	m.appendLog("deploy: installed daemon")
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	opened := m.View()
	if strings.Contains(opened, m.cat.progressHeading) {
		t.Fatal("stepper is still visible in the full-screen log")
	}
	if !strings.Contains(opened, "deploy: installed daemon") {
		t.Fatal("log content did not open after l")
	}
}

func TestUnverifiedTransportCannotStartInstallation(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	m.adbDevices = []device.ADBDevice{{Serial: "desk-phone", State: device.ADBConnected, USB: true, TransportID: "1"}}
	m.addrRow = 0
	m.usbSerial = "desk-phone"
	m.usbTransport = true
	if _, cmd := m.startSelectedADB(); cmd != nil || m.op != opNone {
		t.Fatalf("unverified transport started %v", m.op)
	}
	if m.status != m.cat.adbNotCapsula {
		t.Fatalf("status = %q", m.status)
	}
}

func TestConfirmContinueButtonDoesNotToggleTheSelectedRow(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenConfirm
	m.authState = install.AuthState{Configured: true, Known: true}
	m.generated = "generated-password-1234"
	m.passwordReady = true
	m.formIx = 0
	jingle := m.keepJingle
	clickButton(t, m, "continue")
	if m.screen != screenReview {
		t.Fatalf("continue button landed on %v", m.screen)
	}
	if m.keepJingle != jingle {
		t.Fatal("continue button toggled the selected form row")
	}
}

func TestWiFiSkipKeepsTheEventLoopResponsive(t *testing.T) {
	programCtx, cancelProgram := context.WithCancel(context.Background())
	defer cancelProgram()
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	observed := &observeReviewModel{model: m, keys: make(chan reviewObservation, 4)}
	p := tea.NewProgram(observed, tea.WithContext(programCtx), tea.WithInput(nil), tea.WithOutput(io.Discard))
	m.prog = p
	done := make(chan struct{})
	go func() {
		_, _ = p.Run()
		close(done)
	}()
	t.Cleanup(func() {
		cancelProgram()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("installer program did not exit during cleanup")
		}
	})
	go p.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	select {
	case got := <-observed.keys:
		if got.screen != screenApps {
			t.Fatalf("skip landed on %v", got.screen)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wi-Fi skip blocked the event loop")
	}
}

func TestAppendLogDeduplicatesConsecutiveLines(t *testing.T) {
	m := newModel(Options{})
	m.appendLog("same line")
	m.appendLog("same line")
	m.appendLog("next line")
	if len(m.logs) != 2 || m.logs[0] != "same line" || m.logs[1] != "next line" {
		t.Fatalf("logs = %#v", m.logs)
	}
}

func TestADBDiscoveryDelayedDuringPreparationDoesNotEndIt(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	cmd := m.startADBDiscovery()
	seq := m.adbScanSeq
	if cmd == nil || seq == 0 || !m.adbScanning {
		t.Fatalf("scan did not start: seq=%d scanning=%v", seq, m.adbScanning)
	}
	m.busy = true
	m.op = opPrepare
	m.screen = screenWorking
	_, _ = m.applyOpDone(opDoneMsg{
		kind: opDiscoverADB, adbScanSeq: seq,
		adbDevices: []device.ADBDevice{{Serial: "late", State: device.ADBConnected}},
	})
	if !m.busy || m.op != opPrepare || m.screen != screenWorking {
		t.Fatalf("a delayed scan changed the active preparation: busy=%v op=%v screen=%v", m.busy, m.op, m.screen)
	}
	if m.adbScanning {
		t.Fatal("the newest scan did not finish")
	}
	if len(m.adbDevices) != 0 {
		t.Fatalf("a scan under preparation adopted devices: %+v", m.adbDevices)
	}
}

func TestADBDiscoverySupersededResultIsIgnored(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	_ = m.startADBDiscovery()
	first := m.adbScanSeq
	_ = m.startADBDiscovery()
	second := m.adbScanSeq
	_, _ = m.applyOpDone(opDoneMsg{
		kind: opDiscoverADB, adbScanSeq: first,
		adbDevices: []device.ADBDevice{{Serial: "stale", State: device.ADBConnected}},
	})
	if len(m.adbDevices) != 0 || !m.adbScanning {
		t.Fatalf("stale scan was applied: devices=%+v scanning=%v", m.adbDevices, m.adbScanning)
	}
	_, _ = m.applyOpDone(opDoneMsg{
		kind: opDiscoverADB, adbScanSeq: second,
		adbDevices: []device.ADBDevice{{Serial: "fresh", State: device.ADBConnected, Platform: "Capsule-14"}},
	})
	if len(m.adbDevices) != 1 || m.adbDevices[0].Serial != "fresh" || m.adbScanning {
		t.Fatalf("newest scan was not applied: devices=%+v scanning=%v", m.adbDevices, m.adbScanning)
	}
}

func TestDeviceSelectionCommitsOnlyTheFocusedPicker(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenDevice
	m.fatCapsula = true
	m.syncSelects()

	// Product has a pending cursor; language owns focus. Committing the
	// language must not also commit Mini.
	m.productSelect.selectIndex(1)
	m.devFocus = 0
	m.langSelect.selectIndex(int(langRU))
	m.applyDeviceSelection()
	if m.lang != langRU || !m.fatCapsula {
		t.Fatalf("language commit changed the product: lang=%v fat=%v", m.lang, m.fatCapsula)
	}
	m.syncSelects()
	if got := m.productSelect.index(); got != 1 {
		t.Fatalf("pending product cursor was lost after the catalog rebuilt: %d", got)
	}

	// Language has a pending cursor; product owns focus. Committing the
	// product must not also commit Russian.
	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenDevice
	m.fatCapsula = true
	m.syncSelects()
	m.langSelect.selectIndex(int(langRU))
	m.devFocus = 1
	m.productSelect.selectIndex(1)
	m.applyDeviceSelection()
	if m.lang != langEN || m.fatCapsula {
		t.Fatalf("product commit changed the language: lang=%v fat=%v", m.lang, m.fatCapsula)
	}
	m.syncSelects()
	if got := m.langSelect.index(); got != int(langRU) {
		t.Fatalf("pending language cursor was lost after the product commit: %d", got)
	}
}

func TestStockManualTCPConnectSubmitsAfterDown(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	m.adbDevices = nil
	m.addrRow = 0
	m.addrEditing = true
	m.addrInput.SetValue("192.168.1.50:5555")
	m.focusField()

	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown}); m.addrEditing || !m.buttonFocus {
		t.Fatalf("down did not leave the field: editing=%v buttons=%v", m.addrEditing, m.buttonFocus)
	}
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.op != opPrepare || !m.busy {
		t.Fatalf("Connect did not submit the populated address: op=%v busy=%v editing=%v", m.op, m.busy, m.addrEditing)
	}
}

func TestFatCapsulaAddressBackReturnsToDeviceSelection(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.fatCapsula = true
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenDevice || m.devFocus != 1 {
		t.Fatalf("Fat address Back -> screen=%v focus=%d", m.screen, m.devFocus)
	}

	m = newModel(Options{})
	m.fatCapsula = false
	m.firmware = device.FirmwareStock
	m.screen = screenAddress
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenFirmware {
		t.Fatalf("Mini address Back -> %v", m.screen)
	}
}

func clickButton(t *testing.T, m *model, id string) {
	t.Helper()
	_, spans := m.buttonLayout(m.frameWidth())
	for _, span := range spans {
		if span.id != id {
			continue
		}
		_, _ = m.Update(tea.MouseMsg{
			Action: tea.MouseActionPress,
			Button: tea.MouseButtonLeft,
			X:      span.start + 1,
			Y:      m.height - 3,
		})
		return
	}
	t.Fatalf("button %q was not laid out", id)
}

func TestWiFiAndAppsBackNavigateWithKeyAndMouse(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenShowPassword {
		t.Fatalf("Wi-Fi esc -> %v", m.screen)
	}
	m.screen = screenApps
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}); m.screen != screenWiFi {
		t.Fatalf("Apps esc -> %v", m.screen)
	}

	m = newModel(Options{})
	m.width, m.height = 100, 40
	m.screen = screenWiFi
	clickButton(t, m, "back")
	if m.screen != screenShowPassword {
		t.Fatalf("Wi-Fi Back click -> %v", m.screen)
	}
	m.screen = screenApps
	clickButton(t, m, "back")
	if m.screen != screenWiFi {
		t.Fatalf("Apps Back click -> %v", m.screen)
	}
}

func TestDeployStartupSoundFailureWarnsWithoutBlockingSetup(t *testing.T) {
	for _, failure := range []struct {
		name string
		err  error
	}{
		{"older bundle lacks the command", errors.New("unknown settings command")},
		{"transient command failure", errors.New("connection reset")},
	} {
		t.Run(failure.name, func(t *testing.T) {
			m := newModel(Options{})
			m.width, m.height = 100, 40
			m.screen = screenWorking
			m.busy = true
			m.op = opDeploy
			m.generated = "generated-password-1234"
			_, _ = m.Update(opDoneMsg{
				kind:            opDeploy,
				deployed:        true,
				deploy:          &install.DeployResult{Exit: 0},
				fingerprint:     "AA:BB",
				startupSoundErr: failure.err,
			})
			if m.screen != screenShowPassword || m.generated != "generated-password-1234" {
				t.Fatalf("warning displaced the password screen: screen=%v generated=%q", m.screen, m.generated)
			}
			if m.deployWarning == "" || !strings.Contains(m.View(), "startup jingle preference") {
				t.Fatalf("startup warning is not visible: %q", m.deployWarning)
			}
			m.passwordAcked = true
			if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.screen != screenWorking || m.op != opWiFiStatus {
				t.Fatalf("setup did not continue after the warning: screen=%v op=%v", m.screen, m.op)
			}
		})
	}
}

func TestRetainedPasswordEncodedModeIsExplicit(t *testing.T) {
	m := newModel(Options{})
	m.width, m.height = 100, 40
	m.migration = install.CredentialMigration{Needed: true, Configured: true, InstalledKnown: true, InstalledVersion: "1.0.0"}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passKeep
	m.screen = screenKeptPassword
	m.keepPass.Focus()

	password := "first line\r\nsecond\tline\x00\xff"
	encoded := base64.StdEncoding.EncodeToString([]byte(password))
	m.keepPass.SetValue(encoded)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != encoded || m.keepEncoded {
		t.Fatalf("ordinary input was decoded: retained=%q encoded=%v", m.retainedPass, m.keepEncoded)
	}

	m.retainedPass = ""
	m.screen = screenKeptPassword
	m.keepPass.Focus()
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlE}); !m.keepEncoded || m.keepPass.CharLimit != 1368 {
		t.Fatalf("ctrl+e did not enter encoded mode: encoded=%v limit=%d", m.keepEncoded, m.keepPass.CharLimit)
	}
	if m.status != m.cat.keptPassEncodedLabel {
		t.Fatalf("encoded status = %q", m.status)
	}
	m.keepPass.SetValue(encoded)
	if _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}); m.retainedPass != password || m.keepEncoded {
		t.Fatalf("encoded bytes were not preserved: retained=%q encoded=%v", m.retainedPass, m.keepEncoded)
	}
}
