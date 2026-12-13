package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"capsulad/internal/audio"
	"capsulad/internal/backend"
	"capsulad/internal/bluetooth"
	"capsulad/internal/routing"
	"capsulad/internal/sbc"
)

// initBluetoothAudio chooses the audio owner for A2DP. The native endpoint
// gives the framework the stream fd and bypasses PulseAudio's bluez5 source,
// loopback and volume coupling. PulseAudio keeps owning app playback and the
// microphones. It runs before adapter power/pairability settings so the sink
// profile exists before anything can accept a connection, and falls back to
// the PA route so Bluetooth still works when registration fails.
func (d *Daemon) initBluetoothAudio() {
	if err := d.prepareBluetoothAudio(); err != nil {
		d.logs.Warnf("bluetooth", "", "audio owner: %v", err)
	}
}

// ensureBluetoothAdvertisement makes the sink profile available before a
// source is allowed to connect. It is idempotent: an already registered
// endpoint or a running PulseAudio owner is left untouched so applying the
// pairing setting never tears down a working audio path.
func (d *Daemon) ensureBluetoothAdvertisement() error {
	if d.bt == nil || d.dev.Platform() == backend.PlatformSimulator {
		return nil
	}
	if d.bluetoothAudioReady() {
		return nil
	}
	return d.prepareBluetoothAudio()
}

// bluetoothAudioReady reports whether some audio-source profile is actually
// advertised right now. A native claim alone is not enough: after a BlueZ
// restart or adapter power cycle the endpoint registration is gone, so the
// manager's generation-scoped SinkRegistered answer decides. A failed
// registration therefore never looks ready.
func (d *Daemon) bluetoothAudioReady() bool {
	if d.bt == nil {
		return false
	}
	if d.dev != nil && d.dev.Platform() == backend.PlatformSimulator {
		// The simulator's in-memory adapter has no audio-profile owner to
		// prepare; do not probe the host's PulseAudio for it.
		return true
	}
	if registrar, ok := d.bt.(bluetooth.A2DPRegistrar); ok && registrar.SinkRegistered() {
		return true
	}
	if d.bluetoothNative() {
		return false
	}
	return pulseBluetoothModulesLoaded()
}

// prepareBluetoothAudio registers the A2DP sink endpoint or, when that is not
// possible, loads PulseAudio's bluez5 discovery so the adapter still advertises
// an audio sink. It reports whether some audio-source profile is advertised.
//
// Ordering matters: the endpoint is registered before PulseAudio's competing
// endpoints are removed, so the adapter advertises an Audio Sink at every
// point of the switch. A source PulseAudio is actively streaming keeps that
// route; a loaded PulseAudio stack that is not carrying audio is retired as soon
// as our endpoint is armed, so the next connection cannot land on its Headset
// endpoint. Either way the next incoming connection finds the registered sink.
func (d *Daemon) prepareBluetoothAudio() error {
	if d.bt == nil || d.dev.Platform() == backend.PlatformSimulator {
		return nil
	}
	btOwnerMu.Lock()
	defer btOwnerMu.Unlock()
	sink, ok := d.bt.(bluetooth.A2DPSink)
	if !ok {
		return d.ensurePulseBluetoothModules()
	}
	registrar, hasRegistrar := d.bt.(bluetooth.A2DPRegistrar)
	if hasRegistrar && registrar.SinkRegistered() {
		// The sink is advertised. Do not take ownership from a source
		// PulseAudio is actively streaming; otherwise retire its idle module
		// set and own the sink, so the next connection is native.
		if d.bluetoothSourceConnected() {
			// A source's audio route belongs to the source for as long as it is
			// connected, paused included. Retiring the PulseAudio route of a
			// paused source tears down its transport, and the resume then has to
			// renegotiate A2DP mid-playback, which is heard as a freeze. The
			// switch completes on disconnect, when no route is in use.
			return nil
		}
		if pulseBluetoothModulesLoaded() {
			d.logs.Infof("bluetooth", "", "retiring PulseAudio Bluetooth discovery: the native sink is armed and no source is connected")
			d.unloadPulseBluetoothModules()
		}
		d.setBluetoothNative(true)
		return nil
	}
	// An endpoint that was armed before but is no longer is not ready; drop
	// the stale native claim instead of advertising a profile BlueZ lost.
	d.setBluetoothNative(false)

	ctx, cancel := context.WithTimeout(d.ctx, 10*time.Second)
	defer cancel()
	if err := sink.RegisterA2DPSink(ctx); err != nil {
		d.logs.Warnf("bluetooth", "", "native A2DP endpoint unavailable: %v; using PulseAudio routing", err)
		return d.ensurePulseBluetoothModules()
	}
	if hasRegistrar && !registrar.SinkRegistered() {
		// Registration returned without leaving the endpoint armed for the
		// current adapter generation; the sink is not advertised.
		d.logs.Warnf("bluetooth", "", "A2DP endpoint registration did not arm; using PulseAudio routing")
		return d.ensurePulseBluetoothModules()
	}
	if d.pulseKeepsBluetoothSource() {
		// The endpoint is now advertised for future connections, but the
		// connected source keeps its working PulseAudio route.
		d.logs.Infof("bluetooth", "", "native A2DP sink registered; PulseAudio keeps the connected source until it disconnects")
		return nil
	}
	d.unloadPulseBluetoothModules()
	d.setBluetoothNative(true)
	d.logs.Infof("bluetooth", "", "native A2DP SBC sink endpoint registered")
	return nil
}

// pulseKeepsBluetoothSource reports whether PulseAudio is actively carrying a
// connected source's audio right now. Only that state is worth preserving: a
// loaded module set with nothing running is the narrowband trap, because its
// Headset endpoint stays advertised next to our sink and the next connection can
// land on HFP even though the native sink is armed and idle. Unloading it makes
// the following connection use the native sink.
func (d *Daemon) pulseKeepsBluetoothSource() bool {
	return pulseBluetoothModulesLoaded() && d.bluetoothSourceConnected() && d.pulseStreamsBluetoothSource()
}

// btOwnerMu serializes audio-owner selection. Settings, the watcher and
// connection repair can request it concurrently (for example a source that is
// already connected when the daemon starts); serializing prevents a second
// switch from unloading PulseAudio between registration and owning the sink,
// and prevents the native flag from flapping. It is process-wide because the
// daemon is the single owner of the adapter.
var btOwnerMu sync.Mutex

// bluetoothSourceConnected reports whether a paired device is connected now.
// It is used only to avoid tearing down an existing PulseAudio audio session;
// it is not a readiness poll.
func (d *Daemon) bluetoothSourceConnected() bool {
	if d.bt == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	devices, err := d.bt.PairedDevices(ctx)
	if err != nil {
		return false
	}
	for _, device := range devices {
		if device.Connected {
			return true
		}
	}
	return false
}

// ensureBluetoothSinkRegistered verifies that the native sink is armed for the
// current adapter before an audio profile is requested. A registration BlueZ
// dropped (service restart, adapter power cycle, or a failed startup attempt)
// is repaired here; a healthy registration is left untouched. PulseAudio's
// endpoints are removed only in this repair path, never on a healthy connect.
func (d *Daemon) ensureBluetoothSinkRegistered(ctx context.Context) error {
	btOwnerMu.Lock()
	defer btOwnerMu.Unlock()
	registrar, hasRegistrar := d.bt.(bluetooth.A2DPRegistrar)
	if hasRegistrar && registrar.SinkRegistered() {
		return nil
	}
	sink, ok := d.bt.(bluetooth.A2DPSink)
	if !ok {
		return nil
	}
	d.logs.Infof("bluetooth", "", "A2DP sink is not registered with the current adapter; re-registering")
	if err := sink.RegisterA2DPSink(ctx); err != nil {
		return err
	}
	if hasRegistrar && !registrar.SinkRegistered() {
		return errors.New("A2DP endpoint did not arm after registration")
	}
	// Remove PulseAudio's competing endpoints only after the sink is armed,
	// and never while it is routing the connected source.
	if !d.pulseKeepsBluetoothSource() {
		d.unloadPulseBluetoothModules()
	}
	d.setBluetoothNative(true)
	return nil
}

// bluetoothNative reports whether the framework owns the A2DP sink rather than
// PulseAudio. It is guarded because settings, watcher and connect paths read
// and update the owner concurrently.
func (d *Daemon) bluetoothNative() bool {
	d.btMu.Lock()
	defer d.btMu.Unlock()
	return d.btNative
}

func (d *Daemon) setBluetoothNative(native bool) {
	d.btMu.Lock()
	d.btNative = native
	d.btMu.Unlock()
}

func (d *Daemon) unloadPulseBluetoothModules() {
	out, err := pulseCommand("list", "short", "modules")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[1]
		if strings.Contains(name, "bluez5") || strings.Contains(name, "bluetooth") {
			_ = unloadPulseModule(fields[0])
		}
	}
}

// startBluetoothStream acquires the A2DP transport when no stream is installed:
// a source connected, reported playback, or was reconciled after a coalesced
// event. A single attempt is made; ErrNoTransport means the source is not
// streaming yet and its transport event will try again, so no timer or retry
// loop is involved. An installed stream is left alone here; only a transport
// event can say that its transport stopped being the one the source streams on.
func (d *Daemon) startBluetoothStream(address string) {
	d.acquireBluetoothStream(address, "", "")
}

// onBluetoothTransport applies one usable-transport transition from the
// manager (EventTransport).
//
//   - No usable transport (path empty): the source suspended its stream or the
//     transport object was removed. BlueZ has already dropped this sink's
//     ownership, so the installed stream is ended: its descriptor is closed,
//     which wakes and ends its reader, queued audio drains, and its handle is
//     released. The source stays paused until it starts again.
//   - A usable transport: acquired when nothing is installed. An installed
//     stream on another path, or on the same path that is pending again (a
//     suspend and restart the watcher saw only the end of), no longer carries
//     the source; the new transport is acquired and replaces it.
func (d *Daemon) onBluetoothTransport(address, path, state string) {
	if path == "" {
		d.endSuspendedBluetoothStream()
		return
	}
	d.acquireBluetoothStream(address, path, state)
}

// endSuspendedBluetoothStream ends the installed stream after its transport
// stopped being usable. It does not advance the stream generation: an acquire
// already in flight is for a transport that became usable since and stays
// valid.
func (d *Daemon) endSuspendedBluetoothStream() {
	d.btStreamMu.Lock()
	stream := d.btStream
	d.btStream = nil
	d.btStreamMu.Unlock()
	if stream == nil {
		return
	}
	d.logs.Infof("bluetooth", "", "A2DP transport %s for %s is no longer streaming; releasing it", stream.transportPath(), stream.address)
	stream.stop()
}

// btAcquireRequest is a transport event that arrived while an acquire was in
// flight. It is replayed once that acquire settles, so a transport that became
// usable after the in-flight lookup is not lost.
type btAcquireRequest struct {
	address, path, state string
}

// supersededBy reports whether a usable-transport event means this stream no
// longer reads the transport the source streams on. An empty path is not a
// transport event and never displaces a stream. A pending transport with this
// stream's own path is BlueZ waiting for an Acquire, which it only does after
// dropping the previous owner; should the event be stale, BlueZ refuses the
// Acquire and the stream is kept.
func (s *a2dpStream) supersededBy(path, state string) bool {
	if path == "" {
		return false
	}
	return path != s.transportPath() || state == "pending"
}

// transportPath is the object path of the acquired transport, empty when unknown.
func (s *a2dpStream) transportPath() string {
	if s.transport == nil {
		return ""
	}
	return s.transport.Path
}

func (d *Daemon) acquireBluetoothStream(address, path, state string) {
	sink, ok := d.bt.(bluetooth.A2DPSink)
	if !ok {
		return
	}
	d.btStreamMu.Lock()
	if d.btStreamStart {
		if path != "" {
			d.btStreamAgain = &btAcquireRequest{address: address, path: path, state: state}
		}
		d.btStreamMu.Unlock()
		return
	}
	old := d.btStream
	if old != nil && !old.supersededBy(path, state) {
		d.btStreamMu.Unlock()
		return
	}
	d.btStreamStart = true
	d.btStreamGen++
	gen := d.btStreamGen
	d.btStreamMu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
		transport, err := sink.AcquireA2DP(ctx)
		cancel()
		if err != nil {
			switch {
			case old != nil && errors.Is(err, bluetooth.ErrNoTransport):
				d.logs.Debugf("bluetooth", "", "A2DP transport %s is still owned by the installed stream; keeping it", old.transportPath())
			case !errors.Is(err, bluetooth.ErrNoTransport):
				d.logs.Debugf("bluetooth", "", "A2DP acquire: %v", err)
			}
			d.settleBluetoothAcquire(gen)
			return
		}
		stream := &a2dpStream{d: d, address: address, transport: transport, done: make(chan struct{})}
		if !d.bluetoothGen(gen) {
			// A disconnect or shutdown superseded this acquire while BlueZ
			// answered. The handle is this goroutine's: give it back.
			stream.stop()
			d.settleBluetoothAcquire(gen)
			return
		}
		if err := stream.start(); err != nil {
			stream.stop()
			d.logs.Warnf("bluetooth", "", "A2DP stream for %s: %v", address, err)
			d.settleBluetoothAcquire(gen)
			return
		}
		d.btStreamMu.Lock()
		if d.btStreamGen != gen {
			d.btStreamMu.Unlock()
			// Superseded after the reader started: stop it and release this
			// handle. The release is scoped to the handle, so it cannot end
			// whatever a newer generation acquired.
			stream.stop()
			d.settleBluetoothAcquire(gen)
			return
		}
		if stream.stopped() {
			// The reader already ended the stream (transport failure or a
			// decoder panic on the first packets) and released what it
			// owned. Installing it would leave a dead stream in the slot.
			d.btStreamMu.Unlock()
			d.settleBluetoothAcquire(gen)
			return
		}
		replaced := d.btStream
		d.btStream = stream
		d.btStreamMu.Unlock()
		// A packet can arrive as soon as the reader starts, before the stream
		// is in the slot; its notification was skipped then. Publish the run it
		// already started now that the identity check can see this stream.
		if run := stream.receiveRun.Load(); run != 0 {
			stream.publishReceiveRun(run)
		}
		if replaced != nil {
			// Only this goroutine installs for this generation, so the
			// replaced stream is ended exactly once here (its own stop paths
			// share the same once). Its release is scoped to its handle: when
			// the new handle is for the same object, the old one no longer
			// owns it and nothing is sent to BlueZ for it.
			d.logs.Infof("bluetooth", "", "A2DP transport %s replaces %s for %s", transport.Path, replaced.transportPath(), address)
			replaced.stop()
		}
		d.logs.Infof("bluetooth", "", "A2DP stream started for %s on %s (fd mtu=%d config=%x)", address, transport.Path, transport.ReadMTU, transport.Config)
		d.settleBluetoothAcquire(gen)
	}()
}

// settleBluetoothAcquire ends the acquire of generation gen and replays a
// transport event that arrived while it was in flight.
func (d *Daemon) settleBluetoothAcquire(gen uint64) {
	d.btStreamMu.Lock()
	if d.btStreamGen != gen {
		// A disconnect or shutdown took over; it already cleared the flag.
		d.btStreamMu.Unlock()
		return
	}
	d.btStreamStart = false
	again := d.btStreamAgain
	d.btStreamAgain = nil
	d.btStreamMu.Unlock()
	if again != nil && d.ctx.Err() == nil {
		d.acquireBluetoothStream(again.address, again.path, again.state)
	}
}

func (d *Daemon) bluetoothGen(gen uint64) bool {
	d.btStreamMu.Lock()
	defer d.btStreamMu.Unlock()
	return d.btStreamGen == gen
}

func (d *Daemon) stopBluetoothStream() {
	d.stopBluetoothStreamFor("")
}

// stopBluetoothStreamFor stops the acquired stream only when it belongs to the
// disconnecting source. A second paired device (a phone that connects for the
// call profile, or the user's laptop) leaving must not silence the source that
// is actually streaming: the single-stream sink has no event to reacquire its
// transport until that source pauses or resumes.
func (d *Daemon) stopBluetoothStreamFor(address string) {
	d.btStreamMu.Lock()
	stream := d.btStream
	if stream != nil && address != "" && stream.address != "" && !strings.EqualFold(stream.address, address) {
		d.btStreamMu.Unlock()
		return
	}
	d.btStream = nil
	d.btStreamGen++
	d.btStreamStart = false
	d.btStreamAgain = nil
	d.btStreamMu.Unlock()
	if stream != nil {
		stream.stop()
	}
}

// a2dpStream is one acquired transport plus its persistent decoder and mixer
// stream. The decoder keeps its synthesis history across RTP packets, so there
// are no chunk boundaries and no decoder subprocess. Its mixer stream stays at
// unity trim: the framework mixer owns the single master taper, so a second
// level-dependent gain here would make Bluetooth quieter than every other
// source at the same persisted level.
type a2dpStream struct {
	d         *Daemon
	address   string
	transport *bluetooth.A2DPTransport
	decoder   *sbc.Decoder
	// assembler turns media payloads into whole frames, reassembling
	// fragmented ones; like the decoder it belongs to this stream, so a new
	// stream or configuration starts with no partial frame.
	assembler sbc.A2DPAssembler
	done      chan struct{}

	// lastPacketNS is the monotonic receipt time of the newest transport read.
	// It is evidence that this source is actually sending audio (a source that
	// paused keeps the transport open but stops sending). It belongs to this
	// stream and therefore to this connection: a new source gets a new stream
	// and stop() clears the daemon's current-stream slot, so a stale source's
	// receipts can never answer for another device. A media toggle and the
	// receipt-freshness check consult it; it publishes nothing by itself.
	lastPacketNS atomic.Int64
	// receiveRun is the daemon-wide number of this stream's current receiving
	// run (Daemon.btReceiveRuns), renumbered when a packet follows a silence
	// longer than a2dpReceiptGrace. It lets the Bluetooth manager tell whether
	// the source's own pause report came during the audio it is still
	// receiving (a tail or silence: paused) or before audio that started again
	// (a resume the source did not report: playing). Each new run is also
	// published to the manager so a receipt-only resume reaches WatchState.
	receiveRun atomic.Uint64
	// notifiedRun is the newest receiving run already handed to the manager,
	// so the reader and the post-install check publish it once.
	notifiedRun atomic.Uint64

	playbackMu sync.Mutex
	playback   *audio.Playback
	// playbackEnded is set by stop under playbackMu. A reader still decoding
	// a packet it read before the stop must not open a fresh mixer stream
	// that no stop path would ever close.
	playbackEnded bool

	// Reader-goroutine state: malformed-input accounting for rate-limited
	// reporting.
	decodeErrors   int
	decodeErrLogNS uint64

	stopOnce sync.Once
}

// a2dpReceiptGrace is how recently the acquired transport must have delivered a
// packet for the sink to treat the source as playing. A playing A2DP source
// sends an RTP packet every 20-30 ms, so half a second absorbs scheduler and
// retransmission jitter while still resolving a pause long before the next
// physical tap. It is evidence freshness, not a playback timeout.
const a2dpReceiptGrace = 500 * time.Millisecond

// notePacket records that the transport delivered audio just now. A packet
// after a silence longer than the grace - or the first packet of a stream -
// starts a new receiving run; that transition, not every packet, is what tells
// the manager fresh playback evidence arrived.
func (s *a2dpStream) notePacket() {
	now := int64(s.d.clock.NowNS())
	last := s.lastPacketNS.Swap(now)
	if last == 0 || now < last || now-last > int64(a2dpReceiptGrace) {
		run := s.d.btReceiveRuns.Add(1)
		s.receiveRun.Store(run)
		s.publishReceiveRun(run)
	}
}

// publishReceiveRun publishes one receiving run to the Bluetooth manager that
// owns the source, off the reader goroutine and at most once per run (the CAS
// makes the reader's own call and the post-install check in acquire converge).
// The identity check scopes it to the stream currently installed: a superseded
// stream's late packet (its reader draining after a replacement) cannot
// republish a newer stream's state. A manager that publishes no receipt-backed
// direction (the simulator) simply does not implement the notifier.
func (s *a2dpStream) publishReceiveRun(run uint64) {
	if run == 0 {
		return
	}
	s.d.btStreamMu.Lock()
	current := s.d.btStream == s
	s.d.btStreamMu.Unlock()
	if !current {
		return
	}
	for {
		prev := s.notifiedRun.Load()
		if run <= prev {
			return
		}
		if s.notifiedRun.CompareAndSwap(prev, run) {
			break
		}
	}
	notifier, ok := s.d.bt.(audioRunNotifier)
	if !ok {
		return
	}
	go notifier.NoteAudioRun(s.address, run)
}

// receivingWithin reports whether this stream delivered a packet inside grace.
func (s *a2dpStream) receivingWithin(nowNS uint64, grace time.Duration) bool {
	last := s.lastPacketNS.Load()
	if last == 0 {
		return false
	}
	now := int64(nowNS)
	return now >= last && now-last <= int64(grace)
}

// bluetoothReceivingAudio reports whether the framework-owned sink is actually
// receiving audio for address right now. While this daemon owns the acquired
// transport that receipt is the authoritative playback evidence for a media
// toggle: a source that paused keeps the transport open but stops sending, and
// its MediaPlayer1.Status lags our own command. It is read-only: it never
// publishes or invents playback state, and a failed command leaves it untouched.
// An empty address accepts the current stream.
func (d *Daemon) bluetoothReceivingAudio(address string) bool {
	d.btStreamMu.Lock()
	stream := d.btStream
	d.btStreamMu.Unlock()
	if stream == nil {
		return false
	}
	if address != "" && !strings.EqualFold(stream.address, address) {
		return false
	}
	return stream.receivingWithin(d.clock.NowNS(), a2dpReceiptGrace)
}

// bluetoothReceiveRun reports the receiving run of the framework-owned sink's
// current stream for address: a number that changes whenever audio starts
// again after a silence or on a new stream, and 0 when there is no stream for
// that source or it has received nothing. It is read-only evidence for the
// Bluetooth manager, which records it when the source's AVRCP status changes
// and uses it to scope the republication of a fresh receiving run.
func (d *Daemon) bluetoothReceiveRun(address string) uint64 {
	d.btStreamMu.Lock()
	stream := d.btStream
	d.btStreamMu.Unlock()
	if stream == nil {
		return 0
	}
	if address != "" && !strings.EqualFold(stream.address, address) {
		return 0
	}
	if stream.lastPacketNS.Load() == 0 {
		return 0
	}
	return stream.receiveRun.Load()
}

func (s *a2dpStream) start() error {
	if s.done == nil {
		s.done = make(chan struct{})
	}
	s.decoder = sbc.NewDecoder()
	// The A2DP configuration's octets 2 and 3 are the bitpool range the
	// source agreed to send; frames outside it are malformed.
	if c := s.transport.Config; len(c) == 4 {
		if err := s.decoder.SetBitpoolRange(int(c[2]), int(c[3])); err != nil {
			s.d.logs.Warnf("bluetooth", "", "A2DP configuration %x: %v; only the SBC limits apply", c, err)
		}
	}
	go s.readTransport()
	return nil
}

// stopped reports whether the stream has been stopped by any path.
func (s *a2dpStream) stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// stopSelf ends the stream from its own reader: a transport failure, a
// mixer refusal or a decoder panic. It is the ordinary stop: the release is
// scoped to this stream's own handle, so a stream that was already superseded
// cannot end the newer stream's ownership, even on the same object.
func (s *a2dpStream) stopSelf() {
	s.stop()
}

// a2dpDecodeLogInterval bounds how often malformed-packet reports are logged
// per stream. Errors are counted, not lost: each report carries the count
// since the previous one.
const a2dpDecodeLogInterval = 10 * time.Second

// noteDecodeError counts a malformed packet or frame and logs at most once
// per a2dpDecodeLogInterval, using the monotonic clock.
func (s *a2dpStream) noteDecodeError(err error) {
	s.decodeErrors++
	now := s.d.clock.NowNS()
	if s.decodeErrLogNS != 0 && now-s.decodeErrLogNS < uint64(a2dpDecodeLogInterval) {
		return
	}
	s.d.logs.Warnf("bluetooth", "", "A2DP from %s: %d malformed SBC packet(s) dropped; latest: %v", s.address, s.decodeErrors, err)
	s.decodeErrors = 0
	s.decodeErrLogNS = now
}

// a2dpUnpolledRetry is how long the reader waits before retrying a transport
// that reported EAGAIN. That only happens when the descriptor could not be
// registered with the runtime poller; a pollable transport parks inside Read
// until a packet is ready, so this is a fallback, not the normal cadence.
const a2dpUnpolledRetry = 10 * time.Millisecond

// readTransport moves packets from the acquired transport to the decoder and
// the mixer. AcquireA2DP hands over a non-blocking, poller-registered file, so
// Read parks on the runtime poller between packets and wakes on data, error,
// or Close. Every stop path closes the file, which ends this goroutine
// promptly; a read failure stops the stream itself.
//
// A panic while decoding or handing PCM to the mixer is a bug, but one
// source's packet must not take the daemon down: it is logged once and the
// stream stops through the normal path, which closes the transport, ends the
// mixer stream and releases ownership.
func (s *a2dpStream) readTransport() {
	defer func() {
		if r := recover(); r != nil {
			s.d.logs.Errorf("bluetooth", "", "A2DP stream for %s failed: %v; stopping it", s.address, r)
			s.stopSelf()
		}
	}()
	buf := make([]byte, 4096)
	logged := false
	var retry *time.Timer
	defer func() {
		if retry != nil {
			retry.Stop()
		}
	}()
	for {
		n, err := s.transport.File.Read(buf)
		if n > 0 {
			s.notePacket()
		}
		if n > 0 && !logged {
			logged = true
			s.d.logs.Infof("bluetooth", "", "A2DP first transport packet: %d bytes head=%x", n, buf[:min(n, 16)])
		}
		if err != nil {
			if errors.Is(err, os.ErrClosed) {
				// A stop path closed the transport and owns the teardown
				// (release, mixer stream, slot); there is nothing left for
				// the reader to do.
				return
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				// Unpolled descriptor: wait on one reusable timer.
				if retry == nil {
					retry = time.NewTimer(a2dpUnpolledRetry)
				} else {
					retry.Reset(a2dpUnpolledRetry)
				}
				select {
				case <-s.done:
					return
				case <-retry.C:
				}
				continue
			}
			s.d.logs.Warnf("bluetooth", "", "A2DP transport read for %s: %v", s.address, err)
			s.stopSelf()
			return
		}
		var frames []byte
		var perr error
		if seq, payload, ok := bluetooth.A2DPMediaPayload(buf[:n]); ok {
			frames, perr = s.assembler.Push(seq, payload)
		} else if n > 4 && buf[0] == 0x9c {
			// Not parseable as RTP but starting with an SBC sync word:
			// bare frames, accepted only as whole frames from the first
			// octet. The tail is dropped, never searched for a frame.
			frames, perr = s.assembler.Raw(buf[:n])
		} else {
			continue
		}
		if perr != nil {
			s.noteDecodeError(perr)
		}
		if len(frames) == 0 {
			continue
		}
		pcm, rate, channels, derr := s.decoder.DecodeFrames(frames)
		if len(pcm) > 0 {
			s.play(pcm, rate, channels)
		}
		if derr != nil {
			s.noteDecodeError(derr)
		}
	}
}

func (s *a2dpStream) play(pcm []byte, rate, channels int) {
	if len(pcm) == 0 {
		return
	}
	p, err := s.ensurePlayback(rate, channels)
	if err != nil {
		if !errors.Is(err, errA2DPStreamStopped) {
			s.d.logs.Warnf("bluetooth", "", "A2DP playback: %v", err)
		}
		return
	}
	if err := p.Write(pcm); err != nil {
		s.stopSelf()
	}
}

// errA2DPStreamStopped reports PCM decoded after the stream was stopped.
var errA2DPStreamStopped = errors.New("A2DP stream stopped")

func (s *a2dpStream) ensurePlayback(rate, channels int) (*audio.Playback, error) {
	s.playbackMu.Lock()
	defer s.playbackMu.Unlock()
	if s.playbackEnded {
		return nil, errA2DPStreamStopped
	}
	if s.playback != nil {
		return s.playback, nil
	}
	p, err := s.d.openAppPlayback(routing.SystemAppID, "", "audio.output.speaker",
		backend.AudioFormat{Format: backend.S16LE, RateHz: rate, Channels: channels}, "")
	if err != nil {
		return nil, err
	}
	s.playback = p
	s.d.logs.Infof("bluetooth", "", "A2DP mixer stream opened at %d Hz/%d channels", rate, channels)
	return p, nil
}

// stop ends the stream exactly once, whichever path gets there first: an
// owner (disconnect, suspend, replacement, shutdown) or the reader itself.
// Closing the descriptor wakes a reader parked on the poller, so nothing stays
// parked on a transport BlueZ no longer serves; the mixer stream is
// half-closed, so audio already decoded drains instead of being cut; and the
// handle this stream acquired is released. The release is handle-scoped: if
// the same object was acquired again by a newer stream, BlueZ is not asked to
// release it.
func (s *a2dpStream) stop() {
	s.stopOnce.Do(func() {
		// A stopped or failed stream has no receipt evidence; a later stream
		// must not inherit it.
		s.lastPacketNS.Store(0)
		close(s.done)
		if s.transport != nil {
			_ = s.transport.File.Close()
		}
		s.playbackMu.Lock()
		p := s.playback
		s.playback = nil
		s.playbackEnded = true
		s.playbackMu.Unlock()
		if p != nil {
			p.CloseInput()
		}
		if sink, ok := s.d.bt.(bluetooth.A2DPSink); ok && s.transport != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := sink.ReleaseA2DP(ctx, s.transport); err != nil {
				s.d.logs.Debugf("bluetooth", "", "A2DP release %s: %v", s.transport.Path, err)
			}
			cancel()
		}
		s.d.btStreamMu.Lock()
		if s.d.btStream == s {
			s.d.btStream = nil
		}
		s.d.btStreamMu.Unlock()
	})
}

// --- session verification ----------------------------------------------------
//
// Connecting the audio profiles is a request, not a result: BlueZ answers
// ConnectProfile for a profile the peer merely has registered, and the source
// can still end up on a Headset-only or ACL-only link. The session is therefore
// asserted from the observed transport. The source that opened the link gets
// the first window to set A2DP up itself; when A2DP is still missing the daemon
// asks for that one profile, once per connection, and never disconnects the
// peer: dropping a user's phone off the adapter stops their audio and cannot be
// undone by the daemon.

var (
	// btSessionVerifyDeadline is the source's own window to produce an A2DP
	// transport, counted from the sink being ready for it; the daemon issues no
	// profile request inside it. Healthy setups on this unit measured 156-496
	// ms, so two seconds leaves room for a slow SBC negotiation without making
	// the user wait five seconds for a link the peer is not going to open — the
	// field report is "it recovered a couple of seconds later", which is this
	// deadline. Asking for the profile while a connect is already in flight is
	// refused by BlueZ as busy; that answer is waited out, not reported.
	btSessionVerifyDeadline = 2 * time.Second
	// btSessionRequestDeadline bounds the one A2DP profile request per source,
	// and separately the wait for a connect BlueZ reported already in flight.
	btSessionRequestDeadline = 15 * time.Second
	// btSDPDeadline bounds the wait for a connected peer's first SDP
	// completion, before the peer-first A2DP window starts. A first bond can
	// discover services well after the 2 s transport window; while services
	// are unresolved there is no evidence the peer lacks A2DP, so the media
	// window must not run. If discovery finishes after this budget, the
	// services-resolved link event re-enters this same connection's verdict.
	btSDPDeadline = 10 * time.Second
	// btAVRCPWindow is how long a source with an A2DP transport has to open
	// AVRCP itself before the daemon asks for it once.
	btAVRCPWindow = 2 * time.Second
)

// isProfileInProgress recognizes BlueZ's answer when a connect is already in
// flight on the source: the request is redundant, not failed, and the connect in
// flight decides the link. BlueZ 5.65 words that refusal "br-connection-busy",
// so the manager's ErrProfileBusy is the signal, not the text.
func isProfileInProgress(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, bluetooth.ErrProfileBusy) {
		return true
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "inprogress") || strings.Contains(detail, "in progress") ||
		strings.Contains(detail, "already connected")
}

// isProfileOutcomeUnknown recognizes a request whose local D-Bus deadline
// elapsed. BlueZ does not cancel a connect when the caller stops waiting, so
// the profile may still come up (or fail) after the reply is gone: the answer
// is not a failure verdict, and asking again could only collide with the
// connect bluetoothd still owns.
func isProfileOutcomeUnknown(err error) bool {
	return err != nil && errors.Is(err, context.DeadlineExceeded)
}

// btLinkWait is the outcome of waiting for a source's A2DP transport.
type btLinkWait int

const (
	// btLinkVerified: an A2DP transport is present.
	btLinkVerified btLinkWait = iota
	// btLinkAbsent: the deadline passed without one.
	btLinkAbsent
	// btLinkGone: the source disconnected, or it is not an audio source at all.
	btLinkGone
)

// btSessionRegistry owns one verification per source address and actual
// connection. A verdict for one peer must not be canceled by another peer's
// connect or disconnect, and a watcher resync must not start a new connection
// generation (which would renew that peer's request budget). connected tracks
// the actual link lifecycle; generation advances only on a transition into or
// out of connected. EventResync only ensures the current generation has a
// verdict, so it can judge a coalesced event without granting another attempt.
type btSessionRegistry struct {
	mu         sync.Mutex
	connected  map[string]bool
	generation map[string]uint64
	active     map[string]*btSessionRun
}

type btSessionRun struct {
	cancel           context.CancelFunc
	servicesResolved bool // guarded by the registry mutex
}

func newBTSessionRegistry() *btSessionRegistry {
	return &btSessionRegistry{
		connected:  map[string]bool{},
		generation: map[string]uint64{},
		active:     map[string]*btSessionRun{},
	}
}

func btRegistryKey(address string) string {
	return strings.ToUpper(strings.TrimSpace(address))
}

// connect records an actual connection and returns its generation and whether
// this was a new transition. A duplicate event for the same live link keeps the
// generation, so it cannot renew the request budget.
func (r *btSessionRegistry) connect(address string) (uint64, bool) {
	key := btRegistryKey(address)
	if key == "" {
		return 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connected[key] {
		return r.generation[key], false
	}
	r.connected[key] = true
	r.generation[key]++
	return r.generation[key], true
}

// ensureConnected returns the live generation for a source the manager
// reports connected, treating an unseen source as a connection transition. The
// boolean reports that the source is connected now; unlike connect it is true
// for an already-known live link as well.
func (r *btSessionRegistry) ensureConnected(address string) (uint64, bool) {
	key := btRegistryKey(address)
	if key == "" {
		return 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.connected[key] {
		r.connected[key] = true
		r.generation[key]++
	}
	return r.generation[key], true
}

// disconnect ends a source's connection generation and cancels only its
// pending verification. The returned cancel must be called by the caller
// outside the lock.
func (r *btSessionRegistry) disconnect(address string) context.CancelFunc {
	key := btRegistryKey(address)
	if key == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.connected[key] = false
	r.generation[key]++
	run := r.active[key]
	delete(r.active, key)
	if run == nil {
		return nil
	}
	return run.cancel
}

// begin installs a new run for address, returning the previous run's cancel so
// the caller can stop it after the lock is released.
func (r *btSessionRegistry) begin(address string, run *btSessionRun) context.CancelFunc {
	key := btRegistryKey(address)
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.active[key]
	r.active[key] = run
	if prev == nil {
		return nil
	}
	return prev.cancel
}

// noteServicesResolved hands discovery completion to an active verdict. If
// the verdict has already finished, the watcher starts one instead.
func (r *btSessionRegistry) noteServicesResolved(address string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.active[btRegistryKey(address)]
	if run == nil {
		return false
	}
	run.servicesResolved = true
	return true
}

// finish retires the installed run, unless discovery completed while the
// verifier was giving up on SDP. In that case the same run checks the link
// once more. Both sides of the handoff use the same lock.
func (r *btSessionRegistry) finish(address string, run *btSessionRun, awaitingDiscovery bool) bool {
	key := btRegistryKey(address)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active[key] != run {
		return false
	}
	if awaitingDiscovery && run.servicesResolved {
		run.servicesResolved = false
		return true
	}
	delete(r.active, key)
	return false
}

func (r *btSessionRegistry) hasActive(address string) bool {
	key := btRegistryKey(address)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[key] != nil
}

// current reports whether generation is still the live connection generation
// for address.
func (r *btSessionRegistry) current(address string, generation uint64) bool {
	key := btRegistryKey(address)
	r.mu.Lock()
	defer r.mu.Unlock()
	return key != "" && r.connected[key] && r.generation[key] == generation
}

// dropMissing ends every connection generation the authoritative manager no
// longer reports connected, even when its disconnect event was coalesced away.
// It returns the canceled runs' cancel functions for the caller to invoke
// outside the lock.
func (r *btSessionRegistry) dropMissing(connected map[string]bool) []context.CancelFunc {
	r.mu.Lock()
	var cancels []context.CancelFunc
	for key, live := range r.connected {
		if !live || connected[key] {
			continue
		}
		r.connected[key] = false
		r.generation[key]++
		if run := r.active[key]; run != nil {
			delete(r.active, key)
			cancels = append(cancels, run.cancel)
		}
	}
	r.mu.Unlock()
	return cancels
}

// cancelAll ends every pending verification at daemon shutdown.
func (r *btSessionRegistry) cancelAll() {
	r.mu.Lock()
	runs := make([]*btSessionRun, 0, len(r.active))
	for _, run := range r.active {
		runs = append(runs, run)
	}
	r.active = map[string]*btSessionRun{}
	r.mu.Unlock()
	for _, run := range runs {
		run.cancel()
	}
}

// btSessionGuard bounds the A2DP profile request to one per connection, not one
// per source. A fresh connection is a fresh negotiation and must be allowed to
// ask again — the third reconnect in the field report was refused because the
// previous connection's request was still inside the window, and the source was
// left connected with AVRCP only, which the host then reports as "no audio
// output". Within one connection the attempt stays bounded, so a source that
// keeps refusing A2DP cannot be asked in a loop.
type btSessionGuard struct {
	mu        sync.Mutex
	pending   map[string]bool
	requested map[string]btProfileRequest
}

// btProfileRequest is the last request made for one source and the connection
// generation it belonged to.
type btProfileRequest struct {
	generation uint64
}

func newBTSessionGuard() *btSessionGuard {
	return &btSessionGuard{
		pending:   map[string]bool{},
		requested: map[string]btProfileRequest{},
	}
}

// claimRequest reports whether this connection may ask the source for its A2DP
// profile. A new connection generation always may; within one generation one
// request is the whole budget, regardless of how much time passes. A watcher
// resync at any later time reuses the generation and cannot renew it.
func (g *btSessionGuard) claimRequest(address string, generation uint64, now time.Time) bool {
	return g.claim(btGuardKey(address, ""), generation, now)
}

func (g *btSessionGuard) finishRequest(address string, generation uint64, now time.Time) {
	g.finish(btGuardKey(address, ""), generation, now)
}

// claimAVRCPRequest is the same once-per-connection bound for the AVRCP
// request that follows a source's A2DP transport; it is tracked apart from the
// A2DP request, which the same connection may already have used.
func (g *btSessionGuard) claimAVRCPRequest(address string, generation uint64, now time.Time) bool {
	return g.claim(btGuardKey(address, "avrcp"), generation, now)
}

func (g *btSessionGuard) finishAVRCPRequest(address string, generation uint64, now time.Time) {
	g.finish(btGuardKey(address, "avrcp"), generation, now)
}

func btGuardKey(address, profile string) string {
	key := strings.ToUpper(strings.TrimSpace(address))
	if key == "" || profile == "" {
		return key
	}
	return key + "/" + profile
}

func (g *btSessionGuard) claim(key string, generation uint64, _ time.Time) bool {
	if key == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending[key] {
		return false
	}
	if prev, ok := g.requested[key]; ok && prev.generation == generation {
		return false
	}
	g.pending[key] = true
	return true
}

func (g *btSessionGuard) finish(key string, generation uint64, _ time.Time) {
	if key == "" {
		return
	}
	g.mu.Lock()
	delete(g.pending, key)
	g.requested[key] = btProfileRequest{generation: generation}
	g.mu.Unlock()
}

// awaitBluetoothA2DP waits for the source's audio link to become A2DP until it
// does, the source leaves, or limit passes.
func (d *Daemon) awaitBluetoothA2DP(ctx context.Context, verifier bluetooth.A2DPSession, address string, limit time.Duration) (bluetooth.AudioLink, btLinkWait) {
	return d.awaitBluetoothLink(ctx, verifier, address, limit, bluetooth.AudioLink.A2DP)
}

// awaitBluetoothServices gives a connected peer a separate bounded budget to
// finish its first SDP discovery. The peer-first A2DP window must not run while
// services are unresolved: an empty UUID list then means "not read yet". A
// discovery that completes after this budget is picked up by the
// services-resolved link event, which re-enters the same connection's verdict.
func (d *Daemon) awaitBluetoothServices(ctx context.Context, verifier bluetooth.A2DPSession, address string) btLinkWait {
	link, state := d.awaitBluetoothLink(ctx, verifier, address, btSDPDeadline, func(link bluetooth.AudioLink) bool {
		return !link.ServicesPending
	})
	if state == btLinkAbsent && link.ServicesPending {
		d.logs.Debugf("bluetooth", "", "%s is still resolving its services after %s; its discovery completion will re-enter this connection",
			address, btSDPDeadline)
	}
	return state
}

// awaitBluetoothLink waits until the source's audio link satisfies ready (the
// btLinkVerified outcome), the source leaves, or limit passes.
//
// The wait is signal-driven: the manager's own event stream is the wake-up, and
// each event is one reason to re-read the link. There is no observation
// interval and no periodic object-tree read; the deadline is the only timer.
func (d *Daemon) awaitBluetoothLink(ctx context.Context, verifier bluetooth.A2DPSession, address string, limit time.Duration, ready func(bluetooth.AudioLink) bool) (bluetooth.AudioLink, btLinkWait) {
	var last bluetooth.AudioLink
	// Subscribe before the first read: a transport that appears between the
	// read and the wait is then queued on the watcher instead of being missed.
	// The subscription is scoped to this wait, not to the whole verdict.
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	var events <-chan bluetooth.Event
	if d.bt != nil {
		events = d.bt.Watch(watchCtx)
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	for {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		link, err := verifier.Session(callCtx, address)
		cancel()
		if err != nil {
			d.logs.Debugf("bluetooth", "", "audio link for %s: %v", address, err)
		} else {
			last = link
			switch {
			case !link.Connected:
				return link, btLinkGone
			case link.ServicesPending:
				// The peer's SDP has not completed: its empty UUID list is
				// not a non-audio verdict. Keep observing; BlueZ publishes
				// EventLink when ServicesResolved flips, even when the
				// projected media state is unchanged.
			case !link.AudioSource:
				return link, btLinkGone
			case ready(link):
				return link, btLinkVerified
			}
		}
		select {
		case <-ctx.Done():
			return last, btLinkGone
		case <-deadline.C:
			return last, btLinkAbsent
		case _, ok := <-events:
			if !ok {
				// The manager closed its stream (shutdown): the link cannot
				// change anymore, so the current verdict stands.
				if ctx.Err() != nil {
					return last, btLinkGone
				}
				return last, btLinkAbsent
			}
		}
	}
}

// verifyBluetoothSession asserts that a newly connected source got an A2DP
// transport and repairs the link once when it did not. current reports whether
// this verdict still belongs to the newest connection generation; a newer
// connection, a disconnect and daemon shutdown all invalidate it. The repair is
// additionally capped per connection by the guard. The result is true only
// when a discovery-completion event can usefully re-enter the verdict.
func (d *Daemon) verifyBluetoothSession(ctx context.Context, address string, audioReady <-chan struct{}, guard *btSessionGuard, generation uint64, current func() bool) (awaitingDiscovery bool) {
	verifier, ok := d.bt.(bluetooth.A2DPSession)
	if !ok || strings.TrimSpace(address) == "" {
		return
	}
	// Judge the link after the profile request finished: a setup that is still
	// in flight is not a missing transport.
	select {
	case <-audioReady:
	case <-ctx.Done():
		return
	}
	if state := d.awaitBluetoothServices(ctx, verifier, address); state != btLinkVerified {
		return state == btLinkAbsent
	}
	link, state := d.awaitBluetoothA2DP(ctx, verifier, address, btSessionVerifyDeadline)
	switch state {
	case btLinkVerified:
		d.logs.Debugf("bluetooth", "", "audio link for %s is A2DP (%s)", address, link)
		d.ensureBluetoothAVRCP(ctx, verifier, address, guard, generation, current)
		return
	case btLinkGone:
		return
	}
	if link.ServicesPending {
		// The peer's SDP did not complete inside the window. This is still
		// not evidence that it lacks A2DP, so it is not a reason to ask for
		// the profile: the peer has not told BlueZ what it supports yet.
		d.logs.Debugf("bluetooth", "", "%s is still resolving its services (%s); not requesting its A2DP profile",
			address, link)
		return true
	}
	profiles := strings.Join(link.ProfilesUp(), ",")
	advertised := strings.Join(link.Advertised, ",")
	if advertised == "" {
		advertised = "none"
	}
	if !current() {
		return
	}
	now := time.Now()
	if !guard.claimRequest(address, generation, now) {
		d.logs.Warnf("bluetooth", "", "%s is connected without an A2DP transport (profiles up: %s; peer advertises: %s); the A2DP profile was already requested for this connection, not repeating",
			address, profiles, advertised)
		return
	}
	d.logs.Warnf("bluetooth", "", "%s is connected without an A2DP transport (profiles up: %s; peer advertises: %s); requesting its A2DP source profile",
		address, profiles, advertised)
	// Derived from the verification context, not the daemon's: a newer
	// connection generation (stopVerify) or daemon shutdown must abort the
	// request instead of asking a source the user just disconnected.
	requestCtx, cancel := context.WithTimeout(ctx, btSessionRequestDeadline)
	err := verifier.RequestA2DPProfile(requestCtx, address)
	cancel()
	guard.finishRequest(address, generation, time.Now())
	if err != nil {
		if ctx.Err() != nil {
			// The verdict was superseded or the daemon is shutting down; the
			// request context was canceled, not the remote request.
			return
		}
		if errors.Is(err, bluetooth.ErrNoSource) {
			// The source left between the verdict's read and the request; the
			// fresh object tree refused the stale target.
			d.logs.Debugf("bluetooth", "", "A2DP profile for %s: the source is no longer connected; not requesting it", address)
			return
		}
		if !isProfileInProgress(err) && !isProfileOutcomeUnknown(err) {
			d.logs.Warnf("bluetooth", "", "A2DP profile request for %s failed: %v; the source stays connected", address, err)
			return
		}
		outcome := "a connect is already in flight"
		if !isProfileInProgress(err) {
			outcome = "the request timed out locally, so its outcome is unknown"
		}
		if d.awaitBluetoothA2DPOutcome(ctx, verifier, address, err, outcome) {
			d.ensureBluetoothAVRCP(ctx, verifier, address, guard, generation, current)
		}
		return
	}
	d.logs.Infof("bluetooth", "", "A2DP profile requested for %s; the source stays connected", address)
	// BlueZ answers the request before AVDTP finishes: AVRCP may only follow
	// the transport itself, never the reply.
	link, state = d.awaitBluetoothA2DP(ctx, verifier, address, btSessionRequestDeadline)
	switch state {
	case btLinkVerified:
		d.logs.Infof("bluetooth", "", "audio link for %s is A2DP (%s)", address, link)
		d.ensureBluetoothAVRCP(ctx, verifier, address, guard, generation, current)
	case btLinkAbsent:
		d.logs.Warnf("bluetooth", "", "%s still has no A2DP transport after the request (profiles up: %s); not repeating it, the source stays connected",
			address, strings.Join(link.ProfilesUp(), ","))
	}
	return false
}

// awaitBluetoothA2DPOutcome observes a request whose immediate answer does not
// decide the link: BlueZ reported a connect already in flight, or the local
// D-Bus deadline elapsed while bluetoothd still owns the connect. Asking again
// could only be refused busy and would be a duplicate request, so the outcome
// is observed until the transport appears or the bounded wait ends. It reports
// whether the link became A2DP.
func (d *Daemon) awaitBluetoothA2DPOutcome(ctx context.Context, verifier bluetooth.A2DPSession, address string, reason error, outcome string) bool {
	d.logs.Infof("bluetooth", "", "A2DP profile for %s: %s (%v); waiting for the transport instead of asking again",
		address, outcome, reason)
	link, state := d.awaitBluetoothA2DP(ctx, verifier, address, btSessionRequestDeadline)
	switch state {
	case btLinkVerified:
		d.logs.Infof("bluetooth", "", "audio link for %s is A2DP (%s)", address, link)
		return true
	case btLinkAbsent:
		advertised := strings.Join(link.Advertised, ",")
		if advertised == "" {
			advertised = "none"
		}
		d.logs.Warnf("bluetooth", "", "%s still has no A2DP transport after %s (profiles up: %s; peer advertises: %s); not repeating the request, the source stays connected",
			address, outcome, strings.Join(link.ProfilesUp(), ","), advertised)
	}
	return false
}

// ensureBluetoothAVRCP brings AVRCP up behind a source's A2DP transport when
// nothing else will. It runs only once the transport exists, on every path that
// reaches one: the source's own setup, the daemon's A2DP request, and a connect
// that was already in flight. Ordering it strictly after A2DP is the point: the
// AVDTP channel then holds the link, so a refused AVRCP connect costs media
// commands, never the link or the audio, and the request cannot compete with
// the A2DP setup for BlueZ's single per-device connect.
//
// The source gets btAVRCPWindow to open AVRCP itself; its player appearing ends
// the wait early. bluetoothd on the stock firmware runs only its a2dp and avrcp
// plugins, so no BlueZ policy connects AVRCP after A2DP, and a source that
// leaves it closed (observed on a connected iPhone after a daemon restart)
// would never get media commands. The request is once per connection, guarded
// by the same generation as the A2DP request; a busy device is waited out, not
// asked again.
func (d *Daemon) ensureBluetoothAVRCP(ctx context.Context, verifier bluetooth.A2DPSession, address string, guard *btSessionGuard, generation uint64, current func() bool) {
	// The PulseAudio fallback owns its own A2DP-then-AVRCP sequence
	// (ConnectAudio). Requesting AVRCP here as well would race that request;
	// let the fallback's one attempt stand.
	if !d.bluetoothNative() {
		return
	}
	_, state := d.awaitBluetoothLink(ctx, verifier, address, btAVRCPWindow, avrcpConfirmed)
	if state != btLinkAbsent {
		return
	}
	// Re-read at the deadline: BlueZ signals nothing when an AVCTP connect
	// starts, so the last event-driven read can miss a source that is
	// connecting.
	link, ok := d.readBluetoothLink(ctx, verifier, address)
	if !ok || !avrcpTargetReady(link) {
		return
	}
	if link.AVRCP {
		return
	}
	if link.AVRCPControl {
		// MediaControl1.Connected only says an AVCTP connect started. It may
		// still be in flight, or it may have failed silently by clearing the
		// flag. Give it bounded time to reach a real session (MediaPlayer1)
		// or to fail; requesting now would compete with a connect BlueZ
		// already owns.
		link, state = d.awaitBluetoothLink(ctx, verifier, address, btSessionRequestDeadline, avrcpSettled)
		switch state {
		case btLinkGone:
			return
		case btLinkVerified:
			if link.AVRCP {
				d.logs.Debugf("bluetooth", "", "AVRCP for %s came up on the source's own connect (%s)", address, link)
				return
			}
			// The provisional control session closed without producing a
			// player. Re-read once more so the request target is current.
			link, ok = d.readBluetoothLink(ctx, verifier, address)
			if !ok || !avrcpTargetReady(link) {
				return
			}
			if link.AVRCPControl {
				d.logs.Debugf("bluetooth", "", "AVRCP for %s is connecting again (%s); not requesting it", address, link)
				return
			}
		default: // btLinkAbsent: still provisional at the bound
			d.logs.Infof("bluetooth", "", "AVRCP for %s is still connecting at the bound (%s); not requesting it, A2DP audio continues",
				address, link)
			return
		}
	}
	if link.AVRCP {
		return
	}
	if !current() {
		return
	}
	if !guard.claimAVRCPRequest(address, generation, time.Now()) {
		d.logs.Debugf("bluetooth", "", "%s has no AVRCP; it was already requested for this connection, not repeating", address)
		return
	}
	d.logs.Infof("bluetooth", "", "%s has A2DP but no AVRCP (%s); requesting its AVRCP profile", address, link)
	requestCtx, cancel := context.WithTimeout(ctx, btSessionRequestDeadline)
	err := verifier.RequestAVRCPProfile(requestCtx, address)
	cancel()
	guard.finishAVRCPRequest(address, generation, time.Now())
	switch {
	case err == nil:
		d.logs.Infof("bluetooth", "", "AVRCP profile requested for %s", address)
	case isProfileInProgress(err):
		d.logs.Infof("bluetooth", "", "AVRCP for %s: a connect is already in flight (%v); waiting for its outcome", address, err)
		if link, state := d.awaitBluetoothLink(ctx, verifier, address, btSessionRequestDeadline, avrcpConfirmed); state == btLinkAbsent {
			d.logs.Warnf("bluetooth", "", "AVRCP for %s is still not up after the connect in flight (%s); not repeating the request, A2DP audio continues",
				address, link)
		}
	case isProfileOutcomeUnknown(err):
		// A local D-Bus deadline does not cancel the AVCTP connect and is not
		// a refusal: observe the outcome without asking again.
		d.logs.Infof("bluetooth", "", "AVRCP for %s: the request timed out locally, so its outcome is unknown; waiting for it", address)
		if link, state := d.awaitBluetoothLink(ctx, verifier, address, btSessionRequestDeadline, avrcpConfirmed); state == btLinkAbsent {
			d.logs.Warnf("bluetooth", "", "AVRCP for %s is still not up after the local timeout (%s); not repeating the request, A2DP audio continues",
				address, link)
		}
	case errors.Is(err, bluetooth.ErrNoSource), errors.Is(err, bluetooth.ErrNoTransport):
		// The fresh object tree found the source gone or its A2DP transport
		// removed between the read and the request; there is nothing safe to
		// request against.
		d.logs.Debugf("bluetooth", "", "AVRCP for %s: its link changed before the request (%v); not requesting it", address, err)
	default:
		d.logs.Warnf("bluetooth", "", "AVRCP profile request for %s failed: %v; the source stays connected and its A2DP audio continues without media commands",
			address, err)
	}
}

// readBluetoothLink reads one source's link with the short timeout every
// verdict uses. ok is false when the read failed.
func (d *Daemon) readBluetoothLink(ctx context.Context, verifier bluetooth.A2DPSession, address string) (bluetooth.AudioLink, bool) {
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	link, err := verifier.Session(callCtx, address)
	if err != nil {
		d.logs.Debugf("bluetooth", "", "audio link for %s: %v", address, err)
		return link, false
	}
	return link, true
}

// avrcpTargetReady reports whether an AVRCP request is still meaningful: the
// source is connected with audio, and its A2DP transport is still present (the
// request itself re-checks the same peer on a fresh tree).
func avrcpTargetReady(link bluetooth.AudioLink) bool {
	return link.Connected && !link.ServicesPending && link.AudioSource && link.A2DP()
}

// avrcpConfirmed reports a completed AVRCP session: the source's player exists.
func avrcpConfirmed(link bluetooth.AudioLink) bool { return link.AVRCP }

// avrcpSettled reports that a provisional AVRCP control session reached a
// verdict: either the source's player exists, or the AVCTP connect that set
// MediaControl1.Connected has closed without one (a failure, not a session
// still in flight).
func avrcpSettled(link bluetooth.AudioLink) bool { return link.AVRCP || !link.AVRCPControl }
