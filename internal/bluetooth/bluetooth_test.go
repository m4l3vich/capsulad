package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func obj(iface string, props map[string]dbus.Variant) map[string]map[string]dbus.Variant {
	return map[string]map[string]dbus.Variant{iface: props}
}

func playerObjects(playing bool) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
	status := "paused"
	if playing {
		status = "playing"
	}
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	track := map[string]dbus.Variant{
		"Title":    dbus.MakeVariant("Scarlet Fire"),
		"Artist":   dbus.MakeVariant("Otis McDonald"),
		"Album":    dbus.MakeVariant("Single"),
		"Duration": dbus.MakeVariant(uint32(215000)),
	}
	return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0": obj("org.bluez.Adapter1", map[string]dbus.Variant{
			"Powered": dbus.MakeVariant(true), "Discoverable": dbus.MakeVariant(false),
			"Pairable": dbus.MakeVariant(true), "Address": dbus.MakeVariant("8A:7C:50:49:22:22"),
		}),
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:FF"), "Alias": dbus.MakeVariant("Test phone"),
			"Paired": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
		}),
		dev + "/player0": obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
			"Status": dbus.MakeVariant(status), "Position": dbus.MakeVariant(uint32(42000)),
			"Track": dbus.MakeVariant(track), "Device": dbus.MakeVariant(dev),
		}),
	}
}

func TestMediaFromPlayerCarriesMetadata(t *testing.T) {
	state := mediaFrom(playerObjects(true))
	if !state.Present || !state.Playing {
		t.Fatalf("state = %+v", state)
	}
	if state.Title != "Scarlet Fire" || state.Artist != "Otis McDonald" || state.Album != "Single" {
		t.Fatalf("metadata = %+v", state)
	}
	if state.DurationMS != 215000 || state.PositionMS != 42000 {
		t.Fatalf("timing = %+v", state)
	}
	if state.DeviceAddress != "AA:BB:CC:DD:EE:FF" || state.DeviceName != "Test phone" {
		t.Fatalf("device = %+v", state)
	}
}

func TestMediaFromControlFallback(t *testing.T) {
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0/dev_AA": {
			"org.bluez.Device1":       {"Address": dbus.MakeVariant("AA:BB"), "Alias": dbus.MakeVariant("Phone"), "Connected": dbus.MakeVariant(true)},
			"org.bluez.MediaControl1": {"Connected": dbus.MakeVariant(true)},
		},
	}
	state := mediaFrom(objs)
	if !state.Present || state.Detail == "" {
		t.Fatalf("control fallback = %+v", state)
	}
}

func TestMediaFromTransportFallback(t *testing.T) {
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0/dev_AA/sep1/fd0": {
			"org.bluez.MediaTransport1": {"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dbus.ObjectPath("/org/bluez/hci0/dev_AA"))},
		},
	}
	state := mediaFrom(objs)
	if !state.Present {
		t.Fatalf("transport fallback = %+v", state)
	}
	if empty := mediaFrom(map[dbus.ObjectPath]map[string]map[string]dbus.Variant{}); empty.Present {
		t.Fatalf("empty tree reported a source: %+v", empty)
	}
}

func TestDevicesFromAndUnpairLookup(t *testing.T) {
	objs := playerObjects(true)
	devices := devicesFrom(objs)
	if len(devices) != 1 || devices[0].Name != "Test phone" || !devices[0].Paired || !devices[0].Connected {
		t.Fatalf("devices = %+v", devices)
	}
	if path := findDevicePath(objs, "aa:bb:cc:dd:ee:ff"); path == "" {
		t.Fatal("address lookup is not case-insensitive")
	}
}

func TestMemoryManagerEventsAndCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewMemory()
	events := m.Watch(ctx)

	m.SimulateConnect(Device{Address: "AA:BB", Name: "Phone"}, MediaState{Title: "Song", Playing: true})
	select {
	case ev := <-events:
		if ev.Kind != EventConnected || ev.DeviceName != "Phone" || !ev.Media.Present {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no connect event")
	}

	if err := m.Command(ctx, CommandPause); err != nil {
		t.Fatal(err)
	}
	state, _ := m.Media(ctx)
	if state.Playing {
		t.Fatal("pause did not change state")
	}
	devices, _ := m.PairedDevices(ctx)
	if len(devices) != 1 {
		t.Fatalf("paired devices = %+v", devices)
	}
	if err := m.Unpair(ctx, "AA:BB"); err != nil {
		t.Fatal(err)
	}
	if devices, _ = m.PairedDevices(ctx); len(devices) != 0 {
		t.Fatalf("device still paired: %+v", devices)
	}
}

// volumeVia resolves the displayed source's absolute-volume target through the
// production path (volumeTarget, the same resolver SetTransportVolume and
// TransportVolume use) and decodes the level the way they do.
func volumeVia(b *BlueZ, objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, device string) (uint16, bool) {
	path, props, hasVolume := b.volumeTarget(objs, device)
	if path == "" || !hasVolume {
		return 0, false
	}
	return transportVolumeValue(props), true
}

func TestTransportVolumeAndUsableTransport(t *testing.T) {
	const address = "AA:BB:CC:DD:EE:01"
	device := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	path := device + "/sep2/fd0"
	objects := func(state string, volume bool) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
		props := map[string]dbus.Variant{
			"UUID":   dbus.MakeVariant(a2dpSinkUUID),
			"Codec":  dbus.MakeVariant(byte(0)),
			"State":  dbus.MakeVariant(state),
			"Device": dbus.MakeVariant(device),
		}
		if volume {
			props["Volume"] = dbus.MakeVariant(uint16(64))
		}
		return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
			device: obj("org.bluez.Device1", map[string]dbus.Variant{
				"Address": dbus.MakeVariant(address), "Alias": dbus.MakeVariant("Phone"),
				"Paired": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
			}),
			path: {"org.bluez.MediaTransport1": props},
		}
	}
	b := &BlueZ{}
	if volume, ok := volumeVia(b, objects("pending", true), address); !ok || volume != 64 {
		t.Fatalf("pending volume = %d, ok=%v", volume, ok)
	}
	if volume, ok := volumeVia(b, objects("pending", true), "AA:BB:CC:DD:EE:FF"); ok || volume != 0 {
		t.Fatalf("foreign source volume = %d, ok=%v; want no transport", volume, ok)
	}
	if key := usableTransportKey(objects("pending", true), ""); key == "" {
		t.Fatal("pending transport was not reported as usable")
	}
	if key := usableTransportKey(objects("active", true), ""); key == "" {
		t.Fatal("active transport was not reported as usable")
	}
	// An idle transport exists before playback but acquiring it blocks forever.
	if key := usableTransportKey(objects("idle", true), ""); key != "" {
		t.Fatalf("idle transport reported usable: %q", key)
	}
	if _, ok := volumeVia(b, map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		path: {"org.bluez.MediaTransport1": {"State": dbus.MakeVariant("active")}},
	}, address); ok {
		t.Fatal("transport without Volume reported a level")
	}
}

// TestVolumeTransportTargetsDisplayedSource pins the two-source rule: an
// active transport from a background phone must not win over the displayed
// source's pending/idle transport.
func TestVolumeTransportTargetsDisplayedSource(t *testing.T) {
	displayed := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	foreign := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02")
	displayedTransport := displayed + "/sep2/fd0"
	foreignTransport := foreign + "/sep2/fd0"
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		displayed: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:01"), "Alias": dbus.MakeVariant("Displayed"),
			"Paired": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
		}),
		foreign: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:02"), "Alias": dbus.MakeVariant("Background"),
			"Paired": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
		}),
		displayedTransport: obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
			"Device": dbus.MakeVariant(displayed), "State": dbus.MakeVariant("pending"), "Volume": dbus.MakeVariant(uint16(40)),
		}),
		foreignTransport: obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
			"Device": dbus.MakeVariant(foreign), "State": dbus.MakeVariant("active"), "Volume": dbus.MakeVariant(uint16(100)),
		}),
	}
	path, props := findVolumeTransport(objs, "AA:BB:CC:DD:EE:01")
	if path != displayedTransport || uint16PropOut(props) != 40 {
		t.Fatalf("displayed volume transport = %q volume=%d", path, uint16PropOut(props))
	}
	b := &BlueZ{}
	if volume, ok := volumeVia(b, objs, "AA:BB:CC:DD:EE:01"); !ok || volume != 40 {
		t.Fatalf("displayed volume = %d ok=%v", volume, ok)
	}
	if volume, ok := volumeVia(b, objs, "AA:BB:CC:DD:EE:02"); !ok || volume != 100 {
		t.Fatalf("background volume = %d ok=%v", volume, ok)
	}
	// The sink's acquired transport wins over the tree lookup, and a transport
	// acquired for another source is never used.
	b.transport = foreignTransport
	if volume, ok := volumeVia(b, objs, "AA:BB:CC:DD:EE:01"); !ok || volume != 40 {
		t.Fatalf("foreign acquired transport captured the displayed volume = %d ok=%v", volume, ok)
	}
	b.transport = displayedTransport
	delete(objs[displayedTransport]["org.bluez.MediaTransport1"], "Volume")
	if path, _, hasVolume := b.volumeTarget(objs, "AA:BB:CC:DD:EE:01"); path != displayedTransport || hasVolume {
		t.Fatalf("acquired target = %q hasVolume=%v, want it without Volume", path, hasVolume)
	}
	if path, _ := findVolumeTransport(objs, ""); path != "" {
		t.Fatalf("empty device selected %q", path)
	}
}

func uint16PropOut(props map[string]dbus.Variant) uint16 {
	switch v := props["Volume"].Value().(type) {
	case uint16:
		return v
	case uint32:
		return uint16(v)
	}
	return 0
}

func TestTransportVolumeSignalRecognition(t *testing.T) {
	volumeChanged := &dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{
			"org.bluez.MediaTransport1",
			map[string]dbus.Variant{"Volume": dbus.MakeVariant(uint16(12))},
			[]string{},
		},
	}
	if !transportVolumeSignal(volumeChanged) {
		t.Fatal("transport volume change was not recognized")
	}
	stateChanged := &dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{"org.bluez.MediaTransport1", map[string]dbus.Variant{"State": dbus.MakeVariant("active")}, []string{}},
	}
	if transportVolumeSignal(stateChanged) {
		t.Fatal("non-volume property change was treated as a volume change")
	}
	if transportVolumeSignal(&dbus.Signal{Name: "org.freedesktop.DBus.Properties.PropertiesChanged", Body: []any{"org.bluez.Adapter1", map[string]dbus.Variant{"Volume": dbus.MakeVariant(uint16(1))}}}) {
		t.Fatal("volume on another interface was treated as transport volume")
	}

	restart := &dbus.Signal{Name: "org.freedesktop.DBus.NameOwnerChanged", Body: []any{"org.bluez", ":1.1", ":1.2"}}
	if !bluezRestarted(restart) {
		t.Fatal("BlueZ owner change was not recognized")
	}
	if bluezRestarted(&dbus.Signal{Name: "org.freedesktop.DBus.NameOwnerChanged", Body: []any{"org.freedesktop.login1", "", ":1.3"}}) {
		t.Fatal("unrelated name owner change treated as a BlueZ restart")
	}
}

// TestMemoryVolumeEvents pins the volume contract the daemon relies on: a
// framework write never comes back as a source change, while a simulated
// source change is published once.
func TestMemoryVolumeEvents(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewMemory()
	events := m.Watch(ctx)
	m.SimulateConnect(Device{Address: "AA:BB", Name: "Phone"}, MediaState{})
	select {
	case ev := <-events:
		if ev.Kind != EventConnected {
			t.Fatalf("first event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no connect event")
	}

	if err := m.SetTransportVolume(ctx, 0.5); err != nil {
		t.Fatal(err)
	}
	if level, ok := m.TransportVolumeWritten(); !ok || level != 64 {
		t.Fatalf("mirrored volume = %d, written=%v", level, ok)
	}
	select {
	case ev := <-events:
		t.Fatalf("framework volume write was echoed: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}

	m.SimulateVolume(127)
	select {
	case ev := <-events:
		if state := m.SourceVolume(); ev.Kind != EventVolume || state.Level != 127 || state.Baseline == state.Revision {
			t.Fatalf("volume event = %+v, observation = %+v", ev, state)
		}
	case <-time.After(time.Second):
		t.Fatal("no volume event for a source change")
	}

	m.SimulateDisconnect("AA:BB")
	select {
	case ev := <-events:
		if ev.Kind != EventDisconnected {
			t.Fatalf("disconnect event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no disconnect event")
	}
	if m.SourceVolume().Available {
		t.Fatal("volume still available after disconnect")
	}
}

// TestMemoryIncomingPolicy pins the two-control contract shared by the
// simulator and the daemon tests: incoming off keeps the radio powered, denies
// paired and new inbound links, and disables discoverability; discoverability
// implies incoming; hidden with incoming on still allows paired reconnects.
func TestMemoryIncomingPolicy(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()

	// Paired devices reconnect while hidden.
	paired := Device{Address: "AA:BB:CC:DD:EE:01", Name: "Phone", Paired: true}
	if err := m.SimulateIncomingConnection(paired, MediaState{}); err != nil {
		t.Fatalf("paired reconnect while hidden: %v", err)
	}
	m.SimulateDisconnect(paired.Address)

	// A new device needs the discoverability window.
	newDevice := Device{Address: "AA:BB:CC:DD:EE:02", Name: "New phone"}
	if err := m.SimulateIncomingConnection(newDevice, MediaState{}); err != ErrPairingDisabled {
		t.Fatalf("new device while hidden: err=%v, want ErrPairingDisabled", err)
	}
	if err := m.SetDiscoverable(ctx, true); err != nil {
		t.Fatal(err)
	}
	status, _ := m.Status(ctx)
	if !status.IncomingConnections || !status.Discoverable {
		t.Fatalf("discoverability did not imply incoming: %+v", status)
	}
	if err := m.SimulateIncomingConnection(newDevice, MediaState{}); err != nil {
		t.Fatalf("new device while discoverable: %v", err)
	}
	m.SimulateDisconnect(newDevice.Address)

	// Incoming off denies even the bonded device and clears discoverability,
	// while the adapter stays powered.
	if err := m.SetIncomingConnections(ctx, false); err != nil {
		t.Fatal(err)
	}
	status, _ = m.Status(ctx)
	if !status.Powered || status.IncomingConnections || status.Discoverable {
		t.Fatalf("incoming off status = %+v; want powered, hidden and non-connectable", status)
	}
	if err := m.SimulateIncomingConnection(paired, MediaState{}); err != ErrIncomingDisabled {
		t.Fatalf("paired inbound while incoming off: err=%v, want ErrIncomingDisabled", err)
	}

	// Enabling incoming alone does not re-open the discovery window.
	if err := m.SetIncomingConnections(ctx, true); err != nil {
		t.Fatal(err)
	}
	status, _ = m.Status(ctx)
	if !status.IncomingConnections || status.Discoverable {
		t.Fatalf("incoming on status = %+v; want connectable and hidden", status)
	}
}

func TestMgmtCommandCodec(t *testing.T) {
	packet := encodeMgmtCommand(mgmtOpSetConnectable, 0, mgmtSetConnectableParams(false))
	if len(packet) != 7 || packet[0] != 0x07 || packet[1] != 0x00 || packet[2] != 0x00 ||
		packet[3] != 0x00 || packet[4] != 0x01 || packet[5] != 0x00 || packet[6] != 0x00 {
		t.Fatalf("set connectable packet = %v", packet)
	}
	if got := mgmtSetConnectableParams(true); len(got) != 1 || got[0] != 1 {
		t.Fatalf("connectable on params = %v", got)
	}
	if got := mgmtRemoveAllDevicesParams(); len(got) != 7 {
		t.Fatalf("remove-all params = %v", got)
	} else {
		for _, b := range got {
			if b != 0 {
				t.Fatalf("remove-all params = %v, want an all-zero address and BR/EDR type", got)
			}
		}
	}

	// Command Complete: event 0x0001, index, len, opcode, status, current
	// settings. Connectable is bit 1.
	reply := []byte{0x01, 0x00, 0x00, 0x00, 0x07, 0x00, 0x07, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
	event, ok := decodeMgmtEvent(reply)
	if !ok {
		t.Fatal("command complete did not decode")
	}
	result, ok := parseMgmtCommandResult(event, mgmtOpSetConnectable)
	if !ok || result.Status != mgmtStatusSuccess {
		t.Fatalf("result = %+v ok=%v", result, ok)
	}
	if len(result.Data) != 4 || result.Data[0]&0x02 == 0 {
		t.Fatalf("set-connectable current settings = %v", result.Data)
	}
	// Read Controller Information carries settings after address, version,
	// manufacturer and supported settings.
	controllerInfo := make([]byte, 17)
	controllerInfo[13] = 0x02
	if on, ok := parseConnectableSettings(controllerInfo); !ok || !on {
		t.Fatalf("connectable settings = %v ok=%v", on, ok)
	}
	if on, ok := parseConnectableSettings([]byte{0, 0, 0, 0}); ok || on {
		t.Fatal("short controller info reply reported a setting")
	}

	// Command Status only carries the opcode and status.
	statusReply := []byte{0x02, 0x00, 0x00, 0x00, 0x03, 0x00, 0x07, 0x00, 0x0c}
	event, ok = decodeMgmtEvent(statusReply)
	if !ok {
		t.Fatal("command status did not decode")
	}
	result, ok = parseMgmtCommandResult(event, mgmtOpSetConnectable)
	if !ok || result.Status != 0x0c || result.Data != nil {
		t.Fatalf("status result = %+v ok=%v", result, ok)
	}
	if idx, err := controllerIndex("hci0"); err != nil || idx != 0 {
		t.Fatalf("hci0 index = %d err=%v", idx, err)
	}
	if _, err := controllerIndex("usb0"); err == nil {
		t.Fatal("non-hci adapter id accepted")
	}
}

// TestMemoryWatcherClosePublishConcurrent pins the subscription ownership
// rule: closes and publishes share the manager mutex, so a watcher cancelled
// while a source update is being published cannot panic on a closed channel.
func TestMemoryWatcherClosePublishConcurrent(t *testing.T) {
	m := NewMemory()
	m.SimulateConnect(Device{Address: "AA:BB", Name: "Phone"}, MediaState{})
	for range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		ch := m.Watch(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i := range 20 {
				m.SimulateVolume(uint16(i))
			}
		}()
		cancel()
		for range ch {
		}
		<-done
	}
}

// TestBlueZAdapterPublisherCloseConcurrent covers the real manager's event
// publisher, not only the simulator.
func TestBlueZAdapterPublisherCloseConcurrent(t *testing.T) {
	b := &BlueZ{subs: map[int]chan Event{}}
	for range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		ch := b.Watch(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range 20 {
				b.publishAdapterEvent()
			}
		}()
		cancel()
		for range ch {
		}
		<-done
	}
}

// TestApplyConnectablePolicyOrder pins the deny ordering: connectable off is
// written before the action list is cleared, and the clear is skipped when
// incoming is enabled.
func TestApplyConnectablePolicyOrder(t *testing.T) {
	oldSet, oldClear := adapterSetConnectable, adapterClearAcceptList
	t.Cleanup(func() { adapterSetConnectable, adapterClearAcceptList = oldSet, oldClear })
	var calls []string
	adapterSetConnectable = func(_ context.Context, adapter string, on bool) error {
		calls = append(calls, fmt.Sprintf("set:%v:%s", on, adapter))
		return nil
	}
	adapterClearAcceptList = func(_ context.Context, adapter string) error {
		calls = append(calls, "clear:"+adapter)
		return nil
	}

	b := &BlueZ{adapter: "/org/bluez/hci0", incomingConfigured: true, incomingEnabled: false}
	if err := b.applyConnectablePolicyLocked(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "set:false:hci0" || calls[1] != "clear:hci0" {
		t.Fatalf("incoming off calls = %v; want connectable off then action-list clear", calls)
	}
	calls = nil
	b.incomingEnabled = true
	if err := b.applyConnectablePolicyLocked(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "set:true:hci0" {
		t.Fatalf("incoming on calls = %v; want only connectable on", calls)
	}
	calls = nil
	b.incomingConfigured = false
	if err := b.applyConnectablePolicyLocked(context.Background()); err != nil || len(calls) != 0 {
		t.Fatalf("unconfigured policy touched the adapter: calls=%v err=%v", calls, err)
	}

	// A kernel/permission failure must surface instead of claiming the deny.
	b.incomingConfigured, b.incomingEnabled = true, false
	wantErr := errors.New("management unavailable")
	adapterSetConnectable = func(_ context.Context, _ string, _ bool) error { return wantErr }
	if err := b.applyConnectablePolicyLocked(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("connectable failure = %v, want the backend error", err)
	}
	adapterSetConnectable = func(_ context.Context, _ string, _ bool) error { return nil }
	adapterClearAcceptList = func(_ context.Context, _ string) error { return wantErr }
	if err := b.applyConnectablePolicyLocked(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("action-list clear failure = %v, want the backend error", err)
	}
}

func TestAdapterDisplayName(t *testing.T) {
	for _, tc := range []struct {
		props map[string]dbus.Variant
		want  string
	}{
		{map[string]dbus.Variant{"Alias": dbus.MakeVariant("Capsula"), "Name": dbus.MakeVariant("linux")}, "Capsula"},
		{map[string]dbus.Variant{"Alias": dbus.MakeVariant(""), "Name": dbus.MakeVariant("linux")}, "linux"},
		{map[string]dbus.Variant{}, "hci0"},
	} {
		if got := adapterDisplayName(tc.props, "hci0"); got != tc.want {
			t.Fatalf("adapterDisplayName(%v) = %q, want %q", tc.props, got, tc.want)
		}
	}
}

// TestPairingAgentGatesNewBondsOnDiscoverable pins the pairing-window
// contract: a new bond is accepted only while the adapter accepts incoming
// connections and is discoverable, while an already-paired source may always
// authorize its services.
func TestPairingAgentGatesNewBondsOnDiscoverable(t *testing.T) {
	const device = dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	b := &BlueZ{status: Status{Present: true}}
	agent := &pairingAgent{b: b}

	if err := agent.RequestConfirmation(device, 123456); err == nil || err.Name != "org.bluez.Error.Rejected" {
		t.Fatalf("pairing accepted while disabled: %v", err)
	}
	if err := agent.RequestAuthorization(device); err == nil {
		t.Fatal("authorization accepted while disabled")
	}
	if _, err := agent.RequestPinCode(device); err == nil {
		t.Fatal("PIN pairing accepted on a headless device")
	}
	if _, err := agent.RequestPasskey(device); err == nil {
		t.Fatal("passkey pairing accepted on a headless device")
	}

	// Paired reconnects alone do not open the pairing window.
	b.status.IncomingConnections = true
	if err := agent.RequestConfirmation(device, 123456); err == nil {
		t.Fatal("pairing accepted while hidden")
	}
	b.status.Discoverable = true
	if err := agent.RequestConfirmation(device, 123456); err != nil {
		t.Fatalf("pairing rejected while discoverable: %v", err)
	}
	if err := agent.RequestAuthorization(device); err != nil {
		t.Fatalf("authorization rejected while discoverable: %v", err)
	}
	if err := agent.AuthorizeService(device, "0000110b-0000-1000-8000-00805f9b34fb"); err != nil {
		t.Fatalf("service authorization of a bonded device failed: %v", err)
	}

	// Incoming off dominates discoverability even if a stale property claims it.
	b.status.IncomingConnections = false
	if err := agent.RequestConfirmation(device, 123456); err == nil {
		t.Fatal("pairing accepted while incoming connections were off")
	}

	b.status = Status{Present: false}
	if err := agent.RequestConfirmation(device, 123456); err == nil {
		t.Fatal("pairing accepted without an adapter")
	}
}

// Full scale is a baseline when discovered at attachment or restart, and
// again when BlueZ replaces a transport for the same source. Only subsequent
// changes on the observed transport are eligible to move the speaker master.
func TestTransportVolumeDistinguishesBaselineFromPeerChanges(t *testing.T) {
	b := &BlueZ{}
	const first, replacement = "/a2dp/first", "/a2dp/replacement"
	if !b.observeTransportVolumeLocked(first, true, 127) {
		t.Fatal("initial register did not wake the mirror")
	}
	initial := b.SourceVolume()
	if !initial.Available || initial.Baseline != initial.Revision || initial.Level != 127 {
		t.Fatalf("initial full-scale observation was not a baseline: %+v", initial)
	}
	if b.observeTransportVolumeLocked(first, true, 127) {
		t.Fatal("the same stale register became a source-side change")
	}
	if !b.observeTransportVolumeLocked(first, true, 30) {
		t.Fatal("the established source change did not wake consumers")
	}
	if got := b.SourceVolume(); got.Baseline != initial.Baseline || got.Revision <= initial.Revision || got.Level != 30 {
		t.Fatalf("source-side change not preserved: %+v", got)
	}
	if !b.observeTransportVolumeLocked(replacement, true, 127) {
		t.Fatal("replacement transport did not wake the mirror")
	}
	if got := b.SourceVolume(); got.Baseline == initial.Baseline || got.Baseline != got.Revision {
		t.Fatalf("replacement's first register treated as a source change: %+v", got)
	}
	b.observeTransportVolumeLocked(replacement, false, 0)
	if b.SourceVolume().Available || !b.observeTransportVolumeLocked(replacement, true, 127) {
		t.Fatal("a missing/reappearing property must start a new baseline")
	}
}

// TestMediaFromConnectedSourceWithoutPlayer pins the MediaState contract: a
// connected audio source is present even before BlueZ publishes a player or a
// transport, so pausing (which can remove the player object) does not make the
// source vanish from the framework and the UI. A non-audio device is not media.
func TestMediaFromConnectedSourceWithoutPlayer(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	source := func(uuids []string) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
		return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
			"/org/bluez/hci0": obj("org.bluez.Adapter1", map[string]dbus.Variant{
				"Powered": dbus.MakeVariant(true), "Pairable": dbus.MakeVariant(true),
			}),
			"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF": obj("org.bluez.Device1", map[string]dbus.Variant{
				"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Test phone"),
				"Paired": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
				"UUIDs": dbus.MakeVariant(uuids),
			}),
		}
	}
	state := mediaFrom(source([]string{
		"0000110a-0000-1000-8000-00805f9b34fb",
		"0000110c-0000-1000-8000-00805f9b34fb",
		"0000110e-0000-1000-8000-00805f9b34fb",
	}))
	if !state.Present || state.Playing {
		t.Fatalf("connected paused source = %+v", state)
	}
	if state.DeviceAddress != addr || state.DeviceName != "Test phone" {
		t.Fatalf("device identity = %q/%q", state.DeviceAddress, state.DeviceName)
	}
	if state.Detail == "" {
		t.Fatal("connected source without a player has no detail")
	}

	// A keyboard is connected but is not an audio source.
	keyboard := mediaFrom(source([]string{"00001124-0000-1000-8000-00805f9b34fb"}))
	if keyboard.Present {
		t.Fatalf("keyboard reported as media: %+v", keyboard)
	}
	// A source already reported through a player keeps its metadata path.
	withPlayer := playerObjects(true)
	if state := mediaFrom(withPlayer); !state.Present || state.Title != "Scarlet Fire" {
		t.Fatalf("player state = %+v", state)
	}
}

// TestFindPlayerIsDeterministicWithTwoPausedSources pins source switching: the
// object map has no order, and two connected paused sources must not make the
// framework flap between their device and metadata on every refresh. A player
// that is actually playing still wins.
func TestFindPlayerIsDeterministicWithTwoPausedSources(t *testing.T) {
	player := func(status, device string) map[string]map[string]dbus.Variant {
		return obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
			"Status": dbus.MakeVariant(status), "Device": dbus.MakeVariant(dbus.ObjectPath(device)),
		})
	}
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0/dev_AA/player0": player("paused", "/org/bluez/hci0/dev_AA"),
		"/org/bluez/hci0/dev_BB/player0": player("paused", "/org/bluez/hci0/dev_BB"),
	}
	want := dbus.ObjectPath("/org/bluez/hci0/dev_AA/player0")
	for i := range 50 {
		if got, _ := findPlayer(objs); got != want {
			t.Fatalf("attempt %d picked %q, want stable %q", i, got, want)
		}
	}

	objs["/org/bluez/hci0/dev_BB/player0"] = player("playing", "/org/bluez/hci0/dev_BB")
	if got, _ := findPlayer(objs); got != "/org/bluez/hci0/dev_BB/player0" {
		t.Fatalf("playing player not preferred: %q", got)
	}
}

// TestFindPlayerPathTargetsDisplayedSource pins command routing with two paused
// sources: a play command goes to the source the framework reports, not to a
// random map entry.
func TestFindPlayerPathTargetsDisplayedSource(t *testing.T) {
	player := func(status, device string) map[string]map[string]dbus.Variant {
		return obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
			"Status": dbus.MakeVariant(status), "Device": dbus.MakeVariant(dbus.ObjectPath(device)),
		})
	}
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		"/org/bluez/hci0/dev_AA": obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:01"), "Connected": dbus.MakeVariant(true),
		}),
		"/org/bluez/hci0/dev_BB": obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:02"), "Connected": dbus.MakeVariant(true),
		}),
		"/org/bluez/hci0/dev_AA/player0": player("paused", "/org/bluez/hci0/dev_AA"),
		"/org/bluez/hci0/dev_BB/player0": player("paused", "/org/bluez/hci0/dev_BB"),
	}
	if got := findPlayerPath(objs, "AA:BB:CC:DD:EE:02"); got != "/org/bluez/hci0/dev_BB/player0" {
		t.Fatalf("command went to %q, want the displayed source", got)
	}
	// A player that is playing on another device must not capture the command:
	// the framework shows one source and that source receives the transport
	// action, so a second connected device cannot answer the user's skip.
	objs["/org/bluez/hci0/dev_AA/player0"] = player("playing", "/org/bluez/hci0/dev_AA")
	if got := findPlayerPath(objs, "AA:BB:CC:DD:EE:02"); got != "/org/bluez/hci0/dev_BB/player0" {
		t.Fatalf("command crossed to another device: %q", got)
	}
	// Within the displayed device, its playing player still wins.
	objs["/org/bluez/hci0/dev_BB/player1"] = player("playing", "/org/bluez/hci0/dev_BB")
	if got := findPlayerPath(objs, "AA:BB:CC:DD:EE:02"); got != "/org/bluez/hci0/dev_BB/player1" {
		t.Fatalf("playing player of the displayed source not preferred: %q", got)
	}
	// A displayed source with no player is never replaced by another device's
	// player; the caller falls back to that source's MediaControl1.
	if got := findPlayerPath(objs, "AA:BB:CC:DD:EE:03"); got != "" {
		t.Fatalf("player of an unrelated device selected: %q", got)
	}
}

// TestMemoryUnpairPublishesDisconnect pins simulator parity with the real
// manager: unpairing a connected source disconnects it and publishes the same
// transition, so consumers do not keep a stale source.
func TestMemoryUnpairPublishesDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewMemory()
	events := m.Watch(ctx)
	m.SimulateConnect(Device{Address: "AA:BB", Name: "Phone"}, MediaState{Playing: true})
	if ev := <-events; ev.Kind != EventConnected {
		t.Fatalf("first event = %+v", ev)
	}
	if err := m.Unpair(ctx, "AA:BB"); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Kind != EventDisconnected || ev.DeviceAddress != "AA:BB" || ev.Media.Present {
			t.Fatalf("unpair event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("unpair published no disconnect")
	}
	if state, _ := m.Media(ctx); state.Present {
		t.Fatalf("media still present after unpair: %+v", state)
	}
	if m.SourceVolume().Available {
		t.Fatal("transport volume survived unpair")
	}
	if devices, _ := m.PairedDevices(ctx); len(devices) != 0 {
		t.Fatalf("device still paired: %+v", devices)
	}

	// Watching a closed manager ends immediately, like the BlueZ manager.
	m.Close()
	closed := m.Watch(ctx)
	select {
	case _, ok := <-closed:
		if ok {
			t.Fatal("closed manager delivered an event")
		}
	case <-time.After(time.Second):
		t.Fatal("watch on a closed manager did not close")
	}
}

// TestWatchCoalescesToResyncWhenConsumerFallsBehind pins the bounded overflow
// contract: a watcher that stops reading must never be left with a stale
// transition to act on. Once the queue overflows, the retained window is
// resync markers carrying the newest media snapshots, so the consumer
// reconciles from the manager instead of trusting the queue contents.
func TestWatchCoalescesToResyncWhenConsumerFallsBehind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewMemory()
	events := m.Watch(ctx)

	const flood = 40
	m.SimulateConnect(Device{Address: "AA:BB", Name: "Phone"}, MediaState{Present: true, Playing: true, Title: "first"})
	for i := range flood {
		m.SetMedia(MediaState{
			Present: true, Playing: true, DeviceAddress: "AA:BB",
			Title: fmt.Sprintf("track-%02d", i),
		})
	}
	m.SimulateDisconnect("AA:BB")

	// Drain what the queue retained without blocking; nothing else publishes.
	var got []Event
	for {
		select {
		case ev := <-events:
			got = append(got, ev)
			continue
		default:
		}
		break
	}

	if len(got) != watchEventBuffer {
		t.Fatalf("drained %d events, want the bounded window of %d", len(got), watchEventBuffer)
	}
	last := got[len(got)-1]
	if last.Kind != EventResync || last.DeviceAddress != "AA:BB" || last.Media.Present {
		t.Fatalf("queue tail does not describe the disconnect: %+v", last)
	}
	// Markers are the newest contiguous tail: revisions only grow, and no stale
	// connect/disconnect transition survived the overflow.
	newest := fmt.Sprintf("track-%02d", flood-1)
	found := false
	for i, ev := range got {
		if i > 0 && ev.Media.Revision <= got[i-1].Media.Revision {
			t.Fatalf("markers out of order at %d: %d then %d", i, got[i-1].Media.Revision, ev.Media.Revision)
		}
		if ev.Kind != EventResync {
			t.Fatalf("a stale transition survived the overflow: %+v", ev)
		}
		if ev.Media.Title == newest {
			found = true
		}
	}
	if !found {
		t.Fatalf("newest media state %q was not retained", newest)
	}
}

// controlSource builds the object shape the stock unit actually exposes: a
// connected device with the deprecated MediaControl1 interface and no
// MediaPlayer1 when the native sink owns the acquired transport.
func controlSource(addr, transportState string) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_" + strings.ReplaceAll(addr, ":", "_"))
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: {
			"org.bluez.Device1": map[string]dbus.Variant{
				"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
				"Connected": dbus.MakeVariant(true),
			},
			"org.bluez.MediaControl1": map[string]dbus.Variant{"Connected": dbus.MakeVariant(true)},
		},
	}
	if transportState != "" {
		objs[dev+"/sep1/fd0"] = map[string]map[string]dbus.Variant{
			"org.bluez.MediaTransport1": {
				"State":  dbus.MakeVariant(transportState),
				"Device": dbus.MakeVariant(dev),
			},
		}
	}
	return objs
}

func mediaTargetFor(t *testing.T, b *BlueZ, objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, device string, cmd Command) mediaTarget {
	t.Helper()
	target, ok := b.mediaTarget(objs, device, cmd)
	if !ok {
		t.Fatalf("no media target for %v device %q", cmd, device)
	}
	return target
}

// A source that exposes MediaControl1 but no MediaPlayer1 must still receive
// transport commands, and an ambiguous toggle direction must come from the
// source's public transport state: an active A2DP transport is playing (Pause),
// an idle transport is paused (Play).
func TestControlOnlySourceToggleUsesTransportState(t *testing.T) {
	const addr = "BC:D0:74:32:51:DC"
	b := &BlueZ{}
	active := controlSource(addr, "active")
	if target := mediaTargetFor(t, b, active, addr, CommandToggle); target.method != "Pause" || target.iface != "org.bluez.MediaControl1" {
		t.Fatalf("active transport toggle = %+v, want MediaControl1.Pause", target)
	}
	if target := mediaTargetFor(t, b, active, addr, CommandNext); target.method != "Next" {
		t.Fatalf("next = %+v", target)
	}
	if target := mediaTargetFor(t, b, active, addr, CommandPrevious); target.method != "Previous" {
		t.Fatalf("previous = %+v", target)
	}
	idle := controlSource(addr, "idle")
	if target := mediaTargetFor(t, b, idle, addr, CommandToggle); target.method != "Play" {
		t.Fatalf("idle transport toggle = %+v, want Play", target)
	}
}

// When BlueZ publishes neither a player status nor a transport, the sink's own
// receipt evidence decides the toggle. It is read-only and must be asked for the
// same device.
func TestControlOnlySourceToggleUsesSinkReceiptEvidence(t *testing.T) {
	const addr = "BC:D0:74:32:51:DC"
	var asked []string
	b := &BlueZ{}
	b.SetAudioStreamProbe(func(a string) bool {
		asked = append(asked, a)
		return strings.EqualFold(a, addr)
	})
	if target := mediaTargetFor(t, b, controlSource(addr, ""), addr, CommandToggle); target.method != "Pause" {
		t.Fatalf("receiving source toggle = %+v, want Pause", target)
	}
	b.SetAudioStreamProbe(func(a string) bool {
		asked = append(asked, a)
		return !strings.EqualFold(a, addr)
	})
	if target := mediaTargetFor(t, b, controlSource(addr, ""), addr, CommandToggle); target.method != "Play" {
		t.Fatalf("silent source toggle = %+v, want Play", target)
	}
	for _, got := range asked {
		if !strings.EqualFold(got, addr) {
			t.Fatalf("probe asked for %q, want the displayed device", got)
		}
	}
}

// While this daemon does not own the source's transport, the peer's published
// MediaPlayer1.Status is the strongest evidence available, so the receipt probe
// must not turn a paused player into Pause or a playing player into Play.
func TestPlayerStatusDecidesWithoutOwnedTransport(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	b := &BlueZ{}
	b.SetAudioStreamProbe(func(string) bool { return true })
	objs := playerObjects(false) // Status=paused
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Play" || target.evidence != EvidenceStatus {
		t.Fatalf("paused player toggle = %+v, want Play from status", target)
	}
	objs = playerObjects(true) // Status=playing
	b.SetAudioStreamProbe(func(string) bool { return false })
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceStatus {
		t.Fatalf("playing player toggle = %+v, want Pause from status", target)
	}
}

// Once this daemon owns the acquired transport, its own packet receipts are
// authoritative: a source that pushed Status:"playing" and then stopped sending
// audio - exactly the state after our own Pause - is paused, and a source that
// is sending audio is playing even if its cached status says otherwise.
func TestOwnedTransportReceiptsOutrankStaleStatus(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	transport := dev + "/sep1/fd0"
	objs := playerObjects(true) // stale Status:"playing"
	objs[transport] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dev),
	})
	b := &BlueZ{}
	b.transport = transport
	b.SetAudioStreamProbe(func(string) bool { return false })
	target := mediaTargetFor(t, b, objs, addr, CommandToggle)
	if target.method != "Play" || target.evidence != EvidenceReceipt {
		t.Fatalf("owned silent source toggle = %+v, want Play from receipt evidence", target)
	}

	// The same stale source, now sending audio, must receive Pause.
	objs[dev+"/player0"] = obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
		"Status": dbus.MakeVariant("paused"), "Device": dbus.MakeVariant(dev),
	})
	b.SetAudioStreamProbe(func(string) bool { return true })
	target = mediaTargetFor(t, b, objs, addr, CommandToggle)
	if target.method != "Pause" || target.evidence != EvidenceReceipt {
		t.Fatalf("owned playing source toggle = %+v, want Pause from receipt evidence", target)
	}

	// A transport that belongs to another device must not answer for this one:
	// the peer status decides again.
	other := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_00")
	objs[other+"/sep1/fd0"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(other),
	})
	b.transport = other + "/sep1/fd0"
	b.SetAudioStreamProbe(func(string) bool { return false })
	if target = mediaTargetFor(t, b, objs, addr, CommandToggle); target.evidence != EvidenceStatus {
		t.Fatalf("another device's transport answered for %s: %+v", addr, target)
	}
}

// A toggle that follows a direction this daemon commanded inside the peer's
// notification latency must invert that command instead of trusting the status
// cache the peer has not updated yet. This is the "pause works, play does not"
// asymmetry: the second tap used to resolve to Pause again.
func TestToggleInvertsRecentCommandOverStaleStatus(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{}
	b.now = func() time.Time { return now }
	objs := playerObjects(true) // Status:"playing" and it stays stale after our Pause

	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceStatus {
		t.Fatalf("first toggle = %+v, want Pause from status", target)
	}
	b.rememberCommand(addr, "Pause")
	now = now.Add(300 * time.Millisecond)
	target := mediaTargetFor(t, b, objs, addr, CommandToggle)
	if target.method != "Play" || target.evidence != EvidenceMemory {
		t.Fatalf("toggle after our Pause = %+v, want Play from memory", target)
	}
	// The inverse holds too: after our Play the next toggle pauses.
	b.rememberCommand(addr, "Play")
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceMemory {
		t.Fatalf("toggle after our Play = %+v, want Pause from memory", target)
	}
	// Explicit commands are unaffected by the memory.
	if target := mediaTargetFor(t, b, objs, addr, CommandPlay); target.method != "Play" || target.evidence != "" {
		t.Fatalf("explicit play = %+v, want MediaPlayer1.Play without direction evidence", target)
	}
	if target := mediaTargetFor(t, b, objs, addr, CommandNext); target.method != "Next" {
		t.Fatalf("next = %+v", target)
	}
	// Past the window the peer's status is trusted again: this documents the
	// residual risk, which only a prompt peer notification can settle.
	now = now.Add(commandMemoryWindow + time.Second)
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceStatus {
		t.Fatalf("toggle after the memory window = %+v, want Pause from status", target)
	}
}

// The direction memory is per device, ignores skips, expires, and stays bounded.
func TestCommandMemoryIsPerDeviceAndBounded(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{}
	b.now = func() time.Time { return now }

	b.rememberCommand("AA:BB:CC:DD:EE:01", "Pause")
	if _, ok := b.rememberedCommand("AA:BB:CC:DD:EE:02"); ok {
		t.Fatal("a command for one source answered for another")
	}
	if method, ok := b.rememberedCommand("aa:bb:cc:dd:ee:01"); !ok || method != "Pause" {
		t.Fatalf("remembered %q ok=%v, want Pause for the same address", method, ok)
	}
	b.rememberCommand("AA:BB:CC:DD:EE:03", "Next")
	if _, ok := b.rememberedCommand("AA:BB:CC:DD:EE:03"); ok {
		t.Fatal("a skip was remembered as a playback direction")
	}
	now = now.Add(commandMemoryWindow + time.Millisecond)
	if _, ok := b.rememberedCommand("AA:BB:CC:DD:EE:01"); ok {
		t.Fatal("an expired direction stayed authoritative")
	}
	for i := range commandMemoryDevices * 2 {
		b.rememberCommand(fmt.Sprintf("AA:BB:CC:DD:EE:%02X", i), "Play")
	}
	b.cmdMu.Lock()
	size := len(b.cmdMemory)
	b.cmdMu.Unlock()
	if size > commandMemoryDevices {
		t.Fatalf("direction memory holds %d devices, want at most %d", size, commandMemoryDevices)
	}
}

// A player with no Status property (macOS leaves it out at rest) must not be
// assumed paused: the sink receipt evidence decides.
func TestPlayerWithoutStatusUsesSinkEvidence(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:FF"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("MacBook"),
			"Connected": dbus.MakeVariant(true),
		}),
		dev + "/player0": obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
			"Device": dbus.MakeVariant(dev), "Position": dbus.MakeVariant(uint32(1200)),
		}),
	}
	b := &BlueZ{}
	b.SetAudioStreamProbe(func(string) bool { return true })
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Pause" || target.iface != "org.bluez.MediaPlayer1" {
		t.Fatalf("stat-less playing player toggle = %+v, want MediaPlayer1.Pause", target)
	}
	b.SetAudioStreamProbe(func(string) bool { return false })
	if target := mediaTargetFor(t, b, objs, addr, CommandToggle); target.method != "Play" {
		t.Fatalf("stat-less silent player toggle = %+v, want Play", target)
	}
}

// Two connected sources must not capture each other's commands. The displayed
// source is the only target; MediaControl1 is scoped the same way.
func TestMediaTargetNeverCrossesDevices(t *testing.T) {
	const shown, other = "AA:BB:CC:DD:EE:01", "AA:BB:CC:DD:EE:02"
	shownObjs := controlSource(shown, "idle")
	otherDev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02")
	for path, ifaces := range controlSource(other, "") {
		shownObjs[path] = ifaces
	}
	shownObjs[otherDev+"/player0"] = obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
		"Status": dbus.MakeVariant("playing"), "Device": dbus.MakeVariant(otherDev),
	})
	b := &BlueZ{}
	target := mediaTargetFor(t, b, shownObjs, shown, CommandNext)
	shownDev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	if target.path != shownDev || target.iface != "org.bluez.MediaControl1" {
		t.Fatalf("command crossed devices: %+v", target)
	}

	// A displayed source with neither player nor connected control reports
	// unsupported instead of silently commanding another device.
	only := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{}
	for path, ifaces := range controlSource(other, "") {
		only[path] = ifaces
	}
	if target, ok := b.mediaTarget(only, shown, CommandNext); ok {
		t.Fatalf("unsupported command targeted another device: %+v", target)
	}
}

// MediaControl1 is exported on the device object; the advertised source must be
// that object's device, not whichever connected device a map iteration finds.
func TestMediaFromControlUsesControlObjectDevice(t *testing.T) {
	objs := controlSource("AA:BB:CC:DD:EE:01", "")
	second := controlSource("AA:BB:CC:DD:EE:02", "")
	for path, ifaces := range second {
		objs[path] = ifaces
	}
	for i := 0; i < 50; i++ {
		state := mediaFrom(objs)
		if state.DeviceAddress != "AA:BB:CC:DD:EE:01" {
			t.Fatalf("attempt %d advertised %q, want the deterministic first source", i, state.DeviceAddress)
		}
		path, _ := findControlPath(objs, "AA:BB:CC:DD:EE:02")
		if want := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02"); path != want {
			t.Fatalf("attempt %d control path = %q, want %q", i, path, want)
		}
	}
}

// The session assertion is what separates "ConnectProfile replied" from "the
// source actually has an A2DP transport".
func TestAudioLinkAssertsA2DPTransport(t *testing.T) {
	addr := "AA:BB:CC:DD:EE:01"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
			"Connected": dbus.MakeVariant(true),
			"UUIDs": dbus.MakeVariant([]string{
				"0000110a-0000-1000-8000-00805f9b34fb", // Audio Source
				"0000110e-0000-1000-8000-00805f9b34fb", // AVRCP Controller
				"0000111e-0000-1000-8000-00805f9b34fb", // Handsfree
			}),
		}),
	}
	objs[dev]["org.bluez.MediaControl1"] = map[string]dbus.Variant{"Connected": dbus.MakeVariant(true)}
	link := audioLinkFrom(objs, addr)
	if !link.Connected || !link.AudioSource {
		t.Fatalf("link = %+v, want a connected audio source", link)
	}
	if link.A2DP() {
		t.Fatalf("a link without a transport reported A2DP: %+v", link)
	}
	if link.Detail() != "audio link is not A2DP" {
		t.Fatalf("detail = %q, want the bounded non-A2DP sentence", link.Detail())
	}
	// BlueZ reports MediaControl1.Connected from the moment an AVCTP connect
	// starts, so on its own it is not an AVRCP channel that is up.
	if got := strings.Join(link.ProfilesUp(), ","); got != "avrcp-unconfirmed" {
		t.Fatalf("profiles up = %q, want the unconfirmed AVRCP control only", got)
	}
	if got := strings.Join(link.Advertised, ","); got != "a2dp-source,avrcp-controller,handsfree" {
		t.Fatalf("advertised = %q", got)
	}
	if !strings.Contains(link.String(), "a2dp=none") {
		t.Fatalf("diagnostic = %q, want a2dp=none", link.String())
	}

	// A transport carrying our UUID and the SBC codec is the assertion.
	objs[dev+"/sep2/fd1"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("pending"), "Device": dbus.MakeVariant(dev),
	})
	link = audioLinkFrom(objs, addr)
	if !link.A2DP() || link.A2DPState != "pending" || link.Detail() != "" {
		t.Fatalf("link with an SBC transport = %+v", link)
	}
	if got := strings.Join(link.ProfilesUp(), ","); got != "a2dp,avrcp-unconfirmed" {
		t.Fatalf("profiles up = %q, want a2dp and the unconfirmed AVRCP control", got)
	}
	// The source's MediaPlayer1 exists only once the AVCTP channel is connected.
	objs[dev+"/player0"] = obj("org.bluez.MediaPlayer1", map[string]dbus.Variant{
		"Device": dbus.MakeVariant(dev),
	})
	if got := strings.Join(audioLinkFrom(objs, addr).ProfilesUp(), ","); got != "a2dp,avrcp" {
		t.Fatalf("profiles up = %q, want a2dp and avrcp", got)
	}
	delete(objs, dev+"/player0")

	// Another codec on the A2DP sink UUID is a different transport.
	delete(objs, dev+"/sep2/fd1")
	objs[dev+"/sep3/fd2"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(2)),
		"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dev),
	})
	if link = audioLinkFrom(objs, addr); link.A2DP() {
		t.Fatalf("a non-SBC transport reported A2DP: %+v", link)
	}

	// A connected peripheral that advertises no audio service is not judged.
	pad := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02")
	objs[pad] = obj("org.bluez.Device1", map[string]dbus.Variant{
		"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:02"), "Alias": dbus.MakeVariant("Pad"),
		"Connected": dbus.MakeVariant(true),
		"UUIDs":     dbus.MakeVariant([]string{"00001124-0000-1000-8000-00805f9b34fb"}),
	})
	peripheral := audioLinkFrom(objs, "AA:BB:CC:DD:EE:02")
	if peripheral.Detail() != "" || !peripheral.Connected {
		t.Fatalf("peripheral link = %+v, want no audio verdict", peripheral)
	}
	if got := strings.Join(peripheral.ProfilesUp(), ","); got != "acl-only" {
		t.Fatalf("peripheral profiles up = %q", got)
	}
}

// The transport acquired by this sink is the first volume target, and a target
// without the Volume property reports "no absolute volume" rather than "no
// transport" - that distinction is the whole defect.
func TestVolumeTargetPrefersAcquiredTransport(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:01"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	acquired := dev + "/sep1/fd0"
	second := dev + "/sep1/fd1"
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
			"Connected": dbus.MakeVariant(true),
		}),
		acquired: obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
			"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
			"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dev),
			"Volume": dbus.MakeVariant(uint16(64)),
		}),
		second: obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
			"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
			"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dev),
			"Volume": dbus.MakeVariant(uint16(100)),
		}),
	}
	b := &BlueZ{}
	b.transport = acquired
	path, props, hasVolume := b.volumeTarget(objs, addr)
	if path != acquired || !hasVolume || transportVolumeValue(props) != 64 {
		t.Fatalf("target = %q hasVolume=%v volume=%d, want the acquired transport with 64",
			path, hasVolume, transportVolumeValue(props))
	}

	// BlueZ has not created Volume yet: the acquired transport is still the
	// target, so the caller can tell "no absolute volume" from "no transport".
	delete(objs[acquired]["org.bluez.MediaTransport1"], "Volume")
	path, _, hasVolume = b.volumeTarget(objs, addr)
	if path != acquired || hasVolume {
		t.Fatalf("target = %q hasVolume=%v, want the acquired transport without Volume", path, hasVolume)
	}

	// An acquired transport of another source must not be used.
	other := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_09")
	objs[other] = obj("org.bluez.Device1", map[string]dbus.Variant{
		"Address": dbus.MakeVariant("AA:BB:CC:DD:EE:09"), "Connected": dbus.MakeVariant(true),
	})
	foreign := other + "/sep1/fd0"
	objs[foreign] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"Device": dbus.MakeVariant(other), "State": dbus.MakeVariant("active"),
		"Volume": dbus.MakeVariant(uint16(10)),
	})
	b.transport = foreign
	if path, _, hasVolume = b.volumeTarget(objs, addr); path != second || !hasVolume {
		t.Fatalf("target = %q hasVolume=%v, want the displayed source's volume transport", path, hasVolume)
	}

	// No transport at all is not an absolute-volume verdict.
	if path, _, _ = b.volumeTarget(objs, "AA:BB:CC:DD:EE:77"); path != "" {
		t.Fatalf("unknown device resolved transport %q", path)
	}
}

// A source without absolute volume is reported once per session, is visible in
// the media detail, and its requested level is remembered for the re-assert.
func TestAbsoluteVolumeAbsenceIsReportedOncePerSession(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:01"
	events := make(chan Event, 8)
	now := time.Unix(1000, 0)
	b := &BlueZ{
		subs: map[int]chan Event{1: events},
		now:  func() time.Time { return now },
		// The event carries the manager's displayed snapshot so a watcher that
		// only sees it cannot mistake the source for absence.
		media: MediaState{Present: true, Playing: true, DeviceAddress: addr, DeviceName: "Phone"},
	}

	// The first refusal inside the grace window is "not reported yet": the peer
	// may still create the property.
	if b.noteAbsoluteVolumeMissing(addr) {
		t.Fatal("a first refusal was reported as a verdict")
	}
	if len(events) != 0 {
		t.Fatalf("published %d events inside the grace window, want 0", len(events))
	}
	b.mu.Lock()
	notYet := b.volumeAbsentDetailLocked(addr, false)
	b.mu.Unlock()
	if notYet != "the source has not reported AVRCP absolute volume yet" {
		t.Fatalf("detail inside the grace window = %q", notYet)
	}

	// One second later it is still not a verdict.
	now = now.Add(volumeGraceWindow / 3)
	if b.noteAbsoluteVolumeMissing(addr) {
		t.Fatal("the grace window did not absorb a second early refusal")
	}
	// Past the window the source is diagnosed, once.
	now = now.Add(volumeGraceWindow)
	if !b.noteAbsoluteVolumeMissing(addr) {
		t.Fatal("a refusal past the grace window was not diagnosed")
	}
	if !b.noteAbsoluteVolumeMissing(addr) {
		t.Fatal("a later refusal lost the diagnosis")
	}
	if len(events) != 1 {
		t.Fatalf("published %d events for one session, want 1", len(events))
	}
	ev := <-events
	if ev.Kind != EventVolumeUnavailable || ev.DeviceAddress != addr {
		t.Fatalf("event = %+v, want EventVolumeUnavailable for %s", ev, addr)
	}
	if !strings.Contains(ev.Detail, addr) {
		t.Fatalf("detail = %q, want the source address", ev.Detail)
	}
	if !ev.Media.Present || ev.Media.DeviceAddress != addr {
		t.Fatalf("event media = %+v, want the displayed source's snapshot", ev.Media)
	}

	b.mu.Lock()
	detail := b.volumeAbsentDetailLocked(addr, false)
	cleared := b.volumeAbsentDetailLocked(addr, true)
	b.mu.Unlock()
	if detail != "the source does not expose AVRCP absolute volume" {
		t.Fatalf("detail = %q", detail)
	}
	if cleared != "" {
		t.Fatalf("detail = %q while the property exists", cleared)
	}

	// A second source is its own session, with its own grace window.
	if b.noteAbsoluteVolumeMissing("AA:BB:CC:DD:EE:02") {
		t.Fatal("a second source inherited the first one's verdict")
	}
	if len(events) != 0 {
		t.Fatalf("a second source published before its own grace window")
	}
}

// TestValidateAdapterName pins the single name rule shared by the manager and
// the Web UI: trimmed, 1..248 UTF-8 bytes, no control characters.
func TestValidateAdapterName(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{name: "plain", input: "Living Room", want: "Living Room", ok: true},
		{name: "trimmed", input: "  Living Room  ", want: "Living Room", ok: true},
		{name: "unicode", input: "Кухня", want: "Кухня", ok: true},
		{name: "248 bytes", input: strings.Repeat("a", 248), want: strings.Repeat("a", 248), ok: true},
		{name: "249 bytes", input: strings.Repeat("a", 249)},
		{name: "248 utf-8 bytes", input: strings.Repeat("ж", 124), want: strings.Repeat("ж", 124), ok: true},
		{name: "250 utf-8 bytes", input: strings.Repeat("ж", 125)},
		{name: "empty", input: ""},
		{name: "whitespace only", input: " \t\n "},
		{name: "nul", input: "bad\x00name"},
		{name: "newline", input: "line\nbreak"},
		{name: "escape", input: "bell\x1b"},
		{name: "delete", input: "del\u007f"},
		{name: "invalid utf-8", input: "bad\xffname"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateAdapterName(tc.input)
			if tc.ok {
				if err != nil {
					t.Fatalf("ValidateAdapterName(%q) = %v", tc.input, err)
				}
				if got != tc.want {
					t.Fatalf("ValidateAdapterName(%q) = %q, want %q", tc.input, got, tc.want)
				}
				return
			}
			if !errors.Is(err, ErrInvalidName) {
				t.Fatalf("ValidateAdapterName(%q) error = %v, want ErrInvalidName", tc.input, err)
			}
			if got != "" {
				t.Fatalf("rejected name returned %q", got)
			}
		})
	}
}

// TestMemorySetAdapterName pins the simulator side: the trimmed name becomes
// the advertised status, the revision advances and a watcher is told the
// adapter changed; a refused name leaves the state untouched.
func TestMemorySetAdapterName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewMemory()
	events := m.Watch(ctx)

	m.mu.Lock()
	before := m.revision
	m.mu.Unlock()

	if err := m.SetAdapterName(ctx, "  Kitchen Speaker  "); err != nil {
		t.Fatal(err)
	}
	status, err := m.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Name != "Kitchen Speaker" {
		t.Fatalf("status name = %q, want the trimmed name", status.Name)
	}
	m.mu.Lock()
	after := m.revision
	m.mu.Unlock()
	if after <= before {
		t.Fatalf("revision did not advance: %d -> %d", before, after)
	}
	select {
	case ev := <-events:
		if ev.Kind != EventAdapter {
			t.Fatalf("rename event = %+v, want EventAdapter", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("rename published no event")
	}

	for _, bad := range []string{"", "   ", "bad\x00name", strings.Repeat("a", 249)} {
		if err := m.SetAdapterName(ctx, bad); !errors.Is(err, ErrInvalidName) {
			t.Fatalf("SetAdapterName(%q) error = %v, want ErrInvalidName", bad, err)
		}
	}
	status, _ = m.Status(ctx)
	if status.Name != "Kitchen Speaker" {
		t.Fatalf("a refused name changed the adapter: %q", status.Name)
	}
	select {
	case ev := <-events:
		t.Fatalf("a refused name published %+v", ev)
	default:
	}
}

// profileCalls records the ConnectProfile UUIDs connectAudioProfiles issued and
// answers each from a script, so the BlueZ request order is pinned without a bus.
type profileCalls struct {
	uuids   []string
	answers map[string][]error
	block   map[string]bool
}

func (p *profileCalls) connect(ctx context.Context, uuid string) error {
	p.uuids = append(p.uuids, uuid)
	if p.block[uuid] {
		<-ctx.Done()
		return ctx.Err()
	}
	queue := p.answers[uuid]
	if len(queue) == 0 {
		return nil
	}
	p.answers[uuid] = queue[1:]
	return queue[0]
}

func busyError() error {
	return dbus.Error{Name: "org.bluez.Error.InProgress", Body: []any{"br-connection-busy"}}
}

// The field sequence: AVRCP and A2DP were requested concurrently, AVRCP won
// BlueZ's single per-device connect, A2DP was refused "br-connection-busy" and
// that refusal read as success, so A2DP was never requested at all. A2DP is now
// requested first and alone; a busy device ends the request instead of being
// mistaken for a connected profile, and nothing is retried behind it.
func TestConnectAudioProfilesRequestsA2DPFirstAndStopsWhenBusy(t *testing.T) {
	calls := &profileCalls{answers: map[string][]error{a2dpSourceProfile: {busyError()}}}
	err := connectAudioProfiles(context.Background(), calls.connect)
	if !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("err = %v, want ErrProfileBusy", err)
	}
	if got := strings.Join(calls.uuids, ","); got != a2dpSourceProfile {
		t.Fatalf("requests = %s, want one A2DP request and no AVRCP behind a busy device", got)
	}

	// AVRCP follows only once A2DP is up, so AVDTP holds the link if the peer
	// refuses AVRCP; its own busy answer is reported, not retried.
	calls = &profileCalls{answers: map[string][]error{avrcpProfile: {busyError()}}}
	err = connectAudioProfiles(context.Background(), calls.connect)
	if !errors.Is(err, ErrProfileBusy) || !strings.Contains(err.Error(), "avrcp") {
		t.Fatalf("err = %v, want AVRCP's busy answer", err)
	}
	if got := strings.Join(calls.uuids, ","); got != a2dpSourceProfile+","+avrcpProfile {
		t.Fatalf("requests = %s, want A2DP then AVRCP", got)
	}

	// BlueZ's generic busy text contains "already"; it is still busy, not a
	// connected profile.
	calls = &profileCalls{answers: map[string][]error{a2dpSourceProfile: {
		dbus.Error{Name: "org.bluez.Error.InProgress", Body: []any{"Operation already in progress"}},
	}}}
	if err := connectAudioProfiles(context.Background(), calls.connect); !errors.Is(err, ErrProfileBusy) {
		t.Fatalf("err = %v, want the generic in-progress text treated as busy", err)
	}
}

func TestConnectAudioProfilesRetriesOnlyARealRefusal(t *testing.T) {
	// An already-connected profile is success.
	calls := &profileCalls{answers: map[string][]error{
		a2dpSourceProfile: {dbus.Error{Name: "org.bluez.Error.AlreadyConnected", Body: []any{"Already Connected"}}},
	}}
	if err := connectAudioProfiles(context.Background(), calls.connect); err != nil {
		t.Fatalf("already connected: %v", err)
	}

	// A real refusal (the remote handler not ready right after a bond) is
	// retried once.
	calls = &profileCalls{answers: map[string][]error{
		a2dpSourceProfile: {dbus.Error{Name: "org.bluez.Error.Failed", Body: []any{"Protocol not available"}}},
	}}
	if err := connectAudioProfiles(context.Background(), calls.connect); err != nil {
		t.Fatalf("retried refusal: %v", err)
	}
	if got := strings.Join(calls.uuids, ","); got != a2dpSourceProfile+","+a2dpSourceProfile+","+avrcpProfile {
		t.Fatalf("requests = %s, want one retry of A2DP then AVRCP", got)
	}

	// A request that outlived its deadline is not repeated: bluetoothd still
	// owns that connect, so a repeat could only be refused as busy.
	calls = &profileCalls{block: map[string]bool{a2dpSourceProfile: true}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := connectAudioProfiles(ctx, calls.connect); err == nil {
		t.Fatal("a timed-out request reported success")
	}
	if got := strings.Join(calls.uuids, ","); got != a2dpSourceProfile {
		t.Fatalf("requests = %s, want the timed-out request issued once", got)
	}
}

// A profile request's busy refusal is marked for the caller; godbus's Error()
// is only BlueZ's text, which does not say "in progress".
func TestProfileRequestErrorMarksBusy(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:01"
	busy := profileRequestError("AVRCP", addr, busyError())
	if !errors.Is(busy, ErrProfileBusy) || !strings.Contains(busy.Error(), "br-connection-busy") ||
		!strings.Contains(busy.Error(), "AVRCP") {
		t.Fatalf("busy = %v, want ErrProfileBusy carrying the profile and BlueZ's text", busy)
	}
	failed := profileRequestError("A2DP source", addr, dbus.Error{Name: "org.bluez.Error.Failed", Body: []any{"Connection refused"}})
	if failed == nil || errors.Is(failed, ErrProfileBusy) {
		t.Fatalf("failed = %v, want a plain failure", failed)
	}
	if profileRequestError("A2DP source", addr, nil) != nil {
		t.Fatal("a successful request reported an error")
	}
}

// Unresolved SDP is not a non-audio verdict: until ServicesResolved flips,
// an empty UUID list means "not read yet", and a session verdict must keep
// observing instead of declaring the peer an ACL-only link.
func TestAudioLinkTreatsPendingServicesAsUnresolved(t *testing.T) {
	addr := "AA:BB:CC:DD:EE:01"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
			"Connected": dbus.MakeVariant(true), "ServicesResolved": dbus.MakeVariant(false),
		}),
	}
	link := audioLinkFrom(objs, addr)
	if !link.Connected || !link.ServicesPending || link.AudioSource {
		t.Fatalf("pending link = %+v, want connected with unresolved services", link)
	}
	if link.Detail() != "" {
		t.Fatalf("pending detail = %q, want no non-A2DP verdict yet", link.Detail())
	}
	if got := strings.Join(link.ProfilesUp(), ","); got != "services-unresolved" {
		t.Fatalf("pending profiles = %q, want services-unresolved", got)
	}
	if !strings.Contains(link.String(), "services-unresolved") {
		t.Fatalf("pending diagnostic = %q", link.String())
	}

	// SDP completion turns it into an audio source, and an idle transport is
	// enough to assert A2DP.
	objs[dev] = obj("org.bluez.Device1", map[string]dbus.Variant{
		"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
		"Connected": dbus.MakeVariant(true), "ServicesResolved": dbus.MakeVariant(true),
		"UUIDs": dbus.MakeVariant([]string{"0000110a-0000-1000-8000-00805f9b34fb"}),
	})
	objs[dev+"/sep1/fd0"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("idle"), "Device": dbus.MakeVariant(dev),
	})
	link = audioLinkFrom(objs, addr)
	if link.ServicesPending || !link.AudioSource || link.A2DPState != "idle" || link.Detail() != "" {
		t.Fatalf("resolved idle link = %+v, want audio source with an idle A2DP transport", link)
	}
}

// Refresh must publish a link wake-up when SDP resolves or an idle transport
// appears even though the projected media state is unchanged. Without it a
// session verdict sees neither and waits out its deadline.
func TestLinkSignaturesDetectSDPAndIdleTransportWithoutMediaChange(t *testing.T) {
	addr := "AA:BB:CC:DD:EE:01"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	props := map[string]dbus.Variant{
		"Address": dbus.MakeVariant(addr), "Alias": dbus.MakeVariant("Phone"),
		"Connected": dbus.MakeVariant(true), "ServicesResolved": dbus.MakeVariant(false),
	}
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{dev: obj("org.bluez.Device1", props)}
	before := connectedLinkSignatures(objs)

	if got := changedLinkSignatures(before, before); len(got) != 0 {
		t.Fatalf("unchanged tree reported link changes %v", got)
	}

	props["ServicesResolved"] = dbus.MakeVariant(true)
	props["UUIDs"] = dbus.MakeVariant([]string{"0000110a-0000-1000-8000-00805f9b34fb"})
	resolved := connectedLinkSignatures(objs)
	if got := changedLinkSignatures(before, resolved); len(got) != 1 || got[0] != addr {
		t.Fatalf("SDP completion changes = %v, want [%s]", got, addr)
	}

	objs[dev+"/sep1/fd0"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("idle"), "Device": dbus.MakeVariant(dev),
	})
	withIdle := connectedLinkSignatures(objs)
	if got := changedLinkSignatures(resolved, withIdle); len(got) != 1 || got[0] != addr {
		t.Fatalf("idle transport changes = %v, want [%s]", got, addr)
	}
	if got := changedLinkSignatures(withIdle, withIdle); len(got) != 0 {
		t.Fatalf("stable idle tree reported changes %v", got)
	}

	// A disconnected device is not a link transition; its disconnect event
	// owns that lifecycle.
	props["Connected"] = dbus.MakeVariant(false)
	if got := connectedLinkSignatures(objs); len(got) != 0 {
		t.Fatalf("disconnected device appeared in link signatures: %v", got)
	}
}

// A profile request is validated against the same fresh tree it will use: a
// source that disconnected since the verdict must not be targeted, and AVRCP
// is only requested while that peer still has an A2DP transport to hold the
// link if the AVCTP connect is refused.
func TestProfileRequestTargetRejectsStaleTargets(t *testing.T) {
	const addr = "AA:BB:CC:DD:EE:01"
	const other = "AA:BB:CC:DD:EE:02"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	otherDev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02")
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		dev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(addr), "Connected": dbus.MakeVariant(true),
			"UUIDs": dbus.MakeVariant([]string{"0000110a-0000-1000-8000-00805f9b34fb"}),
		}),
		otherDev: obj("org.bluez.Device1", map[string]dbus.Variant{
			"Address": dbus.MakeVariant(other), "Connected": dbus.MakeVariant(true),
		}),
	}
	// Another device's transport does not authorize this peer's AVRCP.
	objs[otherDev+"/sep1/fd0"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("idle"), "Device": dbus.MakeVariant(otherDev),
	})
	if _, err := profileRequestTarget(objs, addr, a2dpSourceProfile); err != nil {
		t.Fatalf("A2DP target for a connected source: %v", err)
	}
	if _, err := profileRequestTarget(objs, addr, avrcpProfile); !errors.Is(err, ErrNoTransport) {
		t.Fatalf("AVRCP target without this peer's A2DP = %v, want ErrNoTransport", err)
	}
	objs[dev+"/sep1/fd0"] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("idle"), "Device": dbus.MakeVariant(dev),
	})
	if path, err := profileRequestTarget(objs, addr, avrcpProfile); err != nil || path != dev {
		t.Fatalf("AVRCP target = %q, %v; want %q", path, err, dev)
	}

	// A source that disconnected after the verdict is not a request target.
	objs[dev] = obj("org.bluez.Device1", map[string]dbus.Variant{
		"Address": dbus.MakeVariant(addr), "Connected": dbus.MakeVariant(false),
	})
	for _, uuid := range []string{a2dpSourceProfile, avrcpProfile} {
		if _, err := profileRequestTarget(objs, addr, uuid); !errors.Is(err, ErrNoSource) {
			t.Fatalf("target for a disconnected source (%s) = %v, want ErrNoSource", uuid, err)
		}
	}
}

// Only an observed unresolved -> resolved transition is a discovery
// completion. A first sight of an already-resolved peer is not, and resolved
// -> resolved or disconnected peers produce no re-entry signal.
func TestServicesJustResolvedMarksOnlyDiscoveredTransition(t *testing.T) {
	addr := "AA:BB:CC:DD:EE:01"
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	props := map[string]dbus.Variant{
		"Address": dbus.MakeVariant(addr), "Connected": dbus.MakeVariant(true),
		"ServicesResolved": dbus.MakeVariant(false),
	}
	objs := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{dev: obj("org.bluez.Device1", props)}
	pending := connectedServicesResolved(objs)
	if resolved, ok := pending[addr]; !ok || resolved {
		t.Fatalf("pending services = %v, %v; want a known false", resolved, ok)
	}
	if servicesJustResolved(nil, pending, addr) {
		t.Fatal("a first observed unresolved peer was reported as discovery completion")
	}

	props["ServicesResolved"] = dbus.MakeVariant(true)
	resolved := connectedServicesResolved(objs)
	if !servicesJustResolved(pending, resolved, addr) {
		t.Fatal("unresolved -> resolved was not reported as discovery completion")
	}
	if servicesJustResolved(resolved, resolved, addr) {
		t.Fatal("resolved -> resolved was reported as discovery completion")
	}
	// Absence of the property is unknown, never a completion.
	delete(props, "ServicesResolved")
	if servicesJustResolved(pending, connectedServicesResolved(objs), addr) {
		t.Fatal("a peer without ServicesResolved was reported as discovered")
	}
	props["ServicesResolved"] = dbus.MakeVariant(true)
	props["Connected"] = dbus.MakeVariant(false)
	if got := connectedServicesResolved(objs); len(got) != 0 {
		t.Fatalf("disconnected device appeared in service state: %v", got)
	}
}
