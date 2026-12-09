package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"capsulad/internal/bluetooth"
)

// Resume after a source-side suspend, as reported from a device: the phone
// plays, the speaker pauses it (the source suspends its A2DP stream and BlueZ
// drops the sink's ownership of the transport), then the phone starts again,
// on a NEW transport object when it reconfigured the stream or on the same one
// when it did not. Nobody acquired the new transport, so the source gave up
// after a few seconds and the Bluetooth card never returned.
//
// Interaction contract: trigger — the source starts its stream (the transport
// becomes pending); feedback — its audio plays through the framework mixer and
// the sink's packet receipts report it as playing; ownership — the daemon holds
// exactly one acquired transport, the one the source is streaming on; a
// suspended or replaced transport is released exactly once and its descriptor
// closed, which also wakes and ends its reader; interruption — a suspend ends
// the stream (queued audio drains) and leaves the source paused; final state —
// after every pause/resume cycle one stream on the current transport, no
// leftover readers, descriptors or ownership.

// fakeA2DPSource models what the daemon can observe of BlueZ's A2DP transports:
// one owner per transport object, Acquire refused while the object is owned, a
// suspend that drops the owner without hanging up the stream socket (the AVDTP
// stream stays open), and a reconfiguration that removes the object and creates
// a new path. The socket pair stands in for the L2CAP media channel; every
// Acquire hands out its own duplicate of the sink end, as BlueZ does.
type fakeA2DPSource struct {
	*bluetooth.Memory

	mu         sync.Mutex
	transports map[string]*fakeA2DPObject
	handles    []*fakeA2DPHandle
	// gate, when set, holds every Acquire until it is closed, regardless of
	// the caller's context: a BlueZ reply that arrives after shutdown began.
	gate    chan struct{}
	entered chan struct{}
	closers []int
	// commands records every transport command the daemon sent; holdPlay
	// defers acting on Play (see bluetooth_now_playing_test.go).
	commands []bluetooth.Command
	holdPlay bool
}

type fakeA2DPObject struct {
	path  string
	state string
	owner *bluetooth.A2DPTransport
	sink  int // sink end of the media channel, -1 until first acquired
	peer  int // source end
}

type fakeA2DPHandle struct {
	t        *bluetooth.A2DPTransport
	releases int
	// endedOwnership records that a release found this handle still the
	// owner, i.e. it actually gave the transport back.
	endedOwnership bool
}

func newFakeA2DPSource(t *testing.T) *fakeA2DPSource {
	f := &fakeA2DPSource{Memory: bluetooth.NewMemory(), transports: map[string]*fakeA2DPObject{}}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fd := range f.closers {
			_ = syscall.Close(fd)
		}
		f.closers = nil
	})
	return f
}

// sbcTestConfig is 44.1 kHz joint stereo, 16 blocks, 8 subbands, loudness,
// bitpool 2..53: the configuration of testdata/frame.sbc.
var sbcTestConfig = []byte{0x21, 0x15, 2, 53}

func (f *fakeA2DPSource) RegisterA2DPSink(context.Context) error { return nil }

func (f *fakeA2DPSource) AcquireA2DP(ctx context.Context) (*bluetooth.A2DPTransport, error) {
	f.mu.Lock()
	gate, entered := f.gate, f.entered
	f.mu.Unlock()
	if gate != nil {
		if entered != nil {
			close(entered)
		}
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	paths := make([]string, 0, len(f.transports))
	for path, obj := range f.transports {
		if obj.state == "pending" || obj.state == "active" {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return nil, bluetooth.ErrNoTransport
	}
	sort.Strings(paths)
	obj := f.transports[paths[0]]
	if obj.owner != nil {
		// org.bluez.Error.NotAuthorized: the transport already has an owner.
		return nil, bluetooth.ErrNoTransport
	}
	if obj.sink < 0 {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
		if err != nil {
			return nil, err
		}
		obj.sink, obj.peer = fds[0], fds[1]
		f.closers = append(f.closers, fds[0], fds[1])
	}
	fd, err := syscall.Dup(obj.sink)
	if err != nil {
		return nil, err
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	t := &bluetooth.A2DPTransport{
		File: os.NewFile(uintptr(fd), "a2dp-fake"), Path: obj.path,
		ReadMTU: 672, Config: append([]byte(nil), sbcTestConfig...),
	}
	obj.owner = t
	obj.state = "active"
	f.handles = append(f.handles, &fakeA2DPHandle{t: t})
	return t, nil
}

func (f *fakeA2DPSource) ReleaseA2DP(_ context.Context, t *bluetooth.A2DPTransport) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.handles {
		if h.t != t {
			continue
		}
		h.releases++
		if obj := f.transports[t.Path]; obj != nil && obj.owner == t {
			h.endedOwnership = true
			obj.owner = nil
			if obj.state == "active" {
				obj.state = "idle"
			}
		}
		return nil
	}
	return nil
}

// configure is SetConfiguration: a new, idle transport object.
func (f *fakeA2DPSource) configure(path string) {
	f.mu.Lock()
	f.transports[path] = &fakeA2DPObject{path: path, state: "idle", sink: -1, peer: -1}
	f.mu.Unlock()
}

// start is the source's AVDTP START: the transport becomes pending and waits
// for an Acquire.
func (f *fakeA2DPSource) start(path string) {
	f.mu.Lock()
	f.transports[path].state = "pending"
	f.mu.Unlock()
	f.SimulateTransport(path, "pending")
}

// suspend is the source's AVDTP SUSPEND: BlueZ removes the transport's owner
// and the state goes idle. The media channel stays open, so the sink's
// descriptor reports neither data nor hangup. publish false models a suspend
// whose transition the watcher never saw (coalesced or debounced away).
func (f *fakeA2DPSource) suspend(path string, publish bool) {
	f.mu.Lock()
	obj := f.transports[path]
	obj.owner = nil
	obj.state = "idle"
	f.mu.Unlock()
	if publish {
		f.SimulateTransport("", "")
	}
}

// remove is ClearConfiguration: the object leaves the tree. Its channel is
// deliberately left open, the worst case for a reader parked on it.
func (f *fakeA2DPSource) remove(path string) {
	f.mu.Lock()
	delete(f.transports, path)
	f.mu.Unlock()
}

func (f *fakeA2DPSource) send(path string, packet []byte) bool {
	f.mu.Lock()
	obj := f.transports[path]
	peer := -1
	if obj != nil {
		peer = obj.peer
	}
	f.mu.Unlock()
	if peer < 0 {
		return false
	}
	_, err := syscall.Write(peer, packet)
	return err == nil
}

func (f *fakeA2DPSource) owner(path string) *bluetooth.A2DPTransport {
	f.mu.Lock()
	defer f.mu.Unlock()
	if obj := f.transports[path]; obj != nil {
		return obj.owner
	}
	return nil
}

func (f *fakeA2DPSource) acquiredFrom(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, h := range f.handles {
		if h.t.Path == path {
			n++
		}
	}
	return n
}

func (f *fakeA2DPSource) snapshot() []fakeA2DPHandle {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeA2DPHandle, len(f.handles))
	for i, h := range f.handles {
		out[i] = *h
	}
	return out
}

// sbcTestFrames returns whole frames from the decoder's fixture stream.
func sbcTestFrames(t *testing.T) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "sbc", "testdata", "frame.sbc"))
	if err != nil {
		t.Fatal(err)
	}
	const frameLen = 119 // joint stereo, 8 subbands, 16 blocks, bitpool 53
	if len(data)%frameLen != 0 || data[0] != 0x9c {
		t.Fatalf("unexpected SBC fixture layout (%d bytes)", len(data))
	}
	var frames [][]byte
	for off := 0; off < len(data); off += frameLen {
		frames = append(frames, data[off:off+frameLen])
	}
	return frames
}

// feeder streams RTP/SBC packets on one transport, like a playing source,
// until stopped.
type feeder struct {
	stop chan struct{}
	done chan struct{}
}

func feedSource(t *testing.T, f *fakeA2DPSource, path string, frames [][]byte) *feeder {
	t.Helper()
	fd := &feeder{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(fd.done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		seq := uint16(0)
		next := 0
		for {
			const perPacket = 4
			var payload []byte
			for range perPacket {
				payload = append(payload, frames[next%len(frames)]...)
				next++
			}
			f.send(path, rtpSBCPacket(seq, perPacket, payload))
			seq++
			select {
			case <-fd.stop:
				return
			case <-tick.C:
			}
		}
	}()
	t.Cleanup(fd.halt)
	return fd
}

func (fd *feeder) halt() {
	select {
	case <-fd.stop:
	default:
		close(fd.stop)
	}
	<-fd.done
}

// startA2DPSinkDaemon runs a daemon whose native A2DP sink is the fake source.
// No startup cue plays, so the simulator sink carries only Bluetooth audio.
func startA2DPSinkDaemon(t *testing.T, sink *fakeA2DPSource) (*Daemon, context.CancelFunc) {
	t.Helper()
	base := shortTempDir(t)
	if err := os.WriteFile(filepath.Join(base, startupSoundMarker), []byte("test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.DataDir = base
	cfg.RunDir = filepath.Join(base, "run")
	cfg.SocketPath = filepath.Join(cfg.RunDir, "hal.sock")
	cfg.AppsDir = filepath.Join(base, "apps")
	cfg.AssetsDir = filepath.Join(base, "assets")
	cfg.WebUIAddr = ""
	cfg.SandboxMode = "none"
	cfg.NativeLibDir = nativeLibDir(t)
	if err := os.MkdirAll(cfg.AppsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d, err := New(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	d.bt = sink
	d.setBluetoothNative(true)
	done := make(chan error, 1)
	go func() { done <- d.Run() }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("daemon shutdown timed out")
			}
		})
	}
	t.Cleanup(stop)
	waitFor(t, 3*time.Second, "bluetooth watcher", func() bool { return sink.SubscriberCount() > 0 })
	return d, stop
}

const resumeTestAddress = "AA:BB:CC:DD:EE:FF"

func connectResumeSource(sink *fakeA2DPSource) {
	sink.SetMedia(bluetooth.MediaState{
		Present: true, Playing: true, DeviceAddress: resumeTestAddress, DeviceName: "Test Phone",
	})
}

func installedA2DPStream(d *Daemon) *a2dpStream {
	d.btStreamMu.Lock()
	defer d.btStreamMu.Unlock()
	return d.btStream
}

// waitStreamOn waits until the installed stream reads path.
func waitStreamOn(t *testing.T, d *Daemon, path, what string) *a2dpStream {
	t.Helper()
	var s *a2dpStream
	waitFor(t, 3*time.Second, what, func() bool {
		s = installedA2DPStream(d)
		return s != nil && s.transport.Path == path && !s.stopped()
	})
	return s
}

// waitAudible waits for decoded source audio on the simulator's output and for
// the sink's receipt evidence the playback direction uses.
func waitAudible(t *testing.T, d *Daemon, what string) {
	t.Helper()
	out, ok := d.dev.Audio().(outputTail)
	if !ok {
		t.Fatal("simulator audio has no LastOutput")
	}
	// The installed stream's own mixer stream is open and live: its decoded
	// PCM reached the mixer. The output tail alone is not proof, because a
	// mixer with no playback may leave the previous tail in place.
	waitFor(t, 3*time.Second, what+": the stream's mixer stream", func() bool {
		s := installedA2DPStream(d)
		if s == nil {
			return false
		}
		s.playbackMu.Lock()
		p := s.playback
		s.playbackMu.Unlock()
		if p == nil {
			return false
		}
		for _, info := range d.audio.ActiveStreams() {
			if info.StreamID == p.ID() {
				return true
			}
		}
		return false
	})
	waitFor(t, 3*time.Second, what+": audio on the output", func() bool {
		tail := out.LastOutput()
		return len(tail) >= 4096 && outputPeak(tail[len(tail)-4096:]) > 0
	})
	waitFor(t, 3*time.Second, what+": receipt evidence", func() bool {
		return d.bluetoothReceivingAudio(resumeTestAddress)
	})
}

// a2dpReaders counts goroutines parked in or running an A2DP stream reader.
func a2dpReaders() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return bytes.Count(buf[:n], []byte("(*a2dpStream).readTransport("))
}

func fileClosed(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return errors.Is(err, os.ErrClosed)
	}
	return rc.Control(func(uintptr) {}) != nil
}

// checkA2DPOwnership asserts the steady state: exactly one handle is live (the
// installed stream's, still owning its transport), and every other handle was
// released exactly once with its descriptor closed.
func checkA2DPOwnership(t *testing.T, d *Daemon, sink *fakeA2DPSource, current *a2dpStream) {
	t.Helper()
	for _, h := range sink.snapshot() {
		if current != nil && h.t == current.transport {
			if h.releases != 0 {
				t.Fatalf("the current transport %s was released %d time(s)", h.t.Path, h.releases)
			}
			if fileClosed(h.t.File) {
				t.Fatalf("the current transport %s descriptor is closed", h.t.Path)
			}
			if sink.owner(h.t.Path) != h.t {
				t.Fatalf("the current stream no longer owns %s", h.t.Path)
			}
			continue
		}
		if h.releases != 1 {
			t.Fatalf("superseded transport %s released %d time(s), want exactly 1", h.t.Path, h.releases)
		}
		if !fileClosed(h.t.File) {
			t.Fatalf("superseded transport %s descriptor left open", h.t.Path)
		}
	}
	want := 0
	if current != nil {
		want = 1
	}
	waitFor(t, 3*time.Second, "one reader per installed stream", func() bool { return a2dpReaders() == want })
}

// TestA2DPResumeOnReplacedTransport is the reported sequence: play on fd0,
// pause (suspend), the source reconfigures (fd0 leaves the tree, fd1 appears)
// and starts on fd1. fd1 must be acquired and play; fd0 is released once and
// its reader ends even though its socket never hung up. A second cycle must
// not leak or double-release.
func TestA2DPResumeOnReplacedTransport(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	frames := sbcTestFrames(t)
	connectResumeSource(sink)

	paths := []string{
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0",
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd1",
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd2",
	}
	sink.configure(paths[0])
	sink.start(paths[0])
	stream := waitStreamOn(t, d, paths[0], "stream on the first transport")
	play := feedSource(t, sink, paths[0], frames)
	waitAudible(t, d, "first transport")
	checkA2DPOwnership(t, d, sink, stream)

	for cycle, next := range paths[1:] {
		prev := paths[cycle]
		// Pause: the source stops sending and suspends; BlueZ drops our
		// ownership. Queued audio drains and the stream ends.
		play.halt()
		sink.suspend(prev, true)
		waitFor(t, 3*time.Second, "stream ended after the suspend", func() bool {
			return installedA2DPStream(d) == nil
		})
		waitFor(t, 3*time.Second, "mixer stream drained after the suspend", func() bool { return activePlaybacks(d) == 0 })
		if d.bluetoothReceivingAudio(resumeTestAddress) {
			t.Fatal("a suspended source still reports receipts")
		}
		checkA2DPOwnership(t, d, sink, nil)

		// The source closed and reconfigured the stream, then started it on the
		// new object.
		sink.remove(prev)
		sink.configure(next)
		sink.start(next)
		stream = waitStreamOn(t, d, next, "stream on the replacement transport")
		play = feedSource(t, sink, next, frames)
		waitAudible(t, d, "replacement transport")
		if n := sink.acquiredFrom(next); n != 1 {
			t.Fatalf("%s acquired %d time(s), want 1", next, n)
		}
		checkA2DPOwnership(t, d, sink, stream)
	}
	if n := activePlaybacks(d); n != 1 {
		t.Fatalf("%d Bluetooth playback stream(s) after two cycles, want 1", n)
	}
}

// TestA2DPResumeWhenTheSuspendWasNotObserved: the watcher never saw the suspend
// (only the new pending transport). The installed stream on the vanished
// transport must still be replaced, released exactly once, and its reader
// woken and ended.
func TestA2DPResumeWhenTheSuspendWasNotObserved(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	frames := sbcTestFrames(t)
	connectResumeSource(sink)

	const fd0, fd1 = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0", "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd1"
	sink.configure(fd0)
	sink.start(fd0)
	old := waitStreamOn(t, d, fd0, "stream on fd0")
	play := feedSource(t, sink, fd0, frames)
	waitAudible(t, d, "fd0")

	play.halt()
	sink.suspend(fd0, false)
	sink.remove(fd0)
	sink.configure(fd1)
	sink.start(fd1)
	stream := waitStreamOn(t, d, fd1, "stream on fd1")
	feedSource(t, sink, fd1, frames)
	waitAudible(t, d, "fd1")
	if !old.stopped() {
		t.Fatal("the replaced stream is still running")
	}
	checkA2DPOwnership(t, d, sink, stream)

	// A late stop from the superseded stream (its reader, a panic recovery, a
	// stale timer) cannot touch the newer stream or its ownership.
	old.stop()
	old.stopSelf()
	if installedA2DPStream(d) != stream || stream.stopped() {
		t.Fatal("a stale stream's stop ended the current stream")
	}
	checkA2DPOwnership(t, d, sink, stream)
}

// TestA2DPResumeOnTheSameTransport: a source that suspends and starts again
// without reconfiguring keeps its transport object. With the suspend observed
// the stream is released and the same path acquired again; with it coalesced
// away, the pending transport alone must trigger a re-acquire, and the
// superseded handle's release must not end the new ownership of the same path.
func TestA2DPResumeOnTheSameTransport(t *testing.T) {
	for _, observed := range []bool{true, false} {
		name := "suspend observed"
		if !observed {
			name = "suspend coalesced"
		}
		t.Run(name, func(t *testing.T) {
			sink := newFakeA2DPSource(t)
			d, _ := startA2DPSinkDaemon(t, sink)
			frames := sbcTestFrames(t)
			connectResumeSource(sink)

			const fd0 = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0"
			sink.configure(fd0)
			sink.start(fd0)
			old := waitStreamOn(t, d, fd0, "first stream")
			play := feedSource(t, sink, fd0, frames)
			waitAudible(t, d, "first stream")

			play.halt()
			sink.suspend(fd0, observed)
			if observed {
				waitFor(t, 3*time.Second, "stream ended after the suspend", func() bool {
					return installedA2DPStream(d) == nil
				})
			}
			sink.start(fd0)
			var stream *a2dpStream
			waitFor(t, 3*time.Second, "a new stream on the same transport", func() bool {
				stream = installedA2DPStream(d)
				return stream != nil && stream != old && stream.transport.Path == fd0
			})
			feedSource(t, sink, fd0, frames)
			waitAudible(t, d, "resumed stream")
			if n := sink.acquiredFrom(fd0); n != 2 {
				t.Fatalf("fd0 acquired %d time(s), want 2", n)
			}
			checkA2DPOwnership(t, d, sink, stream)
		})
	}
}

// TestA2DPPausedWithoutNewTransportStaysPaused: a suspend with no following
// start leaves the source paused: no stream, no receipts, no acquire attempt
// that would resume the source, and the transport released once.
func TestA2DPPausedWithoutNewTransportStaysPaused(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	frames := sbcTestFrames(t)
	connectResumeSource(sink)

	const fd0 = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0"
	sink.configure(fd0)
	sink.start(fd0)
	waitStreamOn(t, d, fd0, "stream")
	play := feedSource(t, sink, fd0, frames)
	waitAudible(t, d, "stream")
	play.halt()
	sink.suspend(fd0, true)
	waitFor(t, 3*time.Second, "stream ended", func() bool { return installedA2DPStream(d) == nil })

	// Unrelated media updates while paused do not resurrect a stream.
	sink.SetMedia(bluetooth.MediaState{Present: true, DeviceAddress: resumeTestAddress, DeviceName: "Test Phone", Title: "next"})
	time.Sleep(100 * time.Millisecond)
	if installedA2DPStream(d) != nil || d.bluetoothReceivingAudio(resumeTestAddress) {
		t.Fatal("a paused source has a stream or receipts")
	}
	if n := sink.acquiredFrom(fd0); n != 1 {
		t.Fatalf("fd0 acquired %d time(s) while paused, want 1", n)
	}
	checkA2DPOwnership(t, d, sink, nil)
}

// TestA2DPStaleTransportEventKeepsTheHealthyStream: a pending event for the
// transport the installed stream still owns (an event from before our own
// Acquire) is refused by BlueZ and must leave the stream alone.
func TestA2DPStaleTransportEventKeepsTheHealthyStream(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	connectResumeSource(sink)

	const fd0 = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0"
	sink.configure(fd0)
	sink.start(fd0)
	stream := waitStreamOn(t, d, fd0, "stream")
	sink.SimulateTransport(fd0, "pending")
	sink.SimulateTransport(fd0, "active")
	time.Sleep(100 * time.Millisecond)
	if installedA2DPStream(d) != stream || stream.stopped() {
		t.Fatal("a stale transport event replaced the healthy stream")
	}
	checkA2DPOwnership(t, d, sink, stream)
}

// TestA2DPShutdownDuringTransportSwap: the daemon stops while the replacement
// transport's Acquire is in flight and BlueZ answers only afterwards. Both the
// old and the late handle end released exactly once with their descriptors
// closed, and no reader survives.
func TestA2DPShutdownDuringTransportSwap(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, stop := startA2DPSinkDaemon(t, sink)
	connectResumeSource(sink)

	const fd0, fd1 = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0", "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd1"
	sink.configure(fd0)
	sink.start(fd0)
	waitStreamOn(t, d, fd0, "stream on fd0")

	gate, entered := make(chan struct{}), make(chan struct{})
	sink.mu.Lock()
	sink.gate, sink.entered = gate, entered
	sink.mu.Unlock()
	sink.suspend(fd0, false)
	sink.remove(fd0)
	sink.configure(fd1)
	sink.start(fd1)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the replacement acquire never started")
	}
	stop()
	close(gate)
	waitFor(t, 3*time.Second, "late handle settled", func() bool {
		for _, h := range sink.snapshot() {
			if h.releases != 1 || !fileClosed(h.t.File) {
				return false
			}
		}
		return sink.acquiredFrom(fd1) == 1
	})
	if s := installedA2DPStream(d); s != nil {
		t.Fatalf("a stream on %s is installed after shutdown", s.transport.Path)
	}
	waitFor(t, 3*time.Second, "no reader after shutdown", func() bool { return a2dpReaders() == 0 })
	for _, h := range sink.snapshot() {
		if strings.HasSuffix(h.t.Path, "fd1") && !h.endedOwnership {
			t.Fatal("the late fd1 handle was not given back to BlueZ")
		}
	}
}
