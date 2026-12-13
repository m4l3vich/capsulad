package bluetooth

import (
	"testing"
	"time"
)

// A Play the daemon sent is not playback. The review regression: a quick
// Pause->Play (or a Play against a paused source whose last packets are still
// arriving) must not confirm itself from the status or the receiving run that
// was already there before the request. Only evidence newer than the request
// confirms, and the stale fact must stay unpublishable after the 2 s toggle
// window too - a later refresh samples the same fact, it does not make it
// fresh.

func TestIgnoredPlayDoesNotConfirmPreRequestStatusOrRun(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	sink := &fakeSink{receiving: true, run: 7}
	sink.install(b)
	objs := ownedPlayingSource(b)

	// The source is observed playing in this connection: its own status and
	// the sink's run are the evidence the Play will have to exceed.
	media, dir := observe(t, b, objs)
	if !dir.Playing || !media.Resumable {
		t.Fatalf("playing source: direction %+v media %+v", dir, media)
	}

	// Quick Pause -> Play. The phone acknowledges both commands but acts on
	// neither: status and the receiving run remain exactly as before.
	b.rememberCommand(phonePauseAddr, "Pause")
	now = now.Add(250 * time.Millisecond)
	b.rememberCommand(phonePauseAddr, "Play")

	// Toggle semantics are unchanged: the next tap inverts the remembered Play.
	if target := mediaTargetFor(t, b, objs, phonePauseAddr, CommandToggle); target.method != "Pause" || target.evidence != EvidenceMemory {
		t.Fatalf("toggle after a remembered Play = %+v, want Pause from memory", target)
	}

	// Inside the memory window the direction is still the remembered Play, but
	// the projection must not call the pre-request evidence confirmation.
	dir = b.directionFrom(objs)
	if !dir.Playing || dir.Evidence != EvidenceMemory || dir.Confirmed {
		t.Fatalf("ignored Play inside the window = %+v, want unconfirmed memory Play", dir)
	}

	// The memory window lapses. The same stale status/run are sampled again;
	// they must not become observed playback.
	now = now.Add(commandMemoryWindow + time.Second)
	dir = b.directionFrom(objs)
	if dir.Playing || dir.Evidence != EvidenceMemory {
		t.Fatalf("ignored Play after the window = %+v, want still paused and unconfirmed", dir)
	}

	// Only a receiving run that started after the request confirms it.
	sink.run = 8
	dir = b.directionFrom(objs)
	if !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("Play confirmed by a new run = %+v, want playing from receipts", dir)
	}
}

// The same rule for a paused source whose tail packets of the pre-request run
// are still arriving: the tail is not a resume.
func TestPlayIgnoresPreRequestReceiptTail(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	sink := &fakeSink{receiving: true, run: 3}
	sink.install(b)
	objs := ownedPlayingSource(b)
	// Paused on the phone, but the transport is still open and packets of the
	// run that was playing are still being delivered.
	setPlayerStatus(objs, "paused")
	observe(t, b, objs)

	b.rememberCommand(phonePauseAddr, "Play")
	dir := b.directionFrom(objs)
	if dir.Confirmed {
		t.Fatalf("Play confirmed by the pre-request run tail: %+v", dir)
	}

	// Past the toggle window a fresh sample still sees the same run tail.
	now = now.Add(commandMemoryWindow + time.Second)
	dir = b.directionFrom(objs)
	if dir.Playing {
		t.Fatalf("paused source resumed by its old tail = %+v", dir)
	}

	// The tail stops: still paused.
	sink.receiving = false
	if dir = b.directionFrom(objs); dir.Playing {
		t.Fatalf("paused source after the tail stopped = %+v", dir)
	}

	// Audio starts again in a new run without an AVRCP report: that confirms.
	sink.receiving, sink.run = true, 4
	if dir = b.directionFrom(objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("resume after a new run = %+v, want playing from receipts", dir)
	}
}

// A genuine resume reported after the request confirms it on the peer's status,
// both inside and after the toggle window.
func TestPlayConfirmsFromStatusReportedAfterTheRequest(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	sink := &fakeSink{receiving: false, run: 1}
	sink.install(b)
	objs := ownedPlayingSource(b)
	setPlayerStatus(objs, "paused")
	observe(t, b, objs)

	b.rememberCommand(phonePauseAddr, "Play")
	if dir := b.directionFrom(objs); dir.Confirmed {
		t.Fatalf("Play confirmed before the phone reported = %+v", dir)
	}

	now = now.Add(300 * time.Millisecond)
	setPlayerStatus(objs, "playing")
	_, dir := observe(t, b, objs)
	if !dir.Playing || !dir.Confirmed {
		t.Fatalf("Play after the phone reported playing = %+v, want confirmed", dir)
	}

	// The confirmation survives the toggle window: it is peer evidence, not
	// the memory.
	now = now.Add(commandMemoryWindow + time.Second)
	dir = b.directionFrom(objs)
	if !dir.Playing || dir.Evidence != EvidenceStatus {
		t.Fatalf("resumed source after the toggle window = %+v, want playing from status", dir)
	}
}

// A reconnect must not inherit a pending Play baseline from the previous
// connection, or a stale same-numbered run could confirm it.
func TestPendingPlayIsForgottenOnDisconnect(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	b.rememberCommand(phonePauseAddr, "Play")
	if _, ok := b.lastCommand(phonePauseAddr); !ok {
		t.Fatal("Play baseline was not recorded")
	}
	b.forgetCommands(map[string]string{})
	if _, ok := b.lastCommand(phonePauseAddr); ok {
		t.Fatal("Play baseline survived the disconnect")
	}
}

// A quick Pause->Play whose stale status says playing is confirmed by a real
// status transition observed after the request, even though the status value
// is the same as the pre-request one.
func TestPlayConfirmsFromStatusTransitionAfterTheRequest(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	b := &BlueZ{now: func() time.Time { return now }}
	sink := &fakeSink{receiving: false, run: 1}
	sink.install(b)
	objs := ownedPlayingSource(b)
	observe(t, b, objs)

	b.rememberCommand(phonePauseAddr, "Pause")
	now = now.Add(100 * time.Millisecond)
	b.rememberCommand(phonePauseAddr, "Play")
	if dir := b.directionFrom(objs); dir.Confirmed {
		t.Fatalf("stale status confirmed the Play: %+v", dir)
	}

	// The phone really pauses and then plays. Both transitions are observed
	// after the request, so the second one confirms the remembered Play.
	now = now.Add(100 * time.Millisecond)
	setPlayerStatus(objs, "paused")
	observe(t, b, objs)
	now = now.Add(100 * time.Millisecond)
	setPlayerStatus(objs, "playing")
	_, dir := observe(t, b, objs)
	if !dir.Playing || !dir.Confirmed {
		t.Fatalf("Play after a real pause/play transition = %+v, want confirmed", dir)
	}
}
