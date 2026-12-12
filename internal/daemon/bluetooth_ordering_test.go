package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/bluetooth"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/settings"
)

// Bluetooth A2DP startup ordering contract.
//
// Trigger: daemon startup, adapter power/incoming/discoverability changes, a
// BlueZ restart, and a source's first incoming connection.
// Feedback: the sink endpoint is registered before the adapter is made
// connectable or discoverable, and before a source is asked for its audio
// profile; a failed registration is logged and never reported ready.
// Ownership: the framework owns the native SBC sink. PulseAudio remains the
// fallback and keeps a source it is already routing.
// Interruption: BlueZ restarts and adapter power cycles advance the endpoint
// generation, so a stale registration reply cannot claim readiness.
// Dismissal: not applicable; there is no user-facing prompt.
// Final state: SinkRegistered is true only while the endpoint is armed for the
// current adapter generation; otherwise pairing stays off and the audio owner
// falls back to PulseAudio or reports an error honestly.

type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(call string) {
	l.mu.Lock()
	l.calls = append(l.calls, call)
	l.mu.Unlock()
}

func (l *callLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

func (l *callLog) index(call string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, got := range l.calls {
		if got == call {
			return i
		}
	}
	return -1
}

func (l *callLog) count(call string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, got := range l.calls {
		if got == call {
			n++
		}
	}
	return n
}

// fakeSinkBluetooth is a Manager plus the native A2DP lifecycle, with the
// registration outcome scripted so ordering can be asserted without a bus.
type fakeSinkBluetooth struct {
	*bluetooth.Memory
	log *callLog

	mu          sync.Mutex
	registered  bool
	registerErr error
	connectErr  error

	// Session scripting for the A2DP link assertion: the manager answers with
	// whatever the test set, and counts the A2DP profile requests it was asked to
	// perform. The daemon's A2DP decision surface has no disconnect to call: a
	// missing profile is requested, never repaired by dropping the source.
	session     bluetooth.AudioLink
	sessionErr  error
	sessionReqs int
	// sessionHook observes the link reads; it receives the 1-based call number
	// so a test can deliver a manager event deterministically after the first
	// read and before the verification deadline.
	sessionHook func(call int)
	requests    int
	requestErr  error
	// requestHook, when set, replaces the immediate request result so a test can
	// observe the context the request was given.
	requestHook func(ctx context.Context) error
	// The AVRCP request that may follow an A2DP transport, scripted the same
	// way.
	avrcpRequests int
	avrcpErr      error
	avrcpHook     func(ctx context.Context) error
}

func newFakeSinkBluetooth() *fakeSinkBluetooth {
	return &fakeSinkBluetooth{Memory: bluetooth.NewMemory(), log: &callLog{}}
}

func (f *fakeSinkBluetooth) SinkRegistered() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registered
}

func (f *fakeSinkBluetooth) setRegistered(v bool) {
	f.mu.Lock()
	f.registered = v
	f.mu.Unlock()
}

func (f *fakeSinkBluetooth) RegisterA2DPSink(context.Context) error {
	f.log.add("register-sink")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.registerErr != nil {
		return f.registerErr
	}
	f.registered = true
	return nil
}

func (f *fakeSinkBluetooth) AcquireA2DP(context.Context) (*bluetooth.A2DPTransport, error) {
	return nil, bluetooth.ErrNoTransport
}

func (f *fakeSinkBluetooth) ReleaseA2DP(context.Context, *bluetooth.A2DPTransport) error { return nil }

func (f *fakeSinkBluetooth) SetTrusted(context.Context, string, bool) error {
	f.log.add("trust")
	return nil
}

func (f *fakeSinkBluetooth) ConnectAudio(context.Context, string) error {
	f.log.add("connect-audio")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connectErr
}

func (f *fakeSinkBluetooth) EnsurePowered(ctx context.Context) error {
	f.log.add("power")
	return f.Memory.EnsurePowered(ctx)
}

func (f *fakeSinkBluetooth) SetDiscoverable(ctx context.Context, on bool) error {
	f.log.add(fmt.Sprintf("discoverable:%v", on))
	return f.Memory.SetDiscoverable(ctx, on)
}

func (f *fakeSinkBluetooth) SetIncomingConnections(ctx context.Context, on bool) error {
	f.log.add(fmt.Sprintf("incoming:%v", on))
	return f.Memory.SetIncomingConnections(ctx, on)
}

type fixedPlatformBackend struct {
	backend.Backend
	platform backend.Platform
}

func (b fixedPlatformBackend) Platform() backend.Platform { return b.platform }

func newBluetoothOrderingDaemon(t *testing.T, bt bluetooth.Manager) *Daemon {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	user, err := settings.OpenUser("", logs, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Daemon{
		ctx:   context.Background(),
		clock: clock,
		logs:  logs,
		user:  user,
		bt:    bt,
		dev: fixedPlatformBackend{
			Backend:  backend.NewSimulator(backend.SimulatorOptions{}),
			platform: backend.PlatformRockchipStock,
		},
	}
}

// stubPulse takes the host pactl out of the owner-selection tests and records
// the calls with a "pulse:" prefix.
func stubPulse(t *testing.T, log *callLog, fn func(args ...string) ([]byte, error)) {
	t.Helper()
	old := pulseCommand
	pulseCommand = func(args ...string) ([]byte, error) {
		if log != nil {
			log.add("pulse:" + strings.Join(args, " "))
		}
		return fn(args...)
	}
	t.Cleanup(func() { pulseCommand = old })
}

func waitForCall(t *testing.T, log *callLog, call string) {
	t.Helper()
	waitFor(t, 3*time.Second, call, func() bool { return log.index(call) >= 0 })
}

func pulseModules() ([]byte, error) {
	return []byte("1\tmodule-bluez5-discover\n"), nil
}

// TestBluetoothAdvertisementOrderBeforeIncoming pins the startup order: the
// sink is registered before the adapter is powered or made connectable, because
// powering first can accept a source before its audio profile exists.
func TestBluetoothAdvertisementOrderBeforeIncoming(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) { return nil, nil })
	// Model a later pairing change: the startup registration pass already ran.
	d.btMu.Lock()
	d.btInit = true
	d.btMu.Unlock()

	v := settings.DefaultUserSettings()
	v.BluetoothIncomingConnections = true
	d.applyBluetoothSettings(v)
	waitForCall(t, bt.log, "incoming:true")

	log := bt.log.list()
	register := bt.log.index("register-sink")
	power := bt.log.index("power")
	incoming := bt.log.index("incoming:true")
	if register < 0 || power < 0 || incoming < 0 {
		t.Fatalf("calls = %v", log)
	}
	if !(register < power && power < incoming) {
		t.Fatalf("order = %v; want register before power before incoming", log)
	}
	if !bt.SinkRegistered() {
		t.Fatal("pairing was enabled without an armed sink")
	}
}

// TestBluetoothAdvertisementFailureDoesNotEnableIncoming covers the honest
// failure path: no sink profile means no power/page-scan and incoming
// connections stay off.
func TestBluetoothAdvertisementFailureDoesNotEnableIncoming(t *testing.T) {
	bt := newFakeSinkBluetooth()
	bt.registerErr = errors.New("org.bluez.Error.NotReady")
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		return nil, errors.New("pulseaudio is not running")
	})
	// Model a later pairing change: the startup registration pass already ran.
	d.btMu.Lock()
	d.btInit = true
	d.btMu.Unlock()

	v := settings.DefaultUserSettings()
	v.BluetoothIncomingConnections = true
	d.applyBluetoothSettings(v)
	waitForCall(t, bt.log, "discoverable:false")

	status, err := bt.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Powered {
		t.Fatal("adapter was left off after a failed advertisement; the radio must stay available for BLE")
	}
	if status.IncomingConnections || status.Discoverable {
		t.Fatalf("failed advertisement accepted an inbound path: %+v", status)
	}
	d.btMu.Lock()
	incoming := d.btIncoming
	d.btMu.Unlock()
	if incoming {
		t.Fatal("incoming state claims success after a failed advertisement")
	}
	if d.bluetoothNative() {
		t.Fatal("native owner claimed after a failed endpoint registration")
	}
	if d.bluetoothAudioReady() {
		t.Fatal("readiness claimed after a failed advertisement and no PulseAudio fallback")
	}
}

// TestBluetoothIncomingOffKeepsRadioPowered covers restoration and the
// dependent toggles: incoming off at startup must not power the radio off, must
// not advertise the sink, and must clear discoverability; enabling incoming
// again restores paired reconnects, and discoverability then opens the pairing
// window.
func TestBluetoothIncomingOffKeepsRadioPowered(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) { return nil, nil })

	v := settings.DefaultUserSettings()
	v.BluetoothIncomingConnections = false
	v.BluetoothDiscoverable = false
	d.applyBluetoothSettings(v)
	waitForCall(t, bt.log, "discoverable:false")

	status, err := bt.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Powered || status.IncomingConnections || status.Discoverable {
		t.Fatalf("incoming off status = %+v; want powered but not connectable or discoverable", status)
	}
	if bt.log.index("register-sink") >= 0 {
		t.Fatalf("incoming off advertised an audio profile: %v", bt.log.list())
	}
	if got := bt.log.index("power"); got < 0 {
		t.Fatalf("incoming off did not power the radio: %v", bt.log.list())
	}

	d.applyBluetoothSettings(settings.DefaultUserSettings())
	waitForCall(t, bt.log, "incoming:true")
	status, err = bt.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Powered || !status.IncomingConnections || status.Discoverable {
		t.Fatalf("incoming on status = %+v; want powered, connectable and hidden", status)
	}

	v = settings.DefaultUserSettings()
	v.BluetoothDiscoverable = true
	d.applyBluetoothSettings(v)
	waitForCall(t, bt.log, "discoverable:true")
	status, err = bt.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Powered || !status.IncomingConnections || !status.Discoverable {
		t.Fatalf("discoverable status = %+v; want powered, connectable and discoverable", status)
	}
}

// TestBluetoothReadinessRequiresArmedSink is the core regression for a first
// connection without an audio profile: a native claim whose registration BlueZ
// dropped must not report ready.
func TestBluetoothReadinessRequiresArmedSink(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) { return nil, nil })
	d.setBluetoothNative(true)

	if d.bluetoothAudioReady() {
		t.Fatal("an unarmed native sink reported ready")
	}
	bt.setRegistered(true)
	if !d.bluetoothAudioReady() {
		t.Fatal("an armed native sink did not report ready")
	}
}

// TestPrepareBluetoothAudioRegistersBeforeRemovingPulseAudio pins the switch
// order: the adapter keeps advertising an Audio Sink while PulseAudio's
// competing endpoints are removed.
func TestPrepareBluetoothAudioRegistersBeforeRemovingPulseAudio(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "list" {
			return pulseModules()
		}
		return nil, nil
	})

	if err := d.prepareBluetoothAudio(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !bt.SinkRegistered() || !d.bluetoothNative() {
		t.Fatal("native owner was not claimed after a successful registration")
	}
	register := bt.log.index("register-sink")
	unload := bt.log.index("pulse:unload-module 1")
	if register < 0 || unload < 0 {
		t.Fatalf("calls = %v", bt.log.list())
	}
	if register > unload {
		t.Fatalf("PulseAudio was removed before the sink was registered: %v", bt.log.list())
	}
}

// pulseStreamingSources is the pactl answer for a source PulseAudio is carrying
// right now: its bluez5 source is RUNNING.
func pulseStreamingSources(address string) []byte {
	return []byte("4\tbluez_source." + strings.ReplaceAll(strings.ToUpper(address), ":", "_") +
		".a2dp_source\tmodule-bluez5-device.c\ts16le 2ch 44100Hz\tRUNNING\n")
}

// TestPrepareBluetoothAudioKeepsStreamingPulseAudioSession covers the daemon
// restart with an already-connected source PulseAudio is actively carrying: that
// route is not torn down, and the native switch is completed after the source
// leaves.
func TestPrepareBluetoothAudioKeepsStreamingPulseAudioSession(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	const address = "AA:BB:CC:DD:EE:01"
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "list" {
			if len(args) > 2 && args[2] == "sources" {
				return pulseStreamingSources(address), nil
			}
			return pulseModules()
		}
		return nil, nil
	})
	bt.SimulateConnect(bluetooth.Device{Address: address, Name: "Mac"}, bluetooth.MediaState{})

	if err := d.prepareBluetoothAudio(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !bt.SinkRegistered() {
		t.Fatal("the native sink was not advertised for future connections")
	}
	if d.bluetoothNative() {
		t.Fatal("the native owner replaced a source PulseAudio was already streaming")
	}
	if got := bt.log.index("pulse:unload-module 1"); got >= 0 {
		t.Fatalf("PulseAudio was unloaded while it was streaming the source: %v", bt.log.list())
	}
	if !d.bluetoothAudioReady() {
		t.Fatal("the advertised sink is not reported ready")
	}

	bt.SimulateDisconnect(address)
	if err := d.prepareBluetoothAudio(); err != nil {
		t.Fatalf("prepare after disconnect: %v", err)
	}
	if !d.bluetoothNative() {
		t.Fatal("the native owner did not take over after the source left")
	}
	register := bt.log.index("register-sink")
	unload := bt.log.index("pulse:unload-module 1")
	if register < 0 || unload < 0 || register > unload {
		t.Fatalf("native switch order = %v; want register before PulseAudio unload", bt.log.list())
	}
}

// TestPrepareBluetoothAudioRetiresIdlePulseAudioStack is the narrowband-trap
// fix: a loaded PulseAudio module set with a connected source it is not
// carrying audio for must not stay advertised next to our armed sink, because
// the next connection can land on its Headset endpoint.
func TestPrepareBluetoothAudioRetiresIdlePulseAudioStack(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "list" {
			if len(args) > 2 && args[2] == "sources" {
				// The card exists but the source is idle: nothing is streaming.
				return []byte("4\tbluez_source.AA_BB_CC_DD_EE_01.a2dp_source\tmodule-bluez5-device.c\ts16le 2ch 44100Hz\tIDLE\n"), nil
			}
			return pulseModules()
		}
		return nil, nil
	})
	const address = "AA:BB:CC:DD:EE:01"
	bt.SimulateConnect(bluetooth.Device{Address: address, Name: "Phone"}, bluetooth.MediaState{})

	if err := d.prepareBluetoothAudio(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !bt.SinkRegistered() || !d.bluetoothNative() {
		t.Fatalf("native owner = %v, want the armed sink to own audio", d.bluetoothNative())
	}
	if got := bt.log.index("pulse:unload-module 1"); got < 0 {
		t.Fatalf("the idle PulseAudio stack was left advertising a Headset profile: %v", bt.log.list())
	}
	register := bt.log.index("register-sink")
	unload := bt.log.index("pulse:unload-module 1")
	if register < 0 || register > unload {
		t.Fatalf("PulseAudio was retired before the sink was armed: %v", bt.log.list())
	}
}

// TestConnectBluetoothAudioRegistersBeforeProfileRequest covers the incoming
// connect path: a missing registration is repaired as soon as the source
// connects (before any profile request, which only the session verification
// makes), a healthy connect never re-registers, and the native sink asks the
// source for no profile while the source sets up its own.
func TestConnectBluetoothAudioRegistersBeforeProfileRequest(t *testing.T) {
	const address = "AA:BB:CC:DD:EE:02"
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) { return nil, nil })
	d.setBluetoothNative(true)

	waitClosed(t, d.connectBluetoothAudio(address), "the first audio preparation")
	if got := bt.log.count("register-sink"); got != 1 {
		t.Fatalf("register calls = %d, want one repair: %v", got, bt.log.list())
	}

	// A healthy registration is not repaired again on the next connect.
	waitClosed(t, d.connectBluetoothAudio(address), "the second audio preparation")
	if got := bt.log.count("register-sink"); got != 1 {
		t.Fatalf("healthy connect re-registered the sink: calls = %v", bt.log.list())
	}
	if got := bt.log.count("connect-audio"); got != 0 {
		t.Fatalf("the native connect asked the source for its profiles at connect time: %v", bt.log.list())
	}
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("A2DP requests at connect time = %d, want none", got)
	}
}

// TestBluetoothDiscoverableRequiresAudioProfile covers the API path directly:
// discoverability is the window in which a source makes its first incoming
// connection, so enabling it without an advertised Audio Sink is refused.
// Disabling it never requires the advertisement.
func TestBluetoothDiscoverableRequiresAudioProfile(t *testing.T) {
	bt := newFakeSinkBluetooth()
	bt.registerErr = errors.New("org.bluez.Error.NotReady")
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		return nil, errors.New("pulseaudio is not running")
	})
	svc := &systemService{d: d}
	ctx := context.Background()

	if _, err := svc.SetBluetoothDiscoverable(ctx,
		&frameworkv1.SetBluetoothDiscoverableRequest{Discoverable: true}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("discoverable=true without an audio profile: code=%v err=%v", status.Code(err), err)
	}
	if bt.log.index("discoverable:true") >= 0 {
		t.Fatalf("adapter was made discoverable without an audio profile: %v", bt.log.list())
	}

	if _, err := svc.SetBluetoothDiscoverable(ctx,
		&frameworkv1.SetBluetoothDiscoverableRequest{Discoverable: false}); err != nil {
		t.Fatalf("discoverable=false: %v", err)
	}
	if bt.log.index("discoverable:false") < 0 {
		t.Fatalf("discoverable=false was not applied: %v", bt.log.list())
	}

	// A registered sink makes the same request succeed.
	bt.setRegistered(true)
	reply, err := svc.SetBluetoothDiscoverable(ctx,
		&frameworkv1.SetBluetoothDiscoverableRequest{Discoverable: true})
	if err != nil {
		t.Fatalf("discoverable=true with an armed sink: %v", err)
	}
	if !reply.GetDiscoverable() {
		t.Fatalf("discoverable was not applied: %+v", reply)
	}
	if !reply.GetIncomingConnections() {
		t.Fatalf("discoverability did not imply incoming connections: %+v", reply)
	}
	if v := d.user.Get().Values; !v.BluetoothDiscoverable || !v.BluetoothIncomingConnections {
		t.Fatalf("discoverability and its implied incoming state were not persisted: %+v", v)
	}
	if _, err := svc.SetBluetoothDiscoverable(ctx,
		&frameworkv1.SetBluetoothDiscoverableRequest{Discoverable: false}); err != nil {
		t.Fatalf("discoverable=false after enabling: %v", err)
	}
	status, err := bt.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Discoverable || !status.IncomingConnections {
		t.Fatalf("discoverability off status = %+v; want hidden with paired reconnects still allowed", status)
	}
	if v := d.user.Get().Values; v.BluetoothDiscoverable || !v.BluetoothIncomingConnections {
		t.Fatalf("discoverability off did not preserve incoming: %+v", v)
	}
}

// TestBluetoothStatusReportsAudioProfileNotReady uses the existing Detail
// surface: an adapter that is up but cannot advertise the sink must not look
// ready, because pairing/discoverability cannot deliver audio then.
func TestBluetoothStatusReportsAudioProfileNotReady(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) {
		return nil, errors.New("pulseaudio is not running")
	})
	svc := &systemService{d: d}

	reply, err := svc.GetBluetoothStatus(context.Background(), &frameworkv1.GetBluetoothStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.GetPresent() {
		t.Fatalf("status = %+v", reply)
	}
	if !strings.Contains(reply.GetDetail(), "audio profile is not advertised") {
		t.Fatalf("detail = %q, want the readiness note", reply.GetDetail())
	}

	bt.setRegistered(true)
	reply, err = svc.GetBluetoothStatus(context.Background(), &frameworkv1.GetBluetoothStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(reply.GetDetail(), "audio profile is not advertised") {
		t.Fatalf("armed sink still reported not ready: %q", reply.GetDetail())
	}
}

// --- session assertion and single-repair policy ------------------------------

func (f *fakeSinkBluetooth) Session(context.Context, string) (bluetooth.AudioLink, error) {
	f.mu.Lock()
	f.sessionReqs++
	link, err := f.session, f.sessionErr
	hook, call := f.sessionHook, f.sessionReqs
	f.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	return link, err
}

func (f *fakeSinkBluetooth) RequestA2DPProfile(ctx context.Context, _ string) error {
	f.mu.Lock()
	f.requests++
	hook, err := f.requestHook, f.requestErr
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return err
}

func (f *fakeSinkBluetooth) RequestAVRCPProfile(ctx context.Context, _ string) error {
	f.mu.Lock()
	f.avrcpRequests++
	hook, err := f.avrcpHook, f.avrcpErr
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return err
}

func (f *fakeSinkBluetooth) avrcpRequestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.avrcpRequests
}

func (f *fakeSinkBluetooth) setSession(link bluetooth.AudioLink) {
	f.mu.Lock()
	f.session = link
	f.mu.Unlock()
}

func (f *fakeSinkBluetooth) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

// shortSessionWindows shrinks the verification timings so the policy tests do
// not wait on the production deadlines.
func shortSessionWindows(t *testing.T) {
	t.Helper()
	verify, request, sdp, avrcp := btSessionVerifyDeadline, btSessionRequestDeadline, btSDPDeadline, btAVRCPWindow
	btSessionVerifyDeadline = 40 * time.Millisecond
	btSessionRequestDeadline = 2 * time.Second
	btSDPDeadline = 40 * time.Millisecond
	btAVRCPWindow = 40 * time.Millisecond
	t.Cleanup(func() {
		btSessionVerifyDeadline, btSessionRequestDeadline, btSDPDeadline, btAVRCPWindow = verify, request, sdp, avrcp
	})
}

func closedChannel() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

const sessionTestAddress = "AA:BB:CC:DD:EE:01"

// A source that stays connected without an A2DP transport has its A2DP profile
// requested exactly once; the request creates a new generation, and the guard
// must refuse a second request so a source that keeps refusing A2DP cannot be
// asked in a loop.
func TestBluetoothSessionProfileRequestRunsOncePerConnection(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, AudioSource: true,
		Advertised: []string{"a2dp-source", "avrcp-controller"},
	})

	guard := newBTSessionGuard()
	current := func() bool { return true }
	// The wait is event-driven: one manager event is one reason to re-read the
	// link, and the deadline is the only timer. Deliver the media event during
	// the first read, after its link snapshot, so the re-read is guaranteed
	// and does not race the verification deadline.
	bt.mu.Lock()
	bt.sessionHook = func(call int) {
		if call != 1 {
			return
		}
		bt.Memory.SetMedia(bluetooth.MediaState{
			Present: true, DeviceAddress: sessionTestAddress, DeviceName: "Phone",
		})
	}
	bt.mu.Unlock()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 1, current)
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("profile requests = %d, want exactly one", got)
	}
	bt.mu.Lock()
	requests := bt.sessionReqs
	bt.mu.Unlock()
	if requests < 2 {
		t.Fatalf("session was inspected %d times, want a re-read after the manager event", requests)
	}

	// A second verdict inside the same connection does not ask again.
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 1, current)
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("profile requests = %d within one connection, want no loop", got)
	}
	// A new connection is a new negotiation and must be able to ask again: a
	// source refused because the previous connection's request was remembered is
	// left with no audio output at all.
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 2, current)
	if got := bt.requestCount(); got != 2 {
		t.Fatalf("profile requests = %d after a new connection, want a fresh request", got)
	}
}

// Only a connected audio source that is missing its A2DP transport is asked.
func TestBluetoothSessionProfileRequestSkipsHealthyAndNonAudioLinks(t *testing.T) {
	cases := []struct {
		name string
		link bluetooth.AudioLink
	}{
		{"a2dp", bluetooth.AudioLink{Connected: true, AudioSource: true, A2DPState: "active"}},
		{"disconnected", bluetooth.AudioLink{Connected: false, AudioSource: true}},
		{"peripheral", bluetooth.AudioLink{Connected: true, AudioSource: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bt := newFakeSinkBluetooth()
			d := newBluetoothOrderingDaemon(t, bt)
			shortSessionWindows(t)
			tc.link.Address = sessionTestAddress
			bt.setSession(tc.link)
			d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
				newBTSessionGuard(), 1, func() bool { return true })
			if got := bt.requestCount(); got != 0 {
				t.Fatalf("profile requests = %d for a %s link, want none", got, tc.name)
			}
		})
	}
}

// A verdict that a newer connection generation superseded must not touch the
// device: the request belongs to the old link.
func TestBluetoothSessionProfileRequestHonoursGeneration(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return false })
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("profile requests = %d for a superseded generation, want none", got)
	}
}

// The link is judged after the profile request finished, never while AVDTP setup
// is still in flight.
func TestBluetoothSessionWaitsForTheProfileRequest(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	d.verifyBluetoothSession(ctx, sessionTestAddress, make(chan struct{}), newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("profile requests = %d before the profile request finished, want none", got)
	}
	bt.mu.Lock()
	requests := bt.sessionReqs
	bt.mu.Unlock()
	if requests != 0 {
		t.Fatalf("session was inspected %d times before the request finished", requests)
	}
}

// A failed profile request is logged and stops; it is never retried.
func TestBluetoothSessionProfileRequestFailureStops(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})
	bt.mu.Lock()
	bt.requestErr = errors.New("org.bluez.Error.Failed")
	bt.mu.Unlock()
	guard := newBTSessionGuard()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		guard, 1, func() bool { return true })
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("profile requests = %d, want exactly one attempt", got)
	}
	// The guard that actually ran the request still records the attempt, so a
	// later verdict for the same source is refused instead of cycling it.
	if guard.claimRequest(sessionTestAddress, 1, time.Now()) {
		t.Fatal("the guard that performed the request allowed a second one")
	}
}

// A profile request belongs to the verdict that ordered it. When a newer
// connection generation supersedes that verdict (or the daemon shuts down), the
// request's context is canceled, so it cannot act on a link the user changed.
// The request context must therefore derive from the verdict, not from the
// daemon's lifetime context.
func TestBluetoothSessionProfileRequestIsCancelledByANewerGeneration(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	aborted := make(chan error, 1)
	bt.mu.Lock()
	bt.requestHook = func(repairCtx context.Context) error {
		close(started)
		<-repairCtx.Done()
		aborted <- repairCtx.Err()
		return repairCtx.Err()
	}
	bt.mu.Unlock()

	go d.verifyBluetoothSession(ctx, sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
		func() bool { return true })
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the profile request never started")
	}
	// This is what the watcher does when a new generation supersedes the
	// pending verdict: stopVerify() cancels the verification context.
	cancel()
	select {
	case err := <-aborted:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request context = %v, want it canceled by the superseded generation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight profile request was not aborted")
	}
}

// The guard admits one A2DP profile request per connection generation, not one
// per source: a fresh connection must be able to ask again, which is exactly the
// case the field turned up (a third reconnect was refused and the host showed no
// audio output). Within one generation the attempt stays bounded.
func TestBTSessionGuardAllowsOneRequestPerConnection(t *testing.T) {
	guard := newBTSessionGuard()
	const address = sessionTestAddress
	now := time.Now()
	if !guard.claimRequest(address, 1, now) {
		t.Fatal("the first request was refused")
	}
	if guard.claimRequest(strings.ToLower(address), 1, now) {
		t.Fatal("a request in flight admitted a second one")
	}
	guard.finishRequest(address, 1, now)
	if guard.claimRequest(address, 1, now.Add(time.Second)) {
		t.Fatal("a second request was admitted in the same connection")
	}
	// The budget is per actual connection, not per time window: a resync or
	// any later verdict in the same generation must never renew it.
	if guard.claimRequest(address, 1, now.Add(3*time.Hour)) {
		t.Fatal("elapsed time renewed the same connection's request budget")
	}
	// A new connection is a new negotiation and may ask again immediately.
	if !guard.claimRequest(address, 2, now.Add(2*time.Second)) {
		t.Fatal("a new connection was refused its own request")
	}
	guard.finishRequest(address, 2, now.Add(2*time.Second))
	if !guard.claimRequest(address, 3, now.Add(3*time.Second)) {
		t.Fatal("a third connection was refused its own request")
	}
}

// --- peer-initiated profile setup (field report) ----------------------------
//
// Trigger: a phone connects its ACL to the speaker and starts its own profile
// setup. Feedback: the connect cue as before; the A2DP stream starts when the
// phone's transport appears. Ownership: the phone owns its profile setup; the
// daemon owns at most one A2DP request per connection, made only after the
// phone's window. Interruption: a newer connection or a disconnect cancels the
// verdict (unchanged). Final state: A2DP audio, or a connected source with its
// "audio link is not A2DP" verdict - never a link the daemon's own request kept
// busy until it dropped.
//
// The field sequence: the daemon issued AVRCP and A2DP ConnectProfile right
// after the ACL, the phone held the outgoing AVCTP connect for 40 s and refused
// it, BlueZ answered every further request "br-connection-busy", and the
// daemon's verdict logged that busy answer as a failed request.

// A source that sets A2DP up itself inside its window is never asked for a
// profile, through the same connect-then-verify sequence the watcher runs.
func TestBluetoothPeerSetupIsNotRacedByAProfileRequest(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	stubPulse(t, bt.log, func(args ...string) ([]byte, error) { return nil, nil })
	d.setBluetoothNative(true)
	shortSessionWindows(t)
	btSessionVerifyDeadline = 2 * time.Second
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, AudioSource: true,
		Advertised: []string{"a2dp-source", "avrcp-controller", "avrcp-target", "handsfree-gateway"},
	})
	// The phone's own setup lands after the first read: its transport appears
	// and the manager publishes the change.
	bt.mu.Lock()
	bt.sessionHook = func(call int) {
		if call != 1 {
			return
		}
		bt.setSession(bluetooth.AudioLink{
			Address: sessionTestAddress, Connected: true, AudioSource: true,
			A2DPState: "pending", AVRCPControl: true,
		})
		bt.Memory.SetMedia(bluetooth.MediaState{
			Present: true, DeviceAddress: sessionTestAddress, DeviceName: "Phone",
		})
	}
	bt.mu.Unlock()

	ready := d.connectBluetoothAudio(sessionTestAddress)
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, ready, newBTSessionGuard(), 1,
		func() bool { return true })
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("A2DP requests = %d while the source set up its own profiles, want none", got)
	}
	if got := bt.log.count("connect-audio"); got != 0 {
		t.Fatalf("profile requests raced the source's setup: %v", bt.log.list())
	}
	// The phone's own AVRCP connect is under way: it is not asked for either.
	if got := bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("AVRCP requests = %d while the source connects AVRCP itself, want none", got)
	}
	assertLog(t, d, "audio link for "+sessionTestAddress+" is A2DP")
}

// BlueZ refusing the one request because a connect is already in flight is
// not a failed request: the daemon waits for that connect's outcome and does
// not ask again.
func TestBluetoothSessionBusyRequestWaitsForTheConnectInFlight(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	// What the field link looked like at the verdict: BlueZ already reports
	// MediaControl1.Connected for the AVCTP connect it is still holding.
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, AudioSource: true, AVRCPControl: true,
		Advertised: []string{"a2dp-source", "avrcp-controller", "avrcp-target", "handsfree-gateway"},
	})
	bt.mu.Lock()
	bt.requestHook = func(context.Context) error {
		// The connect in flight completes after BlueZ refused the request; the
		// manager publishes it as an event, which the wait re-reads on.
		go func() {
			bt.setSession(bluetooth.AudioLink{
				Address: sessionTestAddress, Connected: true, AudioSource: true, A2DPState: "idle",
			})
			bt.Memory.SetMedia(bluetooth.MediaState{
				Present: true, DeviceAddress: sessionTestAddress, DeviceName: "Phone",
			})
		}()
		return fmt.Errorf("request the A2DP source profile of %s: %w: br-connection-busy",
			sessionTestAddress, bluetooth.ErrProfileBusy)
	}
	bt.mu.Unlock()

	guard := newBTSessionGuard()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 1,
		func() bool { return true })
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("A2DP requests = %d, want exactly one", got)
	}
	if guard.claimRequest(sessionTestAddress, 1, time.Now()) {
		t.Fatal("a busy answer let the same connection ask again")
	}
	assertNoLog(t, d, "A2DP profile request for")
	assertLog(t, d, "audio link for "+sessionTestAddress+" is A2DP")
}

// A connect in flight that never produces a transport ends in the bounded
// verdict, still with one request and no failure misreport.
func TestBluetoothSessionBusyRequestWithoutTransportIsBounded(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	btSessionRequestDeadline = 60 * time.Millisecond
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, AudioSource: true, AVRCPControl: true,
	})
	bt.mu.Lock()
	bt.requestErr = fmt.Errorf("request the A2DP source profile of %s: %w", sessionTestAddress, bluetooth.ErrProfileBusy)
	bt.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
			func() bool { return true })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait for a connect in flight was not bounded")
	}
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("A2DP requests = %d, want exactly one", got)
	}
	assertNoLog(t, d, "A2DP profile request for")
	assertLog(t, d, "not repeating the request")
	// The unconfirmed AVRCP channel is not reported as a profile that is up.
	assertLog(t, d, "profiles up: avrcp-unconfirmed")
}

// --- AVRCP behind the A2DP transport ------------------------------------------
//
// Trigger: a source's A2DP transport exists (its own setup, the daemon's one A2DP
// request - including the route restore of a source already connected at
// startup - or a connect that was in flight). Ownership: the source opens AVRCP
// itself inside btAVRCPWindow; otherwise the daemon asks once per connection,
// strictly after A2DP, because bluetoothd on the stock firmware loads only its
// a2dp and avrcp plugins and nothing else connects AVRCP. Final state: media
// commands work, or the source keeps its link and A2DP audio without them.

// publishSession changes the scripted link and publishes the change the way
// the manager does, so a signal-driven wait re-reads it.
func publishSession(bt *fakeSinkBluetooth, link bluetooth.AudioLink, name string) {
	bt.setSession(link)
	bt.Memory.SetMedia(bluetooth.MediaState{Present: true, DeviceAddress: link.Address, DeviceName: name})
}

func a2dpOnly() bluetooth.AudioLink {
	return bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true, A2DPState: "idle"}
}

// The device regression: the daemon restarted under a connected iPhone, asked
// for A2DP (the source had not reopened it), A2DP came up and AVRCP never did,
// so every media command failed. AVRCP is now requested exactly once, and only
// after the A2DP transport exists.
func TestBluetoothDaemonRequestedA2DPIsFollowedByOneAVRCPRequest(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})
	var afterA2DP bool
	bt.mu.Lock()
	bt.requestHook = func(context.Context) error {
		go publishSession(bt, a2dpOnly(), "Phone")
		return nil
	}
	bt.avrcpHook = func(context.Context) error {
		link, _ := bt.Session(context.Background(), sessionTestAddress)
		afterA2DP = link.A2DP()
		return nil
	}
	bt.mu.Unlock()

	guard := newBTSessionGuard()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 1,
		func() bool { return true })
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("A2DP requests = %d, want one", got)
	}
	if got := bt.avrcpRequestCount(); got != 1 {
		t.Fatalf("AVRCP requests = %d, want exactly one after A2DP came up", got)
	}
	if !afterA2DP {
		t.Fatal("AVRCP was requested before the A2DP transport existed")
	}
	// A second verdict inside the same connection does not ask again.
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), guard, 1,
		func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 1 {
		t.Fatalf("AVRCP requests = %d within one connection, want no repeat", got)
	}
}

// A source that has AVRCP up, or is already connecting it, is not asked.
func TestBluetoothAVRCPAlreadyUpIsNotRequested(t *testing.T) {
	cases := map[string]bluetooth.AudioLink{
		"player":     {AVRCP: true},
		"connecting": {AVRCPControl: true},
	}
	for name, avrcp := range cases {
		t.Run(name, func(t *testing.T) {
			bt := newFakeSinkBluetooth()
			d := newBluetoothOrderingDaemon(t, bt)
			shortSessionWindows(t)
			d.setBluetoothNative(true)
			link := a2dpOnly()
			link.AVRCP, link.AVRCPControl = avrcp.AVRCP, avrcp.AVRCPControl
			bt.setSession(link)
			d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
				func() bool { return true })
			if got := bt.requestCount() + bt.avrcpRequestCount(); got != 0 {
				t.Fatalf("profile requests = %d for a link with A2DP and AVRCP, want none", got)
			}
		})
	}
}

// A source-initiated link that reaches A2DP but leaves AVRCP closed past the
// source's window gets the same single deferred request; a superseded
// generation does not.
func TestBluetoothSourceA2DPWithoutAVRCPGetsOneDeferredRequest(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	bt.setSession(a2dpOnly())
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 2,
		func() bool { return false })
	if got := bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("AVRCP requests = %d for a superseded generation, want none", got)
	}
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
		func() bool { return true })
	if got, a2dp := bt.avrcpRequestCount(), bt.requestCount(); got != 1 || a2dp != 0 {
		t.Fatalf("requests: avrcp=%d a2dp=%d, want one AVRCP request and no A2DP request", got, a2dp)
	}
}

// A busy AVRCP request is waited out for the connect in flight, not repeated or
// reported as failed.
func TestBluetoothAVRCPBusyWaitsForTheConnectInFlight(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	bt.setSession(a2dpOnly())
	bt.mu.Lock()
	bt.avrcpHook = func(context.Context) error {
		up := a2dpOnly()
		up.AVRCP, up.AVRCPControl = true, true
		go publishSession(bt, up, "Phone (AVRCP)")
		return fmt.Errorf("request the AVRCP profile of %s: %w: br-connection-busy",
			sessionTestAddress, bluetooth.ErrProfileBusy)
	}
	bt.mu.Unlock()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
		func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 1 {
		t.Fatalf("AVRCP requests = %d, want exactly one", got)
	}
	assertLog(t, d, "AVRCP for "+sessionTestAddress+": a connect is already in flight")
	assertNoLog(t, d, "AVRCP profile request for")
	assertNoLog(t, d, "is still not up")
}

// A refused AVRCP request costs media commands only: the daemon asks nothing
// else of the source, never disconnects it, and leaves the A2DP link and its
// stream alone.
func TestBluetoothAVRCPFailureKeepsTheLinkAndAudio(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	bt.setSession(a2dpOnly())
	bt.mu.Lock()
	bt.avrcpErr = errors.New("Connection refused")
	bt.mu.Unlock()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(), newBTSessionGuard(), 1,
		func() bool { return true })
	if got, a2dp := bt.avrcpRequestCount(), bt.requestCount(); got != 1 || a2dp != 0 {
		t.Fatalf("requests: avrcp=%d a2dp=%d, want one AVRCP attempt and nothing else", got, a2dp)
	}
	assertLog(t, d, "its A2DP audio continues without media commands")
	if link, _ := bt.Session(context.Background(), sessionTestAddress); !link.Connected || !link.A2DP() {
		t.Fatalf("link after a refused AVRCP request = %+v, want it connected with A2DP", link)
	}
}

func assertLog(t *testing.T, d *Daemon, fragment string) {
	t.Helper()
	for _, e := range d.logs.Snapshot("") {
		if strings.Contains(e.Message, fragment) {
			return
		}
	}
	t.Fatalf("no log line contains %q", fragment)
}

func assertNoLog(t *testing.T, d *Daemon, fragment string) {
	t.Helper()
	for _, e := range d.logs.Snapshot("") {
		if strings.Contains(e.Message, fragment) {
			t.Fatalf("unexpected log line %q", e.Message)
		}
	}
}

// --- SDP and idle-transport wake-ups -----------------------------------------

// A connected peer whose SDP has not completed is not an ACL-only verdict:
// its empty UUID list means "not read yet". The verdict must wait and be woken
// by the link event BlueZ publishes when ServicesResolved flips, even though
// the projected media state does not change. An idle A2DP transport that then
// appears is sufficient; playback need not start.
func TestBluetoothSessionWaitsOutPendingSDPAndObservesIdleTransport(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, ServicesPending: true,
	})
	bt.mu.Lock()
	bt.sessionHook = func(call int) {
		if call != 1 {
			return
		}
		// SDP resolves without changing MediaState; the manager publishes only
		// the link wake-up. The transport is configured idle.
		go func() {
			bt.setSession(bluetooth.AudioLink{
				Address: sessionTestAddress, Connected: true, AudioSource: true,
				A2DPState: "idle",
			})
			bt.Memory.SimulateLink(sessionTestAddress)
		}()
	}
	bt.mu.Unlock()

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("A2DP requests = %d after the peer resolved its own idle transport, want none", got)
	}
	assertLog(t, d, "audio link for "+sessionTestAddress+" is A2DP")
	assertNoLog(t, d, "without an A2DP transport")
}

// A peer that never resolves its SDP inside the window is not asked for
// A2DP: an empty UUID list is not a non-audio verdict, and the profile request
// would be made before the peer told BlueZ what it supports.
func TestBluetoothSessionPendingSDPDoesNotRequestA2DP(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, ServicesPending: true,
	})
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.requestCount(); got != 0 {
		t.Fatalf("A2DP requests = %d while SDP was unresolved, want none", got)
	}
	assertLog(t, d, "still resolving its services")
}

// A first bond can finish SDP after the peer-first media window. Pending
// services get their own budget; if discovery completes only after that, the
// same connection's verdict is re-entered (rather than the source being
// treated as non-audio or asked for A2DP while unresolved).
func TestBluetoothSessionLateSDPBeyondPeerFirstWindow(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, ServicesPending: true,
	})

	registry := newBTSessionRegistry()
	generation, _ := registry.connect(sessionTestAddress)
	run := &btSessionRun{}
	registry.begin(sessionTestAddress, run)
	guard := newBTSessionGuard()
	// Discovery outlives the SDP budget: no verdict and no profile request.
	awaitingDiscovery := d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		guard, generation, func() bool { return registry.current(sessionTestAddress, generation) })
	if !awaitingDiscovery {
		t.Fatal("an unresolved link did not leave the verdict waiting for discovery")
	}
	if got := bt.requestCount() + bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("profile requests = %d while SDP exceeded its budget, want none", got)
	}
	assertLog(t, d, "discovery completion will re-enter this connection")

	// Discovery completes between the verdict returning and its run being
	// retired. Hand that event to the still-installed run instead of losing
	// its only wakeup. An idle transport must count without any request.
	bt.setSession(bluetooth.AudioLink{
		Address: sessionTestAddress, Connected: true, AudioSource: true, A2DPState: "idle",
	})
	if !registry.noteServicesResolved(sessionTestAddress) || !registry.finish(sessionTestAddress, run, awaitingDiscovery) {
		t.Fatal("discovery completing at the deadline did not resume the verdict")
	}
	awaitingDiscovery = d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		guard, generation, func() bool { return registry.current(sessionTestAddress, generation) })
	if registry.finish(sessionTestAddress, run, awaitingDiscovery) || registry.hasActive(sessionTestAddress) {
		t.Fatal("the completed verdict kept discovery work active")
	}
	if got := bt.requestCount() + bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("profile requests = %d after late discovery with A2DP up, want none", got)
	}
	assertLog(t, d, "audio link for "+sessionTestAddress+" is A2DP")
}

// A watch resync must judge the live connection without granting another
// attempt. The registry keeps the generation, and the guard refuses a second
// request for it.
func TestBluetoothResyncKeepsTheConnectionRequestBudget(t *testing.T) {
	registry := newBTSessionRegistry()
	generation, fresh := registry.connect(sessionTestAddress)
	if !fresh || generation == 0 {
		t.Fatalf("first connect = (%d, %v), want a fresh generation", generation, fresh)
	}
	guard := newBTSessionGuard()
	now := time.Now()
	if !guard.claimRequest(sessionTestAddress, generation, now) {
		t.Fatal("the connection's first request was refused")
	}
	guard.finishRequest(sessionTestAddress, generation, now)

	// A resync observes the same live connection; it must not advance it.
	resynced, ok := registry.ensureConnected(sessionTestAddress)
	if !ok || resynced != generation {
		t.Fatalf("resync generation = (%d, %v), want (%d, true)", resynced, ok, generation)
	}
	if guard.claimRequest(sessionTestAddress, resynced, now.Add(time.Second)) {
		t.Fatal("a resync renewed a peer's request budget")
	}
	// A duplicate connect event for the same live link is not a new connection
	// either.
	if duplicate, fresh := registry.connect(sessionTestAddress); fresh || duplicate != generation {
		t.Fatalf("duplicate connect = (%d, %v), want (%d, false)", duplicate, fresh, generation)
	}
}

// Only the discovery-completion link event may start a new verdict after the
// SDP budget; player, transport and control link changes wake an existing one
// and must not restart a full verdict.
func TestBluetoothLinkEventReentryIsOnlyDiscoveryCompletion(t *testing.T) {
	cases := []struct {
		name string
		ev   bluetooth.Event
		want bool
	}{
		{"services-resolved", bluetooth.Event{Kind: bluetooth.EventLink, DeviceAddress: sessionTestAddress, Detail: bluetooth.LinkReasonServicesResolved}, true},
		{"unrelated-link", bluetooth.Event{Kind: bluetooth.EventLink, DeviceAddress: sessionTestAddress}, false},
		{"media", bluetooth.Event{Kind: bluetooth.EventMedia, DeviceAddress: sessionTestAddress, Detail: bluetooth.LinkReasonServicesResolved}, false},
		{"no-address", bluetooth.Event{Kind: bluetooth.EventLink, Detail: bluetooth.LinkReasonServicesResolved}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := servicesResolvedLinkEvent(tc.ev); got != tc.want {
				t.Fatalf("servicesResolvedLinkEvent(%+v) = %v, want %v", tc.ev, got, tc.want)
			}
		})
	}
}

// An authoritative resync reconciles every current address, not just the
// selected media source, and ends generations the manager no longer reports
// connected even when their disconnect event was lost.
func TestBluetoothResyncDropsMissingAddressesAndKeepsAllCurrent(t *testing.T) {
	const otherAddress = "AA:BB:CC:DD:EE:02"
	registry := newBTSessionRegistry()
	generationA, _ := registry.connect(sessionTestAddress)
	generationB, _ := registry.connect(otherAddress)

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	registry.begin(otherAddress, &btSessionRun{cancel: cancelB})

	// B's disconnect was coalesced away; A is still connected. The resync's
	// connected set, not the selected media snapshot, is authoritative.
	cancels := registry.dropMissing(map[string]bool{sessionTestAddress: true})
	if len(cancels) != 1 {
		t.Fatalf("canceled runs = %d, want the missing address's one run", len(cancels))
	}
	for _, cancel := range cancels {
		cancel()
	}
	if ctxB.Err() == nil {
		t.Fatal("a missing address's verification was not canceled")
	}
	if registry.current(otherAddress, generationB) {
		t.Fatal("a missing address kept a live generation")
	}
	if got, ok := registry.ensureConnected(sessionTestAddress); !ok || got != generationA {
		t.Fatalf("current address generation = (%d, %v), want (%d, true)", got, ok, generationA)
	}
	// The current address was not present as an active run only because none
	// was installed; the companion ownership test covers cancellation of an
	// active verdict. Dropping the missing address must not require the
	// selected media address to be the only one reconciled.
}

// Verification is owned per address and per actual connection: another
// device's disconnect cancels only its own verdict, and a real reconnect of
// the first peer advances its generation.
func TestBluetoothVerificationOwnershipIsPerAddressAndConnection(t *testing.T) {
	const otherAddress = "AA:BB:CC:DD:EE:02"
	registry := newBTSessionRegistry()
	generationA, _ := registry.connect(sessionTestAddress)
	generationB, _ := registry.connect(otherAddress)

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelA()
	defer cancelB()
	registry.begin(sessionTestAddress, &btSessionRun{cancel: cancelA})
	registry.begin(otherAddress, &btSessionRun{cancel: cancelB})

	// Another device leaving must not cancel this peer's pending verdict.
	registry.disconnect(otherAddress)()
	if ctxA.Err() != nil {
		t.Fatal("another source's disconnect canceled this source's verification")
	}
	if ctxB.Err() == nil {
		t.Fatal("the disconnected source's verification was not canceled")
	}
	if !registry.current(sessionTestAddress, generationA) {
		t.Fatal("another source's disconnect invalidated this source's verdict")
	}
	if registry.current(otherAddress, generationB) {
		t.Fatal("a disconnected source still had a live generation")
	}

	// A real disconnect then reconnect of the same peer advances its
	// generation and cancels the old verdict; the old generation is no longer
	// current.
	if cancel := registry.disconnect(sessionTestAddress); cancel == nil {
		t.Fatal("the disconnected source's verification was not canceled")
	}
	reconnected, fresh := registry.connect(sessionTestAddress)
	if !fresh || reconnected <= generationA {
		t.Fatalf("reconnect generation = (%d, %v), want a newer generation", reconnected, fresh)
	}
	if registry.current(sessionTestAddress, generationA) {
		t.Fatal("the superseded connection generation is still current")
	}
	registry.cancelAll()
}

// --- AVRCP provisional state and fallback ownership --------------------------

// MediaControl1.Connected means an AVCTP connect started, not that AVRCP is
// up. A provisional control session that fails without producing a
// MediaPlayer1 gets one deferred request; the request is never made while the
// connect is still in flight.
func TestBluetoothAVRCPProvisionalFailureGetsOneDeferredRequest(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	provisional := a2dpOnly()
	provisional.AVRCPControl = true
	bt.setSession(provisional)
	bt.mu.Lock()
	bt.sessionHook = func(call int) {
		if call != 4 {
			return
		}
		go func() {
			failed := a2dpOnly()
			bt.setSession(failed)
			bt.Memory.SimulateLink(sessionTestAddress)
		}()
	}
	bt.mu.Unlock()

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 1 {
		t.Fatalf("AVRCP requests = %d after the provisional connect failed, want exactly one", got)
	}
	assertLog(t, d, "requesting its AVRCP profile")
}

func TestBluetoothAVRCPProvisionalStillConnectingIsNotRaced(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	btSessionRequestDeadline = 80 * time.Millisecond
	d.setBluetoothNative(true)
	provisional := a2dpOnly()
	provisional.AVRCPControl = true
	bt.setSession(provisional)

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("AVRCP requests = %d while the source still connects AVRCP, want none", got)
	}
	assertLog(t, d, "still connecting at the bound")
}

func TestBluetoothAVRCPProvisionalPlayerEndsTheWait(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	provisional := a2dpOnly()
	provisional.AVRCPControl = true
	bt.setSession(provisional)
	bt.mu.Lock()
	bt.sessionHook = func(call int) {
		if call != 4 {
			return
		}
		go func() {
			up := a2dpOnly()
			up.AVRCP, up.AVRCPControl = true, true
			bt.setSession(up)
			bt.Memory.SimulateLink(sessionTestAddress)
		}()
	}
	bt.mu.Unlock()

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("AVRCP requests = %d after the source completed AVRCP itself, want none", got)
	}
	assertLog(t, d, "came up on the source's own connect")
}

// A locally timed-out A2DP ConnectProfile is not a failure verdict: bluetoothd
// still owns the connect. The daemon observes the transport without issuing a
// duplicate request.
func TestBluetoothSessionLocalA2DPTimeoutIsOutcomeUnknown(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	bt.setSession(bluetooth.AudioLink{Address: sessionTestAddress, Connected: true, AudioSource: true})
	bt.mu.Lock()
	bt.requestHook = func(context.Context) error {
		go publishSession(bt, a2dpOnly(), "Phone")
		return context.DeadlineExceeded
	}
	bt.mu.Unlock()

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.requestCount(); got != 1 {
		t.Fatalf("A2DP requests = %d after a local timeout, want exactly one (no duplicate)", got)
	}
	assertLog(t, d, "timed out locally, so its outcome is unknown")
	assertLog(t, d, "audio link for "+sessionTestAddress+" is A2DP")
	assertNoLog(t, d, "A2DP profile request for "+sessionTestAddress+" failed")
}

// A locally timed-out AVRCP request is likewise not a refusal: the daemon
// waits for the connect's outcome and does not issue a duplicate.
func TestBluetoothAVRCPLocalTimeoutIsOutcomeUnknown(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(true)
	bt.setSession(a2dpOnly())
	bt.mu.Lock()
	bt.avrcpHook = func(context.Context) error {
		up := a2dpOnly()
		up.AVRCP, up.AVRCPControl = true, true
		go publishSession(bt, up, "Phone (AVRCP)")
		return context.DeadlineExceeded
	}
	bt.mu.Unlock()
	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 1 {
		t.Fatalf("AVRCP requests = %d after a local timeout, want exactly one", got)
	}
	assertLog(t, d, "AVRCP for "+sessionTestAddress+": the request timed out locally")
	assertNoLog(t, d, "AVRCP profile request for "+sessionTestAddress+" failed")
}

// In the PulseAudio owner mode ConnectAudio owns A2DP and AVRCP. Native AVRCP
// recovery must not fire a second request behind it.
func TestBluetoothNativeAVRCPRecoveryDoesNotRepeatPulseAudioConnectAudio(t *testing.T) {
	bt := newFakeSinkBluetooth()
	d := newBluetoothOrderingDaemon(t, bt)
	shortSessionWindows(t)
	d.setBluetoothNative(false)
	bt.setSession(a2dpOnly())

	d.verifyBluetoothSession(context.Background(), sessionTestAddress, closedChannel(),
		newBTSessionGuard(), 1, func() bool { return true })
	if got := bt.avrcpRequestCount(); got != 0 {
		t.Fatalf("AVRCP requests = %d while PulseAudio owns the route, want none", got)
	}
	assertNoLog(t, d, "requesting its AVRCP profile")
}
