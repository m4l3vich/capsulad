package bluetooth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// Playback state, resumability, phone-side pause/receipt ordering, and
// remembered-Play confirmation over BlueZ and the simulator.

const playbackTestAddr = "AA:BB:CC:DD:EE:FF"

var playbackTestPlayer = dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/player0")

func setPlayerStatus(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, status string) {
	objs[playbackTestPlayer]["org.bluez.MediaPlayer1"]["Status"] = dbus.MakeVariant(status)
}

func setPlayerPosition(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, ms uint32) {
	objs[playbackTestPlayer]["org.bluez.MediaPlayer1"]["Position"] = dbus.MakeVariant(ms)
}

func setConnected(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, connected bool) {
	objs["/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF"]["org.bluez.Device1"]["Connected"] = dbus.MakeVariant(connected)
}

// fakeSink is the daemon's A2DP sink evidence: whether packets are arriving
// now and the current receiving run.
type fakeSink struct {
	receiving bool
	run       uint64
}

func (s *fakeSink) install(b *BlueZ) {
	b.SetAudioStreamProbe(func(a string) bool { return strings.EqualFold(a, playbackTestAddr) && s.receiving })
	b.SetAudioRunProbe(func(a string) uint64 {
		if !strings.EqualFold(a, playbackTestAddr) {
			return 0
		}
		return s.run
	})
}

// ownedPlayingSource is a connected phone with a MediaPlayer1 and an active
// A2DP transport that this sink has acquired.
func ownedPlayingSource(b *BlueZ) map[dbus.ObjectPath]map[string]map[string]dbus.Variant {
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF")
	transport := dev + "/sep1/fd0"
	objs := playerObjects(true)
	objs[transport] = obj("org.bluez.MediaTransport1", map[string]dbus.Variant{
		"UUID": dbus.MakeVariant(a2dpSinkUUID), "Codec": dbus.MakeVariant(byte(0)),
		"State": dbus.MakeVariant("active"), "Device": dbus.MakeVariant(dev),
	})
	b.transport = transport
	return objs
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

// observe runs the object-tree read sequence refresh performs before publishing.
func observe(t *testing.T, b *BlueZ, objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant) (MediaState, Direction) {
	t.Helper()
	connected := map[string]string{}
	for _, d := range devicesFrom(objs) {
		if d.Connected {
			connected[d.Address] = d.Name
		}
	}
	b.notePeerStatus(objs, connected, mediaFrom(objs).DeviceAddress)
	return settleMedia(b, objs), b.directionFrom(objs)
}

func nextMediaEvent(t *testing.T, events <-chan Event, what string) Event {
	t.Helper()
	select {
	case ev := <-events:
		if ev.Kind != EventMedia {
			t.Fatalf("%s: event kind %v, want media", what, ev.Kind)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no event published", what)
		return Event{}
	}
}

func noEvent(t *testing.T, events <-chan Event, what string) {
	t.Helper()
	select {
	case ev := <-events:
		t.Fatalf("%s: unexpected event %+v", what, ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// The paused Now Playing latch belongs to one connection of one device and is
// set only by the peer's own evidence (AVRCP status playing or an active A2DP
// transport), never by command memory; disconnect, a stopped/error player, or
// lost metadata clear it.
func TestResumableLatchesAndClearsPerConnection(t *testing.T) {
	t.Run("bluez-status", func(t *testing.T) {
		now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
		b := &BlueZ{now: func() time.Time { return now }}
		// Connected already paused, even after an unacknowledged Play: no ghost row.
		objs := playerObjects(false)
		b.rememberCommand(playbackTestAddr, "Play")
		if state := settleMedia(b, objs); state.Resumable || state.Playing {
			t.Fatalf("connected-paused source = %+v, want not resumable", state)
		}
		// Resumable changes must count as media changes for watchers.
		if !mediaChanged(MediaState{Present: true, Title: "Scarlet Fire"}, MediaState{Present: true, Title: "Scarlet Fire", Resumable: true}) {
			t.Fatal("a Resumable change is not a media change")
		}

		// Peer plays -> latched; paused/seeking stay resumable with metadata.
		setPlayerStatus(objs, "playing")
		if state := settleMedia(b, objs); !state.Resumable || !state.Playing {
			t.Fatalf("playing source = %+v, want resumable", state)
		}
		setPlayerStatus(objs, "paused")
		state := settleMedia(b, objs)
		if !state.Resumable || state.Playing || state.Title != "Scarlet Fire" || state.PositionMS != 42000 {
			t.Fatalf("paused source = %+v, want resumable paused with its track and position", state)
		}
		setPlayerStatus(objs, "forward-seek")
		if state := settleMedia(b, objs); !state.Resumable {
			t.Fatalf("seeking source = %+v, want resumable", state)
		}

		// Stopped/error clear visibility; re-paused within the same connection is resumable again.
		for _, status := range []string{"stopped", "error"} {
			setPlayerStatus(objs, status)
			if state := settleMedia(b, objs); state.Resumable {
				t.Fatalf("%s source = %+v, want not resumable", status, state)
			}
		}
		setPlayerStatus(objs, "paused")
		if state := settleMedia(b, objs); !state.Resumable {
			t.Fatalf("re-paused source = %+v, want resumable", state)
		}

		// Lost metadata: nothing to show or resume.
		track := objs[playbackTestPlayer]["org.bluez.MediaPlayer1"]["Track"]
		objs[playbackTestPlayer]["org.bluez.MediaPlayer1"]["Track"] = dbus.MakeVariant(map[string]dbus.Variant{})
		if state := settleMedia(b, objs); state.Resumable {
			t.Fatalf("source without metadata = %+v, want not resumable", state)
		}
		objs[playbackTestPlayer]["org.bluez.MediaPlayer1"]["Track"] = track

		// Disconnect clears the latch; reconnect starts unlatched.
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
	})

	t.Run("bluez-active-transport", func(t *testing.T) {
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
		objs[transport]["org.bluez.MediaTransport1"]["State"] = dbus.MakeVariant("idle")
		if state := settleMedia(b, objs); !state.Resumable {
			t.Fatalf("suspended source = %+v, want resumable", state)
		}
	})

	t.Run("memory", func(t *testing.T) {
		m := NewMemory()
		dev := Device{Address: playbackTestAddr, Name: "Test Phone"}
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
		m.SimulateDisconnect(playbackTestAddr)
		m.SimulateConnect(dev, MediaState{Title: "Scarlet Fire"})
		if state, _ := m.Media(context.Background()); state.Resumable {
			t.Fatalf("reconnected paused source = %+v, want not resumable", state)
		}
	})
}

// A pause made on the phone itself outranks fresh receipts of the same
// receiving run, keeps the reported position/track, and lets a newer run or a
// phone-side resume flip back to playing; stale status after silence and
// first-seen status do not outrank receipts, and disconnect forgets the record.
func TestPhoneSidePauseAndReceiptRunOrdering(t *testing.T) {
	t.Run("pause-wins-over-same-run-receipts", func(t *testing.T) {
		b := &BlueZ{}
		sink := &fakeSink{receiving: true, run: 1}
		sink.install(b)
		objs := ownedPlayingSource(b)

		media, dir := observe(t, b, objs)
		if !dir.Playing || dir.Evidence != EvidenceReceipt || !media.Resumable {
			t.Fatalf("playing source: direction %+v media %+v", dir, media)
		}

		// Phone pauses while transport stays active and same-run packets arrive.
		setPlayerStatus(objs, "paused")
		setPlayerPosition(objs, 61000)
		media, dir = observe(t, b, objs)
		if dir.Playing || dir.Evidence != EvidenceStatus {
			t.Fatalf("phone-side pause with receipts still fresh: direction %+v, want paused from status", dir)
		}
		if !media.Resumable || media.Playing || media.PositionMS != 61000 || media.Title != "Scarlet Fire" {
			t.Fatalf("phone-side pause: media %+v, want resumable paused at reported position with track", media)
		}
		if target := mediaTargetFor(t, b, objs, playbackTestAddr, CommandToggle); target.method != "Play" {
			t.Fatalf("toggle after a phone-side pause = %+v, want Play", target)
		}
		// Re-reading keeps the paused answer and position; stopping packets keeps paused by receipts.
		if media, dir = observe(t, b, objs); dir.Playing || media.PositionMS != 61000 {
			t.Fatalf("re-read while paused: direction %+v media %+v", dir, media)
		}
		sink.receiving = false
		if _, dir = observe(t, b, objs); dir.Playing {
			t.Fatalf("paused, packets stopped: direction %+v", dir)
		}

		// Phone resumes before audio arrives, then audio arrives in a new run.
		setPlayerStatus(objs, "playing")
		if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceStatus {
			t.Fatalf("phone-side resume before audio: direction %+v, want playing from status", dir)
		}
		sink.receiving, sink.run = true, 2
		if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("phone-side resume with audio: direction %+v, want playing from receipts", dir)
		}

		// Second phone-side pause, then unreported audio resume on a new run.
		setPlayerStatus(objs, "paused")
		if _, dir = observe(t, b, objs); dir.Playing {
			t.Fatalf("second phone-side pause: direction %+v", dir)
		}
		sink.run = 3
		if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("unreported resume: direction %+v, want playing from receipts", dir)
		}
	})

	t.Run("reported-playing-then-silence-is-paused", func(t *testing.T) {
		b := &BlueZ{}
		sink := &fakeSink{receiving: false, run: 1}
		sink.install(b)
		objs := ownedPlayingSource(b)
		setPlayerStatus(objs, "paused")
		observe(t, b, objs)
		sink.receiving = true
		setPlayerStatus(objs, "playing")
		if _, dir := observe(t, b, objs); !dir.Playing {
			t.Fatalf("playing: direction %+v", dir)
		}
		sink.receiving = false
		if _, dir := observe(t, b, objs); dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("stale playing status after silence: direction %+v, want paused from receipts", dir)
		}
	})

	t.Run("first-seen-status-and-disconnect", func(t *testing.T) {
		b := &BlueZ{}
		sink := &fakeSink{receiving: true, run: 1}
		sink.install(b)
		objs := ownedPlayingSource(b)
		setPlayerStatus(objs, "paused")
		if _, dir := observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("first-seen paused status with audio flowing: direction %+v, want playing from receipts", dir)
		}
		setPlayerStatus(objs, "playing")
		observe(t, b, objs)
		setPlayerStatus(objs, "paused")
		if _, dir := observe(t, b, objs); dir.Playing {
			t.Fatalf("phone-side pause: direction %+v", dir)
		}
		setConnected(objs, false)
		observe(t, b, objs)
		b.peerMu.Lock()
		n := len(b.peerStatus)
		b.peerMu.Unlock()
		if n != 0 {
			t.Fatalf("%d status record(s) kept after disconnect, want 0", n)
		}
	})
}

// A Play the daemon sent is not playback until evidence newer than the request
// arrives (a new receiving run or a status transition after the request).
func TestRememberedPlayConfirmation(t *testing.T) {
	t.Run("ignored-pause-then-play-ignores-stale-status-and-run", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		b := &BlueZ{now: func() time.Time { return now }}
		sink := &fakeSink{receiving: true, run: 7}
		sink.install(b)
		objs := ownedPlayingSource(b)

		media, dir := observe(t, b, objs)
		if !dir.Playing || !media.Resumable {
			t.Fatalf("playing source: direction %+v media %+v", dir, media)
		}
		b.rememberCommand(playbackTestAddr, "Pause")
		now = now.Add(250 * time.Millisecond)
		b.rememberCommand(playbackTestAddr, "Play")

		if target := mediaTargetFor(t, b, objs, playbackTestAddr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceMemory {
			t.Fatalf("toggle after remembered Play = %+v, want Pause from memory", target)
		}
		if dir = b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceMemory || dir.Confirmed {
			t.Fatalf("ignored Play inside window = %+v, want unconfirmed memory Play", dir)
		}
		now = now.Add(commandMemoryWindow + time.Second)
		if dir = b.directionFrom(objs); dir.Playing || dir.Evidence != EvidenceMemory {
			t.Fatalf("ignored Play after window = %+v, want still paused and unconfirmed", dir)
		}
		sink.run = 8
		if dir = b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("Play confirmed by new run = %+v, want playing from receipts", dir)
		}
	})

	t.Run("ignores-pre-request-receipt-tail", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		b := &BlueZ{now: func() time.Time { return now }}
		sink := &fakeSink{receiving: true, run: 3}
		sink.install(b)
		objs := ownedPlayingSource(b)
		setPlayerStatus(objs, "paused")
		observe(t, b, objs)

		b.rememberCommand(playbackTestAddr, "Play")
		if dir := b.directionFrom(objs); dir.Confirmed {
			t.Fatalf("Play confirmed by pre-request run tail: %+v", dir)
		}
		now = now.Add(commandMemoryWindow + time.Second)
		if dir := b.directionFrom(objs); dir.Playing {
			t.Fatalf("paused source resumed by its old tail = %+v", dir)
		}
		sink.receiving = false
		if dir := b.directionFrom(objs); dir.Playing {
			t.Fatalf("paused source after tail stopped = %+v", dir)
		}
		sink.receiving, sink.run = true, 4
		if dir := b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
			t.Fatalf("resume after new run = %+v, want playing from receipts", dir)
		}
	})

	t.Run("confirms-from-status-after-request-and-pause-never-confirms", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		b := &BlueZ{now: func() time.Time { return now }}
		sink := &fakeSink{receiving: false, run: 1}
		sink.install(b)
		objs := ownedPlayingSource(b)
		setPlayerStatus(objs, "paused")
		observe(t, b, objs)

		b.rememberCommand(playbackTestAddr, "Play")
		if dir := b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceMemory || dir.Confirmed {
			t.Fatalf("Play before peer reported = %+v, want unconfirmed memory Play", dir)
		}
		now = now.Add(300 * time.Millisecond)
		setPlayerStatus(objs, "playing")
		_, dir := observe(t, b, objs)
		if !dir.Playing || dir.Evidence != EvidenceMemory || !dir.Confirmed {
			t.Fatalf("Play after peer reported playing = %+v, want confirmed memory Play", dir)
		}
		// Remembered Pause is never confirmed playback, even over a playing status.
		b.rememberCommand(playbackTestAddr, "Pause")
		if dir = b.directionFrom(objs); dir.Playing || dir.Confirmed {
			t.Fatalf("direction after Pause = %+v, want paused and unconfirmed", dir)
		}
		// Re-test confirmation surviving past the toggle window.
		setPlayerStatus(objs, "paused")
		observe(t, b, objs)
		b.rememberCommand(playbackTestAddr, "Play")
		now = now.Add(300 * time.Millisecond)
		setPlayerStatus(objs, "playing")
		observe(t, b, objs)
		now = now.Add(commandMemoryWindow + time.Second)
		if dir = b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceStatus {
			t.Fatalf("resumed source after toggle window = %+v, want playing from status", dir)
		}
	})

	t.Run("confirms-from-status-transition-after-stale-playing", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		b := &BlueZ{now: func() time.Time { return now }}
		sink := &fakeSink{receiving: false, run: 1}
		sink.install(b)
		objs := ownedPlayingSource(b)
		observe(t, b, objs)

		b.rememberCommand(playbackTestAddr, "Pause")
		now = now.Add(100 * time.Millisecond)
		b.rememberCommand(playbackTestAddr, "Play")
		if dir := b.directionFrom(objs); dir.Confirmed {
			t.Fatalf("stale status confirmed Play: %+v", dir)
		}
		now = now.Add(100 * time.Millisecond)
		setPlayerStatus(objs, "paused")
		observe(t, b, objs)
		now = now.Add(100 * time.Millisecond)
		setPlayerStatus(objs, "playing")
		_, dir := observe(t, b, objs)
		if !dir.Playing || !dir.Confirmed {
			t.Fatalf("Play after real pause/play transition = %+v, want confirmed", dir)
		}
	})
}

// NoteAudioRun republishes the media revision once when a new receiving run
// starts after a gap without an AVRCP report; stale runs, non-receiving runs,
// other sources, and changes already published by refresh do not duplicate.
func TestReceiptRunAfterGapRepublishesPlaying(t *testing.T) {
	sink := &fakeSink{receiving: false, run: 1}
	b := &BlueZ{subs: map[int]chan Event{}}
	sink.install(b)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	objs := ownedPlayingSource(b)
	b.objectsFn = func(context.Context) (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, error) {
		return objs, nil
	}
	if err := b.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	events := b.Watch(ctx)

	setPlayerStatus(objs, "paused")
	if err := b.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	paused := nextMediaEvent(t, events, "phone-side pause")
	if _, dir := observe(t, b, objs); dir.Playing {
		t.Fatalf("paused source resolved playing: %+v", dir)
	}

	// Audio resumes after a gap in a new receiving run with no AVRCP report.
	sink.receiving, sink.run = true, 2
	b.NoteAudioRun(playbackTestAddr, 2)
	resumed := nextMediaEvent(t, events, "receipt-driven resume")
	if resumed.Media.Revision <= paused.Media.Revision {
		t.Fatalf("resume revision %d did not advance past %d", resumed.Media.Revision, paused.Media.Revision)
	}
	if _, dir := observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("resume resolved %+v, want playing from receipts", dir)
	}

	// Stale run, another source, or non-receiving state publishes nothing.
	b.NoteAudioRun(playbackTestAddr, 1)
	b.NoteAudioRun("11:22:33:44:55:66", 2)
	sink.receiving = false
	b.NoteAudioRun(playbackTestAddr, 2)
	noEvent(t, events, "stale, foreign, or non-receiving notification")

	// A refresh that already publishes the change is not duplicated.
	sink.receiving, sink.run = true, 3
	setPlayerStatus(objs, "playing")
	b.NoteAudioRun(playbackTestAddr, 3)
	if ev := nextMediaEvent(t, events, "status and run together"); !ev.Media.Playing {
		t.Fatalf("media event after phone reported playing = %+v", ev.Media)
	}
	noEvent(t, events, "duplicate publication")
}
