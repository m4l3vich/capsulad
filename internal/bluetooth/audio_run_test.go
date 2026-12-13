package bluetooth

import (
	"context"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// A resume that only the sink's receipts can see (the source starts audio
// again after a gap on the same active transport and reports nothing over
// AVRCP) changes no BlueZ property, so nothing would publish it on its own.
// NoteAudioRun republishes the media revision once for the new run; the
// projection then resolves it as playing from the receipts. This is the Watch
// feed the Web UI's Now Playing card follows, so a stale run, a run that is no
// longer receiving, or another source must not republish.

func newRunTestManager(t *testing.T, sink *fakeSink) (*BlueZ, context.Context) {
	t.Helper()
	b := &BlueZ{subs: map[int]chan Event{}}
	sink.install(b)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return b, ctx
}

func serveObjects(b *BlueZ, objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant) {
	b.objectsFn = func(context.Context) (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, error) {
		return objs, nil
	}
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

func TestReceiptRunAfterGapRepublishesPlaying(t *testing.T) {
	sink := &fakeSink{receiving: false, run: 1}
	b, ctx := newRunTestManager(t, sink)
	objs := ownedPlayingSource(b)
	serveObjects(b, objs)
	if err := b.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	events := b.Watch(ctx)

	// The phone pauses: its status changes while the transport stays active.
	setPlayerStatus(objs, "paused")
	if err := b.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	paused := nextMediaEvent(t, events, "phone-side pause")
	if _, dir := observe(t, b, objs); dir.Playing {
		t.Fatalf("paused source resolved playing: %+v", dir)
	}

	// Audio starts again after a gap, in a new receiving run, with no AVRCP
	// report. NoteAudioRun must publish a newer revision without any poll.
	sink.receiving, sink.run = true, 2
	b.NoteAudioRun(phonePauseAddr, 2)
	resumed := nextMediaEvent(t, events, "receipt-driven resume")
	if resumed.Media.Revision <= paused.Media.Revision {
		t.Fatalf("resume revision %d did not advance past %d", resumed.Media.Revision, paused.Media.Revision)
	}
	if _, dir := observe(t, b, objs); !dir.Playing || dir.Evidence != EvidenceReceipt {
		t.Fatalf("resume resolved %+v, want playing from receipts", dir)
	}

	// The same run is published once; a stale run, another source, or a run
	// that is no longer receiving changes nothing.
	b.NoteAudioRun(phonePauseAddr, 1)
	b.NoteAudioRun("11:22:33:44:55:66", 2)
	sink.receiving = false
	b.NoteAudioRun(phonePauseAddr, 2)
	noEvent(t, events, "stale or non-receiving notification")

	// A refresh that already publishes the change is not duplicated.
	sink.receiving, sink.run = true, 3
	setPlayerStatus(objs, "playing")
	b.NoteAudioRun(phonePauseAddr, 3)
	if ev := nextMediaEvent(t, events, "status and run together"); !ev.Media.Playing {
		t.Fatalf("media event after the phone reported playing = %+v", ev.Media)
	}
	noEvent(t, events, "duplicate publication")
}

func TestNoteAudioRunIgnoresAnotherSource(t *testing.T) {
	sink := &fakeSink{receiving: true, run: 5}
	b, ctx := newRunTestManager(t, sink)
	objs := ownedPlayingSource(b)
	serveObjects(b, objs)
	if err := b.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	events := b.Watch(ctx)
	// The sink's run belongs to the displayed source; a notification for any
	// other address (or one whose run does not match) must not publish.
	b.NoteAudioRun("11:22:33:44:55:66", 5)
	b.NoteAudioRun(phonePauseAddr, 4)
	noEvent(t, events, "notification for another source or run")
}
