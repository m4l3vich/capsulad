package bluetooth

import (
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"
)

// A pause made on the phone itself. Reported from the device: the user pauses
// on the phone, BlueZ's MediaPlayer1 promptly reports Status "paused" with the
// track and Position, but the A2DP transport stays active for another 10-14 s
// and packets (the tail, or the silence some phones keep sending) may still be
// arriving. While this sink owned the transport its fresh receipts outranked
// the peer's status, so the state published on the status change still said
// playing, and the receipts going stale later published nothing: the Web UI
// card kept looking like it was playing.
//
// Interaction contract: trigger - the phone's own Pause/Play (no command from
// this daemon); feedback - the published direction follows the phone's status
// change in the refresh that sees it (property change + debounce), not the
// transport suspend and not a poll; the paused state keeps the track and the
// Position the phone reported; ownership - the sink's receipts still decide
// whenever the status has not changed during the current receiving run (a
// stale status, a source with no status, a resume the phone did not report);
// final state - a phone-side resume publishes playing again.

const phonePauseAddr = "AA:BB:CC:DD:EE:FF"

// fakeSink is the daemon's A2DP sink evidence: whether packets are arriving
// now and the current receiving run.
type fakeSink struct {
	receiving bool
	run       uint64
}

func (s *fakeSink) install(b *BlueZ) {
	b.SetAudioStreamProbe(func(a string) bool { return strings.EqualFold(a, phonePauseAddr) && s.receiving })
	b.SetAudioRunProbe(func(a string) uint64 {
		if !strings.EqualFold(a, phonePauseAddr) {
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

// observe is what refresh does with one object-tree read before it publishes:
// record the peer's status against the sink's run, settle the resumable latch,
// and (as the framework service does for each published state) resolve the
// direction.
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

func setPlayerPosition(objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant, ms uint32) {
	objs[resumablePlayer]["org.bluez.MediaPlayer1"]["Position"] = dbus.MakeVariant(ms)
}

func TestPhoneSidePauseWinsOverReceiptsOfTheSameRun(t *testing.T) {
	b := &BlueZ{}
	sink := &fakeSink{receiving: true, run: 1}
	sink.install(b)
	objs := ownedPlayingSource(b)

	media, dir := observe(t, b, objs)
	if !dir.Playing || dir.Evidence != EvidenceReceipt || !media.Resumable {
		t.Fatalf("playing source: direction %+v media %+v", dir, media)
	}

	// The phone pauses itself. Its status and position change at once; the
	// transport stays active and packets of the same run still arrive.
	setPlayerStatus(objs, "paused")
	setPlayerPosition(objs, 61000)
	media, dir = observe(t, b, objs)
	if dir.Playing || dir.Evidence != EvidenceStatus {
		t.Fatalf("phone-side pause with receipts still fresh: direction %+v, want paused from the phone's status", dir)
	}
	if !media.Resumable || media.Playing || media.PositionMS != 61000 || media.Title != "Scarlet Fire" {
		t.Fatalf("phone-side pause: media %+v, want resumable paused at the reported position with its track", media)
	}
	// The resolver is the toggle's too: the circle key now resumes.
	if target := mediaTargetFor(t, b, objs, phonePauseAddr, CommandToggle); target.method != "Play" {
		t.Fatalf("toggle after a phone-side pause = %+v, want Play", target)
	}
	// Re-reading without a change keeps the answer (no flip back while the
	// tail or silence continues), and the position stays where it paused.
	if media, dir = observe(t, b, objs); dir.Playing || media.PositionMS != 61000 {
		t.Fatalf("re-read while paused: direction %+v media %+v", dir, media)
	}
	// The packets stop: still paused, now by the receipts.
	sink.receiving = false
	if _, dir = observe(t, b, objs); dir.Playing {
		t.Fatalf("paused, packets stopped: direction %+v", dir)
	}

	// The phone resumes itself and reports it before its audio arrives.
	setPlayerStatus(objs, "playing")
	if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceStatus {
		t.Fatalf("phone-side resume before audio: direction %+v, want playing from the phone's status", dir)
	}
	sink.receiving, sink.run = true, 2
	if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("phone-side resume with audio: direction %+v, want playing from receipts", dir)
	}

	// Paused on the phone again, then audio starts again without any status
	// report: the new run outranks the older "paused".
	setPlayerStatus(objs, "paused")
	if _, dir = observe(t, b, objs); dir.Playing {
		t.Fatalf("second phone-side pause: direction %+v", dir)
	}
	sink.run = 3
	if _, dir = observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("unreported resume: direction %+v, want playing from receipts", dir)
	}
}

// A "playing" the phone reported during audio that has since stopped is the
// stale status after a pause it did not report: the receipts decide, as before.
func TestReportedPlayingThenSilenceIsPaused(t *testing.T) {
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
		t.Fatalf("stale playing status after the audio stopped: direction %+v, want paused from receipts", dir)
	}
}

// A status seen for the first time is not ordered against audio that was
// already flowing, and a disconnect forgets the device's record.
func TestFirstSeenStatusDoesNotOutrankReceipts(t *testing.T) {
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
		t.Fatalf("%d status record(s) kept after the disconnect, want 0", n)
	}
}
