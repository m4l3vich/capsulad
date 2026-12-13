package bluetooth

import (
	"context"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// The paused Now Playing row. Interaction contract: trigger - the source pauses
// (from the speaker's Web UI, the circle key or the phone itself); feedback -
// the framework keeps reporting the source, now as paused with its track, so the
// Web UI keeps the card with a Play control; ownership - the latch belongs to
// one connection of one device and is set only by the peer's own evidence
// (AVRCP status playing, or an active A2DP transport), never by a command this
// daemon sent; dismissal - disconnect, a stopped player or lost metadata clear
// it; final state - after a disconnect the next connection starts unlatched, so
// a phone that reconnects already paused with stale metadata shows no card.

const resumableAddr = "AA:BB:CC:DD:EE:FF"

var resumablePlayer = dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/player0")

func setPlayerStatus(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, status string) {
	objs[resumablePlayer]["org.bluez.MediaPlayer1"]["Status"] = dbus.MakeVariant(status)
}

func setConnected(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, connected bool) {
	objs["/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF"]["org.bluez.Device1"]["Connected"] = dbus.MakeVariant(connected)
}

// settleMedia runs the part of refresh that derives Resumable from one object
// tree read, with the same connected set refresh computes.
func settleMedia(b *BlueZ, objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant) MediaState {
	media := mediaFrom(objs)
	connected := map[string]string{}
	for _, d := range devicesFrom(objs) {
		if d.Connected {
			connected[d.Address] = d.Name
		}
	}
	b.mu.Lock()
	b.settleResumableLocked(objs, connected, &media)
	b.mu.Unlock()
	return media
}

func TestResumableNeedsPlaybackObservedInThisConnection(t *testing.T) {
	b := &BlueZ{}
	// A phone that connects already paused, still carrying the previous
	// session's track: no ghost card.
	objs := playerObjects(false)
	if state := settleMedia(b, objs); state.Resumable || state.Playing {
		t.Fatalf("connected-paused source = %+v, want not resumable", state)
	}

	// It plays: the latch is set by its own AVRCP status.
	setPlayerStatus(objs, "playing")
	if state := settleMedia(b, objs); !state.Resumable || !state.Playing {
		t.Fatalf("playing source = %+v, want resumable", state)
	}
	// Paused from anywhere: still resumable, with its track.
	setPlayerStatus(objs, "paused")
	state := settleMedia(b, objs)
	if !state.Resumable || state.Playing || state.Title != "Scarlet Fire" || state.PositionMS != 42000 {
		t.Fatalf("paused source = %+v, want resumable paused with its track and position", state)
	}
	// A seek is not a stop.
	setPlayerStatus(objs, "forward-seek")
	if state := settleMedia(b, objs); !state.Resumable {
		t.Fatalf("seeking source = %+v, want resumable", state)
	}

	// Stopped has nothing to resume.
	for _, status := range []string{"stopped", "error"} {
		setPlayerStatus(objs, status)
		if state := settleMedia(b, objs); state.Resumable {
			t.Fatalf("%s source = %+v, want not resumable", status, state)
		}
	}
	// Paused again within the same connection is resumable again.
	setPlayerStatus(objs, "paused")
	if state := settleMedia(b, objs); !state.Resumable {
		t.Fatalf("re-paused source = %+v, want resumable", state)
	}

	// Lost metadata: nothing to show or resume.
	track := objs[resumablePlayer]["org.bluez.MediaPlayer1"]["Track"]
	objs[resumablePlayer]["org.bluez.MediaPlayer1"]["Track"] = dbus.MakeVariant(map[string]dbus.Variant{})
	if state := settleMedia(b, objs); state.Resumable {
		t.Fatalf("source without metadata = %+v, want not resumable", state)
	}
	objs[resumablePlayer]["org.bluez.MediaPlayer1"]["Track"] = track

	// Disconnect clears the latch; the reconnect starts a new session.
	setConnected(objs, false)
	if state := settleMedia(b, objs); state.Resumable {
		t.Fatalf("disconnected source = %+v, want not resumable", state)
	}
	if len(b.played) != 0 {
		t.Fatalf("latch kept for a disconnected device: %v", b.played)
	}
	setConnected(objs, true)
	if state := settleMedia(b, objs); state.Resumable {
		t.Fatalf("reconnected paused source = %+v, want not resumable until it plays", state)
	}
}

// An active A2DP transport is the peer's playback as well; it latches a source
// whose AVRCP status lags or never says playing.
func TestResumableLatchesOnActiveTransport(t *testing.T) {
	b := &BlueZ{}
	objs := playerObjects(false)
	transport := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0")
	objs[transport] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"State":  dbus.MakeVariant("active"),
		"Device": dbus.MakeVariant(dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")),
	})
	if state := settleMedia(b, objs); !state.Resumable {
		t.Fatalf("source with an active transport = %+v, want latched", state)
	}
	// The suspend that 5b25888 releases on: the transport goes idle, the
	// status says paused, and the source stays resumable.
	objs[transport]["org.bluez.MediaTransport1"]["State"] = dbus.MakeVariant("idle")
	if state := settleMedia(b, objs); !state.Resumable {
		t.Fatalf("suspended source = %+v, want resumable", state)
	}
}

// A command this daemon sent is not playback: a Play the phone ignores must not
// latch a connected-paused source into a ghost row.
func TestResumableIsNotSetByCommandMemory(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	objs := playerObjects(false)
	b.rememberCommand(resumableAddr, "Play")
	if state := settleMedia(b, objs); state.Resumable {
		t.Fatalf("source after an unacknowledged Play = %+v, want not resumable", state)
	}
}

// Resumable is published: a pause that keeps every other field changes it, and
// a watcher must see that change as a media event.
func TestMediaChangedIncludesResumable(t *testing.T) {
	prev := MediaState{Present: true, Title: "Scarlet Fire"}
	next := prev
	next.Resumable = true
	if !mediaChanged(prev, next) {
		t.Fatal("a Resumable change is not a media change")
	}
}

// A remembered Play is confirmed only by the peer's own evidence, so the
// framework can report a UI-initiated resume as observed playback on the
// phone's first status report instead of after the memory window.
func TestDirectionConfirmsRememberedPlayFromPeerEvidence(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	objs := playerObjects(false)
	b.rememberCommand(resumableAddr, "Play")
	direction := b.directionFrom(objs)
	if !direction.Playing || direction.Evidence != EvidenceMemory || direction.Confirmed {
		t.Fatalf("direction before the phone started = %+v, want unconfirmed memory Play", direction)
	}
	setPlayerStatus(objs, "playing")
	direction = b.directionFrom(objs)
	if !direction.Playing || direction.Evidence != EvidenceMemory || !direction.Confirmed {
		t.Fatalf("direction after the phone started = %+v, want confirmed memory Play", direction)
	}
	// A remembered Pause is never confirmed playback, even with a stale
	// status that still says playing.
	b.rememberCommand(resumableAddr, "Pause")
	direction = b.directionFrom(objs)
	if direction.Playing || direction.Confirmed {
		t.Fatalf("direction after our Pause = %+v, want paused and unconfirmed", direction)
	}
}

// The simulator derives Resumable with the same rule, so host tests of the
// daemon and the Web UI exercise the projection the device publishes.
func TestMemoryResumableFollowsTheConnection(t *testing.T) {
	m := NewMemory()
	dev := Device{Address: resumableAddr, Name: "Test Phone"}
	m.SimulateConnect(dev, MediaState{Title: "Scarlet Fire"})
	if state, _ := m.Media(context.Background()); state.Resumable {
		t.Fatalf("connected paused source = %+v, want not resumable", state)
	}
	if err := m.Command(context.Background(), CommandPlay); err != nil {
		t.Fatal(err)
	}
	if err := m.Command(context.Background(), CommandPause); err != nil {
		t.Fatal(err)
	}
	if state, _ := m.Media(context.Background()); !state.Resumable || state.Playing {
		t.Fatalf("paused after playing = %+v, want resumable", state)
	}
	m.SimulateStop()
	if state, _ := m.Media(context.Background()); state.Resumable {
		t.Fatalf("stopped = %+v, want not resumable", state)
	}
	if err := m.Command(context.Background(), CommandPlay); err != nil {
		t.Fatal(err)
	}
	m.SimulateDisconnect(resumableAddr)
	m.SimulateConnect(dev, MediaState{Title: "Scarlet Fire"})
	if state, _ := m.Media(context.Background()); state.Resumable {
		t.Fatalf("reconnected paused source = %+v, want not resumable", state)
	}
}
