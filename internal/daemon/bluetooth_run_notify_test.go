package daemon

import (
	"sync"
	"testing"
	"time"

	"capsulad/internal/bluetooth"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

// The daemon publishes one notification per receiving run, not per packet, so
// the manager reads BlueZ once when audio starts again and the reader stays
// off the D-Bus path. The notification is scoped to the currently installed
// stream: a superseded stream draining its last packets cannot republish a
// newer stream's state.

type runNotice struct {
	address string
	run     uint64
}

type runRecordingBluetooth struct {
	bluetooth.Manager
	mu      sync.Mutex
	notices []runNotice
	ch      chan runNotice
}

func (r *runRecordingBluetooth) NoteAudioRun(address string, run uint64) {
	r.mu.Lock()
	r.notices = append(r.notices, runNotice{address: address, run: run})
	r.mu.Unlock()
	select {
	case r.ch <- runNotice{address: address, run: run}:
	default:
	}
}

func (r *runRecordingBluetooth) received() []runNotice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runNotice(nil), r.notices...)
}

func newRunNoticeDaemon(t *testing.T) (*Daemon, *runRecordingBluetooth) {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &runRecordingBluetooth{ch: make(chan runNotice, 8)}
	return &Daemon{clock: clock, logs: logs, bt: recorder}, recorder
}

func waitRunNotice(t *testing.T, ch <-chan runNotice, what string) runNotice {
	t.Helper()
	select {
	case notice := <-ch:
		return notice
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no run notification", what)
		return runNotice{}
	}
}

func noRunNotice(t *testing.T, ch <-chan runNotice, what string) {
	t.Helper()
	select {
	case notice := <-ch:
		t.Fatalf("%s: unexpected run notification %+v", what, notice)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestA2DPRunNotifiesOncePerReceivingRun(t *testing.T) {
	d, recorder := newRunNoticeDaemon(t)
	const address = "AA:BB:CC:DD:EE:FF"
	stream := &a2dpStream{d: d, address: address, done: make(chan struct{})}
	d.btStream = stream

	stream.notePacket()
	first := waitRunNotice(t, recorder.ch, "first packet")
	if first.address != address || first.run == 0 {
		t.Fatalf("first notification = %+v, want %s with a run", first, address)
	}

	// Continuous audio is the same run: no more work.
	stream.notePacket()
	stream.notePacket()
	noRunNotice(t, recorder.ch, "continuous audio")

	// Audio after a gap starts a new run and one new notification.
	stream.lastPacketNS.Store(int64(d.clock.NowNS()) - int64(2*a2dpReceiptGrace))
	stream.notePacket()
	second := waitRunNotice(t, recorder.ch, "audio after a gap")
	if second.run <= first.run {
		t.Fatalf("resumed run %d did not advance past %d", second.run, first.run)
	}
	stream.notePacket()
	noRunNotice(t, recorder.ch, "continuous audio after the resume")

	if notices := recorder.received(); len(notices) != 2 {
		t.Fatalf("%d notifications for two runs, want 2", len(notices))
	}
}

func TestA2DPRunNotificationIsScopedToTheInstalledStream(t *testing.T) {
	d, recorder := newRunNoticeDaemon(t)
	const firstAddress = "AA:BB:CC:DD:EE:FF"
	first := &a2dpStream{d: d, address: firstAddress, done: make(chan struct{})}
	d.btStream = first
	first.notePacket()
	waitRunNotice(t, recorder.ch, "first stream")

	// The transport is replaced: the old stream may still read a queued packet
	// while it drains, but it no longer owns the source's state.
	const nextAddress = "11:22:33:44:55:66"
	next := &a2dpStream{d: d, address: nextAddress, done: make(chan struct{})}
	d.btStream = next
	first.lastPacketNS.Store(int64(d.clock.NowNS()) - int64(2*a2dpReceiptGrace))
	first.notePacket()
	noRunNotice(t, recorder.ch, "superseded stream")

	next.notePacket()
	notice := waitRunNotice(t, recorder.ch, "installed stream")
	if notice.address != nextAddress {
		t.Fatalf("notification = %+v, want the installed stream's address", notice)
	}
}
