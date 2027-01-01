// Package audio implements the framework-owned PCM mixer, capture fan-out,
// automatic ducking and the app microphone watchdog.
//
// One physical source is captured once and fanned out into bounded per-client
// queues; slow consumers receive discontinuity information instead of stalling
// hardware capture. Playback streams are independent and mixed at 48 kHz
// stereo S16LE.
//
// Application capture additionally passes through a bounded 16 kHz mono DSP
// chain (rumble high-pass, conservative spectral noise suppression, peak
// limiter). The same declared processed tap feeds framework wakeword
// enrollment and inference, so training and detection share one policy; an
// explicit raw app capture remains available separately. See dsp.go.
package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

const (
	mixFrameMS = 10
	// playbackQueue bounds the chunks in flight between a writer and the
	// mixer; playbackQueueMS bounds the audio they hold. 750 ms keeps the
	// radio's 500 ms pacing cushion plus one 200 ms chunk clear of the bound
	// and gives a real-time producer (Bluetooth A2DP) at least the headroom
	// the count-only queue gave it across a frozen mixer (the microphone cue).
	// Writers block beyond either bound.
	playbackQueue   = 32
	playbackQueueMS = 750
	// maxPlaybackQueueBytes caps the queue for high-rate, many-channel or
	// float formats, so one stream never queues more than 1 MiB of PCM.
	maxPlaybackQueueBytes = 1 << 20
	// maxPlaybackRateHz and maxPlaybackChannels bound the input formats the
	// mixer accepts, so the queue and resampler bounds are bounded in bytes.
	maxPlaybackRateHz   = 384000
	maxPlaybackChannels = 8
	// The capture event channel must hold the one-second pre-roll, which is
	// emitted synchronously before the RPC reader starts: captureLoop produces
	// 20 ms chunks, so the window is at most 50 chunks plus the Started event.
	// A smaller queue would silently truncate the pre-roll; live overflow is
	// still bounded and reported as CLIENT_TOO_SLOW.
	captureQueue    = 64
	progressPeriod  = 250 * time.Millisecond
	prerollMS       = 1000
	maxPlaybackItem = 1 << 20

	// maxPlaybackStreamsPerApp bounds one app's concurrent playback width.
	// Together with the per-app ceiling it makes the master volume a structural
	// limit on what a single app can contribute, and it bounds mixer cost per
	// tick on the A35.
	maxPlaybackStreamsPerApp = 4

	// Soft limiter on the master bus. The threshold leaves a little headroom
	// before full scale; the attack window holds the detected peak, and the
	// release is an envelope time constant.
	limiterThreshold = 0.95
	limiterAttackMS  = 5
	limiterReleaseMS = 150

	// masterTaperRangeDB is the attenuation at the quietest non-zero master
	// position. The persisted [0,1] value is a control position, so the mixer
	// maps it to gain with a constant number of decibels per position step
	// instead of treating the position itself as an amplitude.
	masterTaperRangeDB = 60.0
)

// MasterVolumeGain maps the persisted master-volume position to the mixer's
// linear gain. The position is not an amplitude: it is exponential in
// amplitude and linear in decibels across a 60 dB range, so 5% is about
// -57 dBFS, 50% about -30 dBFS and 100% unity. Zero is exact silence and one
// is exact unity. An app observes the position through GetAudioState; the
// canonical mixer applies this gain, and it is recomputed on a volume change
// rather than in the per-sample or per-tick path. The PulseAudio Bluetooth
// fallback calls the same helper because that route bypasses the mixer.
func MasterVolumeGain(level float64) float64 {
	level = clamp01(level)
	if level <= 0 || math.IsNaN(level) {
		return 0
	}
	if level >= 1 {
		return 1
	}
	return math.Pow(10, masterTaperRangeDB*(level-1)/20)
}

// StockFatVolumeGain reproduces the Capsule-14 voice-agent's master sink
// taper. The firmware converts integer slider percentages through this table,
// truncates the resulting PulseAudio percentage, and sets pa_volume_t. Pulse
// applies that volume cubically; the mixer applies the equivalent PCM gain.
func StockFatVolumeGain(level float64) float64 {
	level = clamp01(level)
	if level <= 0 || math.IsNaN(level) {
		return 0
	}
	if level >= 1 {
		return 1
	}
	level = math.Round(level*100) / 100
	points := [...]struct{ position, volume float64 }{
		{0, 0}, {0.0833, 0.1333}, {0.1667, 0.2067}, {0.25, 0.255},
		{0.3333, 0.3033}, {0.4167, 0.36}, {0.5, 0.41}, {0.5833, 0.4683},
		{0.6667, 0.56}, {0.75, 0.65}, {0.8633, 0.75}, {0.9167, 0.8751}, {1, 1},
	}
	for i := 1; i < len(points); i++ {
		if level <= points[i].position {
			a, b := points[i-1], points[i]
			volume := a.volume + (b.volume-a.volume)*(level-a.position)/(b.position-a.position)
			percent := int(volume * 100)
			paVolume := float64(percent*65536/100) / 65536
			return paVolume * paVolume * paVolume
		}
	}
	return 1
}

// ErrPlaybackLimit reports that the app already holds
// maxPlaybackStreamsPerApp concurrent playback streams. The media service maps
// it to RESOURCE_EXHAUSTED; other open errors remain precondition failures.
var ErrPlaybackLimit = errors.New("concurrent playback stream limit reached")

type Options struct {
	// OutputFormat is the mixer's production playback format. The zero value
	// falls back to the backend's PlaybackFormat so a caller that does not
	// select a profile keeps the previous behaviour.
	OutputFormat backend.AudioFormat
	// StockVolumeCurve selects the Fat stock PulseAudio taper instead of the
	// default 60 dB taper. The persisted value remains a control position.
	StockVolumeCurve bool
	// IndicationActive reports whether an app currently shows a qualifying
	// visible ring/segment indication.
	IndicationActive func(appID string) bool
	// IndicationCue delivers the audible half of the microphone indication. It
	// is called once when a supervised application opens a capture and must
	// return only after the mixer has consumed and drained the cue to the
	// output sink. It returns an error when an audible cue cannot be
	// guaranteed (no output, zero master volume, mute, or a failed stream). A
	// nil hook denies app captures: silence is never an implicit microphone
	// indication.
	IndicationCue func(appID string) error
	// IndicationWaitMS bounds how long capture admission waits for a
	// just-opened presentation to reach the physical output. The Fat ring
	// proof is only ready after the output loop writes the first frame, so an
	// immediate check rejects a valid indication that is one tick old. Zero
	// keeps the immediate check for callers that do not need the grace.
	IndicationWaitMS int
	// DefaultAssistantEligible checks the configured assistant and absence of
	// an overriding role capture together. A nil hook denies guarded capture.
	DefaultAssistantEligible func(appID string) bool
	WatchdogGraceMS          int
	WatchdogPollMS           int
	DuckGain                 float64
	DuckFadeMS               int
	// CaptureDSP applies the bounded framework capture cleanup to application
	// capture, wakeword inference and enrollment. The zero value is
	// deliberately conservative because the Rockchip capture source (`speex`)
	// is already processed by the vendor firmware.
	CaptureDSP CaptureDSPOptions
}

type Started struct {
	StreamID      string
	Format        backend.AudioFormat
	WatchdogMS    uint32
	ProcessingTap string // empty for the physical/raw tap
}

type Chunk struct {
	Sequence      uint64
	FirstFrame    uint64
	MonotonicNS   uint64
	Frames        uint32
	PCM           []byte
	Discontinuity bool
	DroppedFrames uint64
	// ProcessingTap identifies the producer of PCM. Empty means the physical
	// (vendor-processed `speex`) capture is passed through unchanged.
	ProcessingTap string
}

type Notice struct{ Code, Detail string }

type CaptureEvent struct {
	Started *Started
	Chunk   *Chunk
	Notice  *Notice
}

type Progress struct {
	FramesPlayed uint64
	FramesQueued uint64
}

type PlaybackEvent struct {
	Started  *Started
	Progress *Progress
	Notice   *Notice
}

type Manager struct {
	ctx    context.Context
	cancel context.CancelFunc
	clock  *ids.Clock
	logs   *logbus.Bus
	dev    backend.AudioDevice
	opts   Options
	out    backend.AudioFormat

	// muteMu orders hardware transitions and startup reconciliation without
	// blocking admission checks on the potentially slow hardware operation.
	muteMu         sync.Mutex
	mu             sync.Mutex
	started        bool
	muteGeneration uint64
	volume         float64 // persisted control position, [0,1]
	masterGain     float64 // taper(volume), cached so the mix loop never computes pow
	muted          bool
	hardwareMute   bool
	controlChange  chan struct{}
	playbacks      map[string]*Playback
	captures       map[string]*capture
	conversations  map[string]conversation
	preroll        []prerollEntry
	sink           backend.Sink
	mixWake        chan struct{}
	source         backend.Source
	lastProgress   uint64
	frameSinks     map[int]chan Frame
	nextFrameSink  int
	dspEnabled     bool
	resetDSP       bool
	// roleGeneration invalidates pending guarded admissions on role changes.
	roleGeneration uint64
	// cueID is the playback stream that owns the microphone indication. While
	// it is set, only that stream is mixed; application playbacks cannot mask
	// or delay the audible indication with concurrent audio.
	cueID string
	// Retained terminal drop snapshot: enough for a caller that samples after
	// EndCapture without an unbounded per-app history map.
	closedDropApp   string
	closedDropTotal uint64
}

// prerollEntry keeps the bounded pre-activation history in both provenances:
// app captures request the processed tap, while an explicit raw capture and
// compatibility diagnostics can still see the physical stream.
type prerollEntry struct {
	raw       Chunk
	processed []byte // same timing as raw; only the PCM tap differs
}

type conversation struct {
	appID string
	runID string
}

func NewManager(parent context.Context, clock *ids.Clock, logs *logbus.Bus, dev backend.AudioDevice, opts Options) *Manager {
	ctx, cancel := context.WithCancel(parent)
	if opts.DuckGain <= 0 || opts.DuckGain >= 1 {
		opts.DuckGain = 0.25
	}
	if opts.DuckFadeMS <= 0 {
		opts.DuckFadeMS = 150
	}
	if opts.WatchdogGraceMS <= 0 {
		opts.WatchdogGraceMS = 5000
	}
	if opts.WatchdogPollMS <= 0 {
		opts.WatchdogPollMS = 1000
	}
	out := opts.OutputFormat
	if out.Format == "" || out.RateHz <= 0 || out.Channels <= 0 {
		out = dev.PlaybackFormat()
	}
	return &Manager{
		ctx: ctx, cancel: cancel, clock: clock, logs: logs, dev: dev, opts: opts, out: out,
		volume: 0.6, masterGain: masterVolumeGain(0.6, opts.StockVolumeCurve),
		playbacks: map[string]*Playback{}, captures: map[string]*capture{},
		conversations: map[string]conversation{},
		mixWake:       make(chan struct{}, 1),
		dspEnabled:    !opts.CaptureDSP.Disabled && captureDSPSupported(dev.CaptureFormat()),
	}
}

// Frame is one chunk of the declared capture stream shared with framework
// consumers (the wakeword detector and enrollment recorder), so they observe
// exactly the samples detection runs on without opening a second microphone.
// When the framework cleanup is active the PCM is its output and ProcessingTap
// is CaptureProcessingTap; when the profile is disabled or the backend format
// is unsupported the PCM is the physical vendor `speex` tap and the tap is
// empty. Consumers must validate ProcessingTap rather than assume either.
type Frame struct {
	PCM           []byte
	RateHz        int
	Sequence      uint64 // capture chunk ID; a gap means the subscriber lost audio
	Discontinuity bool   // capture resumed after a source read error
	ProcessingTap string // CaptureProcessingTap, or empty for the physical raw tap
}

// SubscribeFrames registers a framework consumer on the declared capture
// stream. Frames carry the same processed samples application capture and
// wakeword inference use, with their provenance in ProcessingTap. They are
// delivered with a bounded queue and dropped when the consumer falls behind:
// the audio path must never block on analysis. The explicit raw endpoint stays
// available to application capture through RawCaptureEndpoint.
func (m *Manager) SubscribeFrames(buffer int) (<-chan Frame, func()) {
	if buffer <= 0 {
		buffer = 8
	}
	ch := make(chan Frame, buffer)
	m.mu.Lock()
	id := m.nextFrameSink
	m.nextFrameSink++
	if m.frameSinks == nil {
		m.frameSinks = map[int]chan Frame{}
	}
	m.frameSinks[id] = ch
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		if _, ok := m.frameSinks[id]; ok {
			delete(m.frameSinks, id)
			close(ch)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) Start() error {
	m.muteMu.Lock()
	defer m.muteMu.Unlock()
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	if err := m.ctx.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	source, err := m.dev.OpenInput()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	m.source, m.started = source, true
	m.resetDSP = true
	muted := m.muted
	m.mu.Unlock()

	// The mixer owns the only software master gain. Pin the backend/sink gain
	// at unity on every start so a vendor agent or an external mixer change
	// cannot rescale framework output behind the master ceiling. Backends
	// implement this asynchronously and boundedly; a missing mixer client
	// degrades to the previous state instead of failing startup.
	if err := m.dev.SetMasterVolume(1); err != nil {
		m.logs.Warnf("audio", "", "startup sink gain pin incomplete: %v", err)
	}

	// Reconcile the hardware gate on every start: the previous owner (vendor
	// agent or an earlier daemon) may have left it in the opposite state, and
	// SetMuted would skip a matching transition.
	if hw, err := m.dev.SetHardwareMute(muted); err != nil {
		m.logs.Warnf("audio", "", "startup hardware mute (muted=%v) incomplete: %v", muted, err)
	} else {
		m.mu.Lock()
		if m.hardwareMute != hw {
			m.hardwareMute = hw
			m.notifyControlsLocked()
		}
		m.mu.Unlock()
	}

	go m.mixLoop()
	go m.captureLoop()
	return nil
}

func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock()
	playbacks := make([]*Playback, 0, len(m.playbacks))
	for _, p := range m.playbacks {
		playbacks = append(playbacks, p)
	}
	captures := make([]*capture, 0, len(m.captures))
	for _, c := range m.captures {
		captures = append(captures, c)
	}
	sink, source := m.sink, m.source
	m.mu.Unlock()
	for _, p := range playbacks {
		p.close(Notice{Code: "DAEMON_SHUTDOWN", Detail: "audio service stopping"})
	}
	for _, c := range captures {
		c.close(Notice{Code: "DAEMON_SHUTDOWN", Detail: "audio service stopping"})
	}
	if sink != nil {
		sink.Close()
	}
	if source != nil {
		source.Close()
	}
}

func (m *Manager) SetMasterVolume(v float64) {
	v = clamp01(v)
	gain := m.GainForPosition(v)
	m.mu.Lock()
	if m.volume != v {
		m.volume = v
		m.notifyControlsLocked()
	}
	m.masterGain = gain
	m.mu.Unlock()
	if err := m.dev.SetMasterVolume(1); err != nil {
		m.logs.Warnf("audio", "", "sink gain pin incomplete: %v", err)
	}
}

func masterVolumeGain(level float64, stock bool) float64 {
	if stock {
		return StockFatVolumeGain(level)
	}
	return MasterVolumeGain(level)
}

// GainForPosition exposes the selected taper to playback routes that bypass
// the mixer, so they apply the same gain exactly once.
func (m *Manager) GainForPosition(level float64) float64 {
	return masterVolumeGain(level, m.opts.StockVolumeCurve)
}

// BeginIndicationCue makes playback id the exclusive mixer source for the
// microphone indication. Other playbacks are muted, not stopped, so the cue
// cannot be masked by an application flooding the mixer.
func (m *Manager) BeginIndicationCue(id string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	m.cueID = id
	m.mu.Unlock()
}

// EndIndicationCue releases exclusivity only if id still owns it, so a stale
// completion cannot unmute a newer cue.
func (m *Manager) EndIndicationCue(id string) {
	m.mu.Lock()
	if m.cueID == id {
		m.cueID = ""
	}
	m.mu.Unlock()
}

// Controls is one coherent mixer snapshot. Changed closes on the next
// transition, even if it happens before the caller starts waiting.
type Controls struct {
	Volume          float32
	Muted, Hardware bool
	Changed         <-chan struct{}
}

func (m *Manager) Controls() Controls {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.controlChange == nil {
		m.controlChange = make(chan struct{})
	}
	return Controls{float32(m.volume), m.muted, m.hardwareMute, m.controlChange}
}

func (m *Manager) notifyControlsLocked() {
	if m.controlChange != nil {
		close(m.controlChange)
		m.controlChange = nil
	}
}

func (m *Manager) MasterVolume() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volume
}

// MasterGain is the applied linear gain, which can be zero even when the
// persisted control position is positive.
func (m *Manager) MasterGain() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.masterGain
}

// BlockCapture immediately denies admission and cancels existing captures.
// It can invalidate a blocked hardware unmute without waiting for that call.
func (m *Manager) BlockCapture() {
	m.mu.Lock()
	m.muteGeneration++
	if !m.muted {
		m.muted = true
		m.notifyControlsLocked()
	}
	m.resetDSP = true
	m.preroll = m.preroll[:0]
	captures := make([]*capture, 0, len(m.captures))
	for _, ch := range m.frameSinks {
	drain:
		for {
			select {
			case <-ch:
			default:
				break drain
			}
		}
	}
	for _, c := range m.captures {
		captures = append(captures, c)
	}
	m.mu.Unlock()
	for _, c := range captures {
		m.logs.Infof("audio", c.appID, "capture stream=%s ended: global microphone mute", c.id)
		c.close(Notice{Code: "MICROPHONE_MUTED", Detail: "global microphone mute"})
	}
}

// MuteGeneration identifies the latest admission-blocking transition.
func (m *Manager) MuteGeneration() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.muteGeneration
}

// SetMuted applies the global microphone mute and hardware state.
func (m *Manager) SetMuted(muted bool) {
	if muted {
		m.BlockCapture()
	}
	m.setMutedAtGeneration(muted, m.MuteGeneration())
}

// UnmuteAtGeneration cannot reopen admission after a newer mute request.
func (m *Manager) UnmuteAtGeneration(generation uint64) {
	m.setMutedAtGeneration(false, generation)
}

func (m *Manager) setMutedAtGeneration(muted bool, generation uint64) {
	m.muteMu.Lock()
	defer m.muteMu.Unlock()
	m.mu.Lock()
	if !muted && (!m.muted || generation != m.muteGeneration) {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	hw, err := m.dev.SetHardwareMute(muted)
	if err != nil {
		m.logs.Warnf("audio", "", "hardware mute (muted=%v) incomplete: %v", muted, err)
	}
	m.mu.Lock()
	if m.hardwareMute != hw {
		m.hardwareMute = hw
		m.notifyControlsLocked()
	}
	if !muted && generation == m.muteGeneration {
		m.notifyControlsLocked()
		// A newer mute invalidates this unmute even while hardware is blocked.
		m.resetDSP = true
		m.preroll = m.preroll[:0]
		m.muted = false
	}
	m.mu.Unlock()
}

func (m *Manager) Muted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.muted
}

func (m *Manager) HardwareMute() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hardwareMute
}

// --- playback --------------------------------------------------------------

// A playbackChunk is one PCM write tagged with its publication order. The
// order is what lets FLUSH discard only the audio written before it: a cue
// written immediately after the command must not be swallowed by the same
// mixer tick that applies the flush.
type playbackChunk struct {
	pcm []byte
	seq uint64
}

// A playbackCommand carries a control command with the same publication order
// as chunks. It is applied asynchronously by the mixer, so without that order
// a FLUSH would clear audio the producer already published after it.
type playbackCommand struct {
	cmd string
	seq uint64
}

type Playback struct {
	id, appID, runID, conversationID string
	format                           backend.AudioFormat
	events                           chan PlaybackEvent
	in                               chan playbackChunk
	ctl                              chan playbackCommand
	done                             chan struct{}
	conv                             *resampler

	mgr        *Manager
	feedFrames int
	// frameBytes is one input frame; queueCap is the duration bound in
	// bytes. space carries one wake-up from the mixer to a writer blocked on
	// that bound after it consumed queued audio.
	frameBytes int
	queueCap   int
	space      chan struct{}
	// head is the chunk the mixer is consuming, possibly part-way. Only the
	// mixer goroutine touches it; its unconsumed bytes stay in queuedBytes.
	head playbackChunk

	mu           sync.Mutex
	closed       bool
	queuedBytes  int
	framesPlayed uint64
	gain         float64
	trim         float64
	paused       bool
	inputClosed  bool
	audibleWrite bool

	// nextSeq orders chunks against control commands for every producer of
	// this stream. flushThrough is the newest FLUSH sequence the mixer has
	// applied, and the mixer goroutine owns it; feed drops chunks below it.
	nextSeq      atomic.Uint64
	flushThrough uint64
}

func (p *Playback) ID() string                   { return p.id }
func (p *Playback) Events() <-chan PlaybackEvent { return p.events }
func (p *Playback) AppID() string                { return p.appID }

// AudibleWrite reports whether this playback produced nonzero PCM in a
// successful sink write while it owned the exclusive indication.
func (p *Playback) AudibleWrite() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.audibleWrite
}

// Close stops playback immediately and discards queued audio. CloseInput,
// unlike Close, lets a successfully completed stream drain its queued tail.
func (p *Playback) Close() { p.mgr.closePlayback(p.id) }

func (p *Playback) emit(e PlaybackEvent) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	select {
	case p.events <- e:
		return true
	default:
		return false
	}
}

func (p *Playback) close(n Notice) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	select {
	case p.events <- PlaybackEvent{Notice: &n}:
	default:
	}
	close(p.events)
	p.mu.Unlock()
	close(p.done)
}

// playbackQueueBytes is the queue bound for one input format: playbackQueueMS
// of audio, at most maxPlaybackQueueBytes, in whole frames, never less than
// one frame.
func playbackQueueBytes(format backend.AudioFormat) int {
	frameBytes := format.BytesPerFrame()
	frames := format.RateHz * playbackQueueMS / 1000
	if frames*frameBytes > maxPlaybackQueueBytes {
		frames = maxPlaybackQueueBytes / frameBytes
	}
	return max(frames, 1) * frameBytes
}

// Write queues PCM with real backpressure: a stalled or paused client blocks
// here rather than growing daemon memory. The queue is bounded by audio
// duration (queueCap bytes) as well as by chunk count. A chunk longer than the
// free space is queued in whole-frame pieces as the mixer consumes audio, so
// Write returns once every byte is queued; the pieces alias pcm, which the
// caller must not modify afterwards. Close (or abort) unblocks the writer
// with an error; audio already queued is then discarded.
func (p *Playback) Write(pcm []byte) error {
	if len(pcm) > maxPlaybackItem {
		return fmt.Errorf("playback chunk exceeds %d bytes", maxPlaybackItem)
	}
	for first := true; first || len(pcm) > 0; first = false {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return fmt.Errorf("playback stream is closed")
		}
		if len(pcm) == 0 {
			p.mu.Unlock()
			return nil
		}
		room := p.queueCap - p.queuedBytes
		if room < p.frameBytes && p.queuedBytes > 0 {
			p.mu.Unlock()
			select {
			case <-p.space:
			case <-p.done:
			}
			continue
		}
		n := len(pcm)
		if n > room {
			// Only whole frames are split off, so a trailing partial frame
			// stays at the end of the write as before.
			n = max(room-room%p.frameBytes, p.frameBytes)
		}
		// Account before publishing: the mixer may consume immediately after
		// the send, before this goroutine is scheduled again.
		p.queuedBytes += n
		more := p.queueCap-p.queuedBytes >= p.frameBytes
		p.mu.Unlock()
		if more {
			// Pass on a wake-up this writer may have consumed while space
			// remains, so a second blocked writer is not stranded.
			wakePlaybackWriter(p.space)
		}
		chunk := playbackChunk{pcm: pcm[:n:n], seq: p.nextSeq.Add(1)}
		select {
		case <-p.done:
			p.mu.Lock()
			p.queuedBytes -= n
			p.mu.Unlock()
			return fmt.Errorf("playback stream is closed")
		case p.in <- chunk:
		}
		pcm = pcm[n:]
	}
	return nil
}

// wakePlaybackWriter delivers at most one pending wake-up without blocking.
func wakePlaybackWriter(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (p *Playback) CloseInput() {
	p.mu.Lock()
	p.inputClosed = true
	p.mu.Unlock()
}

// SetTrim applies a stream-specific linear gain on top of the mixer master.
// It is not touched by ducking, so a caller can set an authored cue or source
// level for one stream; the master taper remains the only volume-dependent
// stage.
func (p *Playback) SetTrim(v float64) {
	v = clamp01(v)
	p.mu.Lock()
	p.trim = v
	p.mu.Unlock()
}

// Control queues one live-stream command. The send blocks until the mixer
// accepts it (or the stream ends) because a silently dropped FLUSH would leave
// the cue backlog audible and a dropped PAUSE/RESUME would contradict the
// caller's state. Capacity is per stream and the mixer drains every tick.
func (p *Playback) Control(cmd string) {
	command := playbackCommand{cmd: cmd, seq: p.nextSeq.Add(1)}
	select {
	case p.ctl <- command:
	case <-p.done:
	}
}

func (m *Manager) OpenPlayback(appID, runID, endpointID string, format backend.AudioFormat, conversationID string) (*Playback, error) {
	if endpointID != "" && endpointID != "audio.output.speaker" {
		return nil, fmt.Errorf("unknown playback endpoint %q", endpointID)
	}
	if format.Format != backend.S16LE && format.Format != backend.F32LE {
		return nil, fmt.Errorf("unsupported sample format %s", format.Format)
	}
	if format.RateHz <= 0 || format.Channels <= 0 {
		format = m.dev.PlaybackFormat()
	}
	if format.RateHz > maxPlaybackRateHz {
		return nil, fmt.Errorf("unsupported sample rate %d Hz (maximum %d)", format.RateHz, maxPlaybackRateHz)
	}
	if format.Channels > maxPlaybackChannels {
		return nil, fmt.Errorf("unsupported channel count %d (maximum %d)", format.Channels, maxPlaybackChannels)
	}
	conv := newResampler(format, m.outFmt())
	p := &Playback{
		id: ids.New("pbs"), appID: appID, runID: runID, conversationID: conversationID,
		format:     format,
		feedFrames: (format.RateHz*mixFrameMS+999)/1000 + 2 + conv.margin(),
		frameBytes: format.BytesPerFrame(), queueCap: playbackQueueBytes(format),
		space:  make(chan struct{}, 1),
		events: make(chan PlaybackEvent, 16), in: make(chan playbackChunk, playbackQueue),
		ctl: make(chan playbackCommand, 4), done: make(chan struct{}),
		conv: conv, gain: 1, trim: 1, mgr: m,
	}
	m.mu.Lock()
	if err := m.ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	open := 0
	for _, existing := range m.playbacks {
		if existing.appID == appID {
			open++
		}
	}
	if open >= maxPlaybackStreamsPerApp {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (%d per app)", ErrPlaybackLimit, maxPlaybackStreamsPerApp)
	}
	m.playbacks[p.id] = p
	m.mu.Unlock()
	p.emit(PlaybackEvent{Started: &Started{StreamID: p.id, Format: m.outFmt()}})
	m.logs.Infof("audio", appID, "playback stream=%s opened input=%s/%d/%d conversation=%s",
		p.id, format.Format, format.RateHz, format.Channels, conversationID)
	select {
	case m.mixWake <- struct{}{}:
	default:
	}
	return p, nil
}

func (m *Manager) closePlayback(id string) {
	m.mu.Lock()
	p := m.playbacks[id]
	delete(m.playbacks, id)
	m.mu.Unlock()
	if p != nil {
		p.close(Notice{Code: "STREAM_CLOSED", Detail: "playback finished"})
		m.logs.Infof("audio", p.appID, "playback stream=%s closed", id)
	}
}

func (m *Manager) outFmt() backend.AudioFormat { return m.out }

// masterLimiter is the soft limiter on the master bus. It is one small value
// state machine rather than inline locals so its contract is testable without a
// live mixer: a rising peak is caught immediately and held for the attack
// window, and the gain releases at the release rate in both directions.
//
// The gain never exceeds limiterThreshold/heldPeak, which is the largest gain
// whose product with the held peak stays at the threshold, so releasing upward
// cannot push the bus above the threshold. A lower gain latched by an earlier
// transient is therefore released toward the current target instead of sticking
// until the signal falls below the threshold entirely.
type masterLimiter struct {
	gain     float32
	holdPeak float32
	holdLeft int
	attack   int
	release  float32
}

func newMasterLimiter(rate int) masterLimiter {
	return masterLimiter{
		gain:    1,
		attack:  limiterAttackMS * rate / 1000,
		release: float32(1 - math.Exp(-math.Ln10/(float64(limiterReleaseMS)*float64(rate)/1000))),
	}
}

// next advances one output frame by its peak magnitude and returns the gain to
// apply to both channels of that frame. Allocation-free and O(1).
func (l *masterLimiter) next(peak float32) float32 {
	if peak >= l.holdPeak {
		l.holdPeak = peak
		l.holdLeft = l.attack
	} else if l.holdLeft > 0 {
		l.holdLeft--
	} else {
		l.holdPeak = peak
	}
	if l.holdPeak > limiterThreshold {
		target := float32(limiterThreshold) / l.holdPeak
		switch {
		case target < l.gain:
			// An immediate catch cannot overshoot: the held peak keeps the
			// reduced gain engaged for the whole attack window.
			l.gain = target
		case l.gain < target:
			l.gain += (target - l.gain) * l.release
			if target-l.gain < 1e-3 {
				l.gain = target
			}
		}
	} else if l.gain < 1 {
		l.gain += (1 - l.gain) * l.release
		if 1-l.gain < 1e-3 {
			l.gain = 1
		}
	}
	return l.gain
}

func (m *Manager) mixLoop() {
	rate := m.out.RateHz
	channels := m.out.Channels
	frames := rate * mixFrameMS / 1000
	interval := time.Duration(mixFrameMS) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	pcm := make([]byte, frames*channels*2)
	mix := make([]float32, frames*channels)
	// Per-app accumulation scratch: each app's streams are summed here and the
	// sum is clamped before it reaches the master mix, so the master volume is
	// a ceiling on every app's contribution rather than a gain applied after
	// all apps have already added themselves into one buffer.
	appMix := make([]float32, frames*channels)
	resampled := make([]float32, frames*channels)
	fadeStep := float64(mixFrameMS) / float64(m.opts.DuckFadeMS)
	lim := newMasterLimiter(rate)
	// Reuse the PCM, conversion and stream snapshots across ticks.
	playbacks := make([]*Playback, 0, 16)
	apps := make([]string, 0, 8)
	convs := make([]string, 0, 4)
	for {
		m.mu.Lock()
		idle := len(m.playbacks) == 0
		sink := m.sink
		m.mu.Unlock()
		if idle {
			ticker.Stop()
			if sink != nil {
				if draining, ok := sink.(interface{ Drain() error }); ok {
					if err := draining.Drain(); err != nil && m.ctx.Err() == nil {
						m.logs.Warnf("audio", "", "hardware playback drain failed: %v", err)
					}
				} else {
					_ = sink.Close()
				}
				m.mu.Lock()
				m.sink = nil
				m.mu.Unlock()
			}
			clear(playbacks[:cap(playbacks)])
			lim = newMasterLimiter(rate)
			select {
			case <-m.ctx.Done():
				return
			case <-m.mixWake:
			}
			ticker.Reset(interval)
		}
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
		for i := range mix {
			mix[i] = 0
		}
		m.mu.Lock()
		playbacks = playbacks[:0]
		for _, p := range m.playbacks {
			playbacks = append(playbacks, p)
		}
		masterGain := m.masterGain
		cueID := m.cueID
		anyConversation := len(m.conversations) > 0
		convs = convs[:0]
		for id := range m.conversations {
			convs = append(convs, id)
		}
		sink = m.sink
		m.mu.Unlock()

		apps = apps[:0]
		var cuePlayback *Playback
		if cueID != "" {
			// The microphone indication owns the mixer. Only the cue stream's
			// app is grouped, so every other playback is frozen without being
			// fed and cannot mask or delay the cue.
			for _, p := range playbacks {
				if p.id == cueID {
					cuePlayback = p
					apps = append(apps, p.appID)
					break
				}
			}
		} else {
			for _, p := range playbacks {
				if indexOf(apps, p.appID) < 0 {
					apps = append(apps, p.appID)
				}
			}
		}

		hadPCM := false
		for _, appID := range apps {
			for i := range appMix {
				appMix[i] = 0
			}
			mixed := false
			for _, p := range playbacks {
				if p.appID != appID {
					continue
				}
				isCue := cueID != "" && p.id == cueID
				if cueID != "" && !isCue {
					continue
				}
				p.drainControl()
				p.feed()
				p.mu.Lock()
				if p.closed {
					p.mu.Unlock()
					continue
				}
				paused := p.paused
				closedInput := p.inputClosed
				queued := p.queuedBytes
				isActiveConv := indexOf(convs, p.conversationID) >= 0
				p.mu.Unlock()

				target := 1.0
				if !isCue && anyConversation && (p.conversationID == "" || !isActiveConv) {
					target = m.opts.DuckGain
				}
				p.mu.Lock()
				if p.gain < target {
					p.gain = math.Min(target, p.gain+fadeStep)
				} else if p.gain > target {
					p.gain = math.Max(target, p.gain-fadeStep)
				}
				gain := p.gain
				trim := p.trim
				p.mu.Unlock()

				starved := queued == 0 && closedInput
				if starved {
					// No more input: let the resampler play out its tail.
					p.conv.finish()
				}
				if starved && p.conv.drained() {
					m.closePlayback(p.id)
					continue
				}
				if paused {
					continue
				}
				hadPCM = hadPCM || p.conv.pending() != 0
				p.conv.pull(resampled)
				p.mu.Lock()
				p.framesPlayed += uint64(frames)
				p.mu.Unlock()
				scale := float32(gain * trim)
				for i := range appMix {
					appMix[i] += resampled[i] * scale
				}
				mixed = true
			}
			if !mixed {
				continue
			}
			for i, v := range appMix {
				// One app cannot exceed full scale no matter how many streams
				// it opened; non-finite values cannot leave the app bus.
				switch {
				case v != v:
					v = 0
				case v > 1:
					v = 1
				case v < -1:
					v = -1
				}
				mix[i] += v
			}
		}

		if hadPCM {
			if sink == nil {
				opened, err := m.dev.OpenOutput()
				if err != nil {
					m.logs.Warnf("audio", "", "hardware playback open failed: %v", err)
					for _, p := range playbacks {
						m.failPlayback(p, err)
					}
					continue
				}
				m.mu.Lock()
				if m.ctx.Err() != nil {
					m.mu.Unlock()
					_ = opened.Close()
					return
				}
				m.sink, sink = opened, opened
				m.mu.Unlock()
			}
			gainMaster := float32(masterGain)
			cueNonzero := false
			for i := 0; i < len(mix); i += 2 {
				l := finite32(mix[i] * gainMaster)
				r := finite32(mix[i+1] * gainMaster)
				// The tapered master gain is applied once, here, after every app
				// has contributed at most its ceiling.
				peak := abs32(l)
				if a := abs32(r); a > peak {
					peak = a
				}
				gain := lim.next(peak)
				l *= gain
				r *= gain
				// Existing full-scale hard clamp, retained as the final safety net.
				// The limiter holds the bus at its threshold, so it should be a
				// no-op; non-finite samples were already replaced with silence.
				if l > 1 {
					l = 1
				} else if l < -1 {
					l = -1
				}
				if r > 1 {
					r = 1
				} else if r < -1 {
					r = -1
				}
				left, right := int16(l*32767), int16(r*32767)
				binary.LittleEndian.PutUint16(pcm[i*2:], uint16(left))
				binary.LittleEndian.PutUint16(pcm[(i+1)*2:], uint16(right))
				cueNonzero = cueNonzero || (cueID != "" && (left != 0 || right != 0))
			}
			if err := sink.WritePCM(pcm); err != nil {
				m.logs.Warnf("audio", "", "hardware playback write failed: %v", err)
				for _, p := range playbacks {
					m.failPlayback(p, err)
				}
				_ = sink.Close()
				m.mu.Lock()
				m.sink = nil
				m.mu.Unlock()
			} else if cueNonzero && cuePlayback != nil {
				cuePlayback.mu.Lock()
				cuePlayback.audibleWrite = true
				cuePlayback.mu.Unlock()
			}
		} else {
			// A gap produces no sink writes but still releases a gain
			// reduction before the producer resumes.
			for i := 0; i < frames && lim.gain < 1; i++ {
				lim.next(0)
			}
		}

		now := m.clock.NowNS()
		if now-m.lastProgress >= uint64(progressPeriod) {
			m.lastProgress = now
			for _, p := range playbacks {
				p.mu.Lock()
				prog := Progress{FramesPlayed: p.framesPlayed, FramesQueued: uint64(p.queuedBytes / p.format.BytesPerFrame())}
				p.mu.Unlock()
				p.emit(PlaybackEvent{Progress: &prog})
			}
		}
	}
}

func (m *Manager) failPlayback(p *Playback, err error) {
	m.mu.Lock()
	delete(m.playbacks, p.id)
	m.mu.Unlock()
	p.close(Notice{Code: "OUTPUT_FAILED", Detail: err.Error()})
}

// indexOf reports the position of want in list, or -1. The lists it serves are
// the per-tick app and conversation snapshots: a handful of short strings, so a
// linear scan avoids a per-tick map allocation.
func indexOf(list []string, want string) int {
	for i, v := range list {
		if v == want {
			return i
		}
	}
	return -1
}

func abs32(v float32) float32 {
	if v < 0 {
		return -v
	}
	return v
}

// finite32 maps NaN and infinities to silence. A non-finite sample must not
// reach the int16 conversion, where the result is implementation-defined and
// audible as a click at any volume.
func finite32(v float32) float32 {
	if v != v || math.IsInf(float64(v), 0) {
		return 0
	}
	return v
}

func (p *Playback) drainControl() {
	for {
		select {
		case command := <-p.ctl:
			switch command.cmd {
			case "FLUSH":
				// Only audio published before the command is discarded. The
				// chunks that survive stay queued (published after it); feed
				// drops the older ones in order on this same tick. The
				// resampler holds only older audio: feed applies pending
				// commands before a newly received chunk enters it.
				if command.seq > p.flushThrough {
					p.flushThrough = command.seq
				}
				p.dropFlushedHead()
				p.conv.reset()
			case "PAUSE":
				p.mu.Lock()
				p.paused = true
				p.mu.Unlock()
			case "RESUME":
				p.mu.Lock()
				p.paused = false
				p.mu.Unlock()
			}
		default:
			return
		}
	}
}

// feed moves only the next mixer quantum into the resampler, taking it from
// the head chunk part-way when the chunk is longer. Draining the entire
// channel, or a whole long chunk, on every tick would turn the resampler into
// an unbounded second queue and defeat playback backpressure, especially
// while paused. Chunks a FLUSH already covered are dropped here rather than
// deleted by the command, because a chunk published after the FLUSH shares
// this queue.
func (p *Playback) feed() {
	for p.conv.srcFrames() < p.feedFrames {
		if len(p.head.pcm) == 0 {
			select {
			case chunk := <-p.in:
				p.head = chunk
			default:
				return
			}
			// A command published before this chunk is already in ctl (the
			// producer sent it first). Applying it now, before the chunk's
			// audio enters the resampler, keeps a FLUSH from resetting audio
			// that was written after it.
			p.drainControl()
			p.dropFlushedHead()
			continue
		}
		take := len(p.head.pcm)
		if limit := (p.feedFrames - p.conv.srcFrames()) * p.frameBytes; take > limit {
			take = limit
		}
		p.conv.feed(p.head.pcm[:take])
		p.head.pcm = p.head.pcm[take:]
		p.consumed(take)
	}
}

// dropFlushedHead discards the head chunk if a FLUSH covers it.
func (p *Playback) dropFlushedHead() {
	if len(p.head.pcm) != 0 && p.head.seq < p.flushThrough {
		p.consumed(len(p.head.pcm))
		p.head.pcm = nil
	}
}

// consumed removes n bytes from the queue accounting and wakes a writer
// blocked on the duration bound.
func (p *Playback) consumed(n int) {
	p.mu.Lock()
	p.queuedBytes -= n
	if p.queuedBytes < 0 {
		p.queuedBytes = 0
	}
	p.mu.Unlock()
	wakePlaybackWriter(p.space)
}

// --- capture ---------------------------------------------------------------

type capture struct {
	id, appID, runID, endpoint, activationID, conversationID string
	format                                                   backend.AudioFormat
	processed                                                bool
	defaultAssistant                                         bool
	mgr                                                      *Manager
	events                                                   chan CaptureEvent
	done                                                     chan struct{}

	mu             sync.Mutex
	closed         bool
	droppedFrames  uint64 // pending count, reset when the next chunk is delivered
	dropTotal      uint64 // cumulative for diagnostics/tests, never reset
	pendingDiscont bool
	lastQualifying uint64
}

func (c *capture) Events() <-chan CaptureEvent { return c.events }
func (c *capture) ID() string                  { return c.id }

// CanDeliverGuarded checks the live grant after dequeuing guarded PCM.
func (c *capture) CanDeliverGuarded() bool {
	m := c.mgr
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.captures[c.id] == c && !m.muted && m.defaultAssistantEligible(c.appID)
}

func (c *capture) emit(e CaptureEvent) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	select {
	case c.events <- e:
		return true
	default:
		return false
	}
}

func (c *capture) close(n Notice) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.defaultAssistant || n.Code == "MICROPHONE_MUTED" {
	drain:
		for {
			select {
			case <-c.events:
			default:
				break drain
			}
		}
	}
	select {
	case c.events <- CaptureEvent{Notice: &n}:
	default:
	}
	close(c.events)
	c.mu.Unlock()
	close(c.done)
}

func (m *Manager) defaultAssistantEligible(appID string) bool {
	return m.opts.DefaultAssistantEligible != nil && m.opts.DefaultAssistantEligible(appID)
}

// waitIndicationActive gives a freshly opened presentation a bounded window to
// reach the physical output. The visible check still runs before the cue; the
// wait only covers the output loop's next write of a frame that is already
// selected.
func (m *Manager) waitIndicationActive(appID string) bool {
	if m.opts.IndicationWaitMS <= 0 {
		return m.opts.IndicationActive(appID)
	}
	deadline := time.Now().Add(time.Duration(m.opts.IndicationWaitMS) * time.Millisecond)
	for {
		if m.opts.IndicationActive(appID) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (m *Manager) startCapture(appID, runID, endpointID, activationID, conversationID string, defaultAssistant bool) (*capture, error) {
	endpoint := CaptureEndpoint
	processed := true
	switch endpointID {
	case "", CaptureEndpoint:
	case RawCaptureEndpoint:
		endpoint, processed = RawCaptureEndpoint, false
	default:
		return nil, fmt.Errorf("unknown capture endpoint %q", endpointID)
	}
	m.mu.Lock()
	if m.muted {
		m.mu.Unlock()
		return nil, fmt.Errorf("microphone is globally muted")
	}
	generation := m.muteGeneration
	var roleGeneration uint64
	if defaultAssistant {
		roleGeneration = m.roleGeneration
	}
	if processed && !m.dspEnabled {
		processed = false
	}
	m.mu.Unlock()
	// A supervised application may only receive microphone audio while a
	// selected, visible, non-blank presentation and an audible framework cue
	// both prove the microphone is live. Checks run without the manager lock:
	// the visible hook reads routing state and the cue hook opens a playback
	// stream through this same manager.
	if appID != "" {
		if defaultAssistant && !m.defaultAssistantEligible(appID) {
			return nil, fmt.Errorf("microphone capture requires the unoverridden default assistant")
		}
		if m.MasterGain() <= 0 {
			return nil, fmt.Errorf("microphone capture requires audible master gain")
		}
		if m.opts.IndicationActive == nil || m.opts.IndicationCue == nil {
			return nil, fmt.Errorf("microphone capture requires visible and audible indication")
		}
		if !m.waitIndicationActive(appID) {
			return nil, fmt.Errorf("microphone capture requires a selected visible ring or segment indication")
		}
		if err := m.opts.IndicationCue(appID); err != nil {
			return nil, fmt.Errorf("microphone indication is not audible: %w", err)
		}
		// The cue takes time to drain; the presentation must still be visible
		// when capture actually starts.
		if !m.waitIndicationActive(appID) {
			return nil, fmt.Errorf("microphone capture requires a selected visible ring or segment indication")
		}
	}
	format := m.dev.CaptureFormat()
	tap := CaptureProcessingTap
	if !processed {
		tap = ""
	}
	c := &capture{
		id: ids.New("mic"), appID: appID, runID: runID, endpoint: endpoint,
		processed:        processed,
		defaultAssistant: defaultAssistant,
		activationID:     activationID, conversationID: conversationID, format: format,
		mgr: m, events: make(chan CaptureEvent, captureQueue), done: make(chan struct{}),
		// The initial grace period runs from the start, so a capture that never
		// shows an indication is still terminated on time. Frames are withheld
		// whenever an indication is absent, so the grace cannot leak audio.
		lastQualifying: m.clock.NowNS(),
	}
	m.mu.Lock()
	if m.muted || generation != m.muteGeneration {
		m.mu.Unlock()
		return nil, fmt.Errorf("microphone mute changed during capture admission")
	}
	if defaultAssistant && roleGeneration != m.roleGeneration {
		m.mu.Unlock()
		return nil, fmt.Errorf("default assistant role changed during capture admission")
	}
	if defaultAssistant && !m.defaultAssistantEligible(appID) {
		m.mu.Unlock()
		return nil, fmt.Errorf("microphone capture requires the unoverridden default assistant")
	}
	if appID != "" && m.masterGain <= 0 {
		m.mu.Unlock()
		return nil, fmt.Errorf("microphone indication is not audible at the current master gain")
	}
	c.emit(CaptureEvent{Started: &Started{StreamID: c.id, Format: format,
		WatchdogMS: uint32(m.opts.WatchdogGraceMS), ProcessingTap: tap}})
	if activationID != "" {
		pre := m.preroll // the manager lock keeps the history stable
		frameBytes := format.BytesPerFrame()
		var lost uint64
		for _, entry := range pre {
			ch := entry.raw
			if c.processed && entry.processed != nil {
				ch.PCM, ch.ProcessingTap = entry.processed, CaptureProcessingTap
			}
			cp := ch
			if !c.emit(CaptureEvent{Chunk: &cp}) {
				if frameBytes > 0 {
					lost += uint64(len(ch.PCM) / frameBytes)
				}
				continue
			}
		}
		if lost > 0 {
			// Pre-roll never blocks the caller, so a saturated queue is
			// disclosed on the next live chunk instead of pretending the full
			// history was attached.
			c.mu.Lock()
			c.droppedFrames += lost
			c.dropTotal += lost
			c.pendingDiscont = true
			c.mu.Unlock()
			m.logs.Warnf("audio", appID, "capture stream=%s pre-roll truncated: %d frames not queued", c.id, lost)
		}
		m.logs.Infof("audio", appID, "capture stream=%s attached %d pre-roll chunks for activation=%s tap=%s",
			c.id, len(pre), activationID, tapName(tap))
	}
	m.captures[c.id] = c
	m.mu.Unlock()
	m.logs.Infof("audio", appID, "capture stream=%s opened endpoint=%s tap=%s conversation=%s",
		c.id, c.endpoint, tapName(tap), conversationID)
	go m.watchdog(c)
	return c, nil
}

func tapName(tap string) string {
	if tap == "" {
		return "raw"
	}
	return tap
}

// StartCapture preserves the existing public-ish manager API.
func (m *Manager) StartCapture(appID, runID, endpointID string, _ backend.AudioFormat, _ uint32, activationID, conversationID string) (*capture, error) {
	return m.startCapture(appID, runID, endpointID, activationID, conversationID, false)
}

// StartDefaultAssistantCapture opens a guarded default-assistant microphone
// capture with no activation or pre-roll.
func (m *Manager) StartDefaultAssistantCapture(appID, runID, endpointID string, _ backend.AudioFormat, _ uint32) (*capture, error) {
	return m.startCapture(appID, runID, endpointID, "", "", true)
}

// RevokeDefaultAssistantCaptures invalidates pending and closes active guarded captures.
func (m *Manager) RevokeDefaultAssistantCaptures(reason string) {
	m.mu.Lock()
	m.roleGeneration++
	var caps []*capture
	for id, c := range m.captures {
		if c.defaultAssistant {
			caps = append(caps, c)
			delete(m.captures, id)
			m.retireCaptureLocked(c)
		}
	}
	m.mu.Unlock()
	for _, c := range caps {
		m.logs.Infof("audio", c.appID, "capture stream=%s ended: %s", c.id, reason)
		c.close(Notice{Code: "ROLE_REVOKED", Detail: reason})
	}
}
func (m *Manager) StopCapture(streamID string) bool {
	m.mu.Lock()
	c := m.captures[streamID]
	delete(m.captures, streamID)
	m.retireCaptureLocked(c)
	m.mu.Unlock()
	if c == nil {
		return false
	}
	c.close(Notice{Code: "STREAM_CLOSED", Detail: "capture finished"})
	return true
}

func (m *Manager) watchdog(c *capture) {
	if c.appID == "" || m.opts.IndicationActive == nil {
		return
	}
	// Poll from the start: the initial grace is expressed by lastQualifying
	// being seeded with the capture start, so a capture that never shows an
	// indication still terminates on time, and one that shows it and loses it
	// gets the full grace measured from the last qualifying poll.
	ticker := time.NewTicker(time.Duration(m.opts.WatchdogPollMS) * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			now := m.clock.NowNS()
			if m.MasterGain() > 0 && m.opts.IndicationActive(c.appID) {
				c.mu.Lock()
				c.lastQualifying = now
				c.mu.Unlock()
				continue
			}
			c.mu.Lock()
			last := c.lastQualifying
			dropped := c.droppedFrames
			c.mu.Unlock()
			// Loss of the indication is tolerated for the grace period, measured
			// from the last qualifying frame, not from capture start.
			if now-last < uint64(m.opts.WatchdogGraceMS)*uint64(time.Millisecond)/uint64(time.Nanosecond) {
				continue
			}
			since := "never"
			if last > 0 {
				since = fmt.Sprintf("%.1fs", float64(m.clock.NowNS()-last)/1e9)
			}
			m.logs.Warnf("audio", c.appID,
				"microphone watchdog expired stream=%s: no qualifying visible or audible indication (last=%s dropped_frames=%d)",
				c.id, since, dropped)
			m.mu.Lock()
			delete(m.captures, c.id)
			m.retireCaptureLocked(c)
			m.mu.Unlock()
			c.close(Notice{Code: "WATCHDOG_EXPIRED",
				Detail: "no qualifying visible or audible indication; capture terminated"})
			return
		}
	}
}

func (m *Manager) captureLoop() {
	format := m.dev.CaptureFormat()
	frames := format.RateHz * 20 / 1000
	if frames < 1 {
		frames = 320
	}
	buf := make([]byte, frames*format.BytesPerFrame())
	proc := newCaptureProcessor(format, m.opts.CaptureDSP)
	seq := uint64(0)
	firstFrame := uint64(0)
	discontinuity := false
	var subs []*capture
	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}
		if m.consumeDSPReset() && proc != nil {
			proc.reset()
		}
		m.mu.Lock()
		readGeneration, readMuted := m.muteGeneration, m.muted
		m.mu.Unlock()
		n, err := m.source.ReadPCM(buf)
		if err != nil {
			discontinuity = true
			if proc != nil {
				proc.reset()
			}
			m.mu.Lock()
			m.preroll = m.preroll[:0]
			m.mu.Unlock()
			m.logs.Warnf("audio", "", "capture read failed: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if n <= 0 {
			continue
		}
		m.mu.Lock()
		validRead := !readMuted && !m.muted && readGeneration == m.muteGeneration
		m.mu.Unlock()
		if !validRead {
			discontinuity = true
			continue
		}
		seq++
		frameCount := uint32(n / format.BytesPerFrame())
		now := m.clock.NowNS()
		size := n
		if proc != nil {
			size += n
		}
		pcm := make([]byte, size)
		copy(pcm, buf[:n])
		chunk := Chunk{Sequence: seq, FirstFrame: firstFrame,
			MonotonicNS: now, Frames: frameCount, PCM: pcm[:n:n],
			Discontinuity: discontinuity}
		// The two immutable tap slices share one allocation but do not overlap.
		var processed []byte
		if proc != nil {
			processed = pcm[n:]
			proc.process(processed, buf[:n])
		}
		firstFrame += uint64(frameCount)
		discontinuity = false
		// Dispatch under the same lock as cancellation, so a subscriber cannot
		// close its channel between a snapshot and the nonblocking send. A
		// subscriber observes the same processed samples as application
		// capture and wakeword inference; the raw chunk is not offered here.
		var frame Frame
		if processed != nil {
			frame = Frame{PCM: processed, RateHz: format.RateHz, Sequence: seq,
				Discontinuity: chunk.Discontinuity, ProcessingTap: CaptureProcessingTap}
		} else {
			frame = Frame{PCM: chunk.PCM, RateHz: format.RateHz, Sequence: seq,
				Discontinuity: chunk.Discontinuity}
		}
		m.mu.Lock()
		if m.muted || readGeneration != m.muteGeneration {
			m.mu.Unlock()
			discontinuity = true
			continue
		}
		for _, ch := range m.frameSinks {
			select {
			case ch <- frame:
			default: // consumer is behind; sequence gap exposes the dropped audio
			}
		}
		m.addPrerollLocked(chunk, processed)
		gain := m.masterGain
		muted := m.muted
		subs = subs[:0]
		for _, c := range m.captures {
			subs = append(subs, c)
		}
		m.mu.Unlock()
		for _, c := range subs {
			deliver := true
			if c.appID != "" {
				deliver = !muted && gain > 0 && m.opts.IndicationActive != nil && m.opts.IndicationActive(c.appID)
			}
			if c.defaultAssistant && !m.defaultAssistantEligible(c.appID) {
				m.mu.Lock()
				delete(m.captures, c.id)
				m.retireCaptureLocked(c)
				m.mu.Unlock()
				c.close(Notice{Code: "ROLE_REVOKED", Detail: "configured assistant or role changed"})
				continue
			}
			c.mu.Lock()
			delivering := deliver
			if !delivering && !c.closed {
				// Count the withheld audio as dropped so the app sees a
				// discontinuity instead of a silent gap, and so the watchdog's
				// evidence matches what was actually delivered.
				c.droppedFrames += uint64(frameCount)
				c.dropTotal += uint64(frameCount)
				c.pendingDiscont = true
			}
			discon := c.pendingDiscont
			dropped := c.droppedFrames
			if delivering {
				c.pendingDiscont = false
				c.droppedFrames = 0
			}
			c.mu.Unlock()
			if !delivering {
				continue
			}
			out := chunk
			if c.processed && processed != nil {
				out.PCM, out.ProcessingTap = processed, CaptureProcessingTap
			}
			out.Discontinuity = out.Discontinuity || discon
			out.DroppedFrames = dropped
			if !c.emit(CaptureEvent{Chunk: &out}) {
				c.mu.Lock()
				if !c.closed {
					c.droppedFrames += uint64(frameCount)
					c.dropTotal += uint64(frameCount)
					c.pendingDiscont = true
				}
				c.mu.Unlock()
				c.emit(CaptureEvent{Notice: &Notice{Code: "CLIENT_TOO_SLOW", Detail: "audio consumer is not draining chunks"}})
			}
		}
		clear(subs)
	}
}

func (m *Manager) consumeDSPReset() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	reset := m.resetDSP
	m.resetDSP = false
	return reset
}

func (m *Manager) addPrerollLocked(c Chunk, processed []byte) {
	m.preroll = append(m.preroll, prerollEntry{raw: c, processed: processed})
	limit := prerollMS * m.dev.CaptureFormat().RateHz / 1000 * m.dev.CaptureFormat().BytesPerFrame()
	total := 0
	for _, item := range m.preroll {
		total += len(item.raw.PCM)
	}
	for total > limit && len(m.preroll) > 1 {
		total -= len(m.preroll[0].raw.PCM)
		m.preroll = m.preroll[1:]
	}
}

// BeginConversation marks a ducking lifetime.
func (m *Manager) BeginConversation(conversationID, appID, runID string) {
	m.mu.Lock()
	m.conversations[conversationID] = conversation{appID: appID, runID: runID}
	m.mu.Unlock()
	m.logs.Infof("audio", appID, "conversation=%s begun; other playback is ducked", conversationID)
}

func (m *Manager) EndConversation(conversationID string) {
	m.mu.Lock()
	if conv, ok := m.conversations[conversationID]; ok {
		delete(m.conversations, conversationID)
		m.logs.Infof("audio", conv.appID, "conversation=%s ended", conversationID)
	}
	m.mu.Unlock()
}

// RemoveRun closes playback and capture owned by a terminated process.
func (m *Manager) RemoveRun(runID string) {
	m.mu.Lock()
	var playbackIDs []string
	for id, p := range m.playbacks {
		if p.runID == runID {
			playbackIDs = append(playbackIDs, id)
		}
	}
	var caps []*capture
	for id, c := range m.captures {
		if c.runID == runID {
			caps = append(caps, c)
			delete(m.captures, id)
			m.retireCaptureLocked(c)
		}
	}
	for id, conv := range m.conversations {
		if conv.runID == runID {
			delete(m.conversations, id)
		}
	}
	m.mu.Unlock()
	for _, id := range playbackIDs {
		m.closePlayback(id)
	}
	for _, c := range caps {
		c.close(Notice{Code: "APP_EXITED", Detail: "owning process exited"})
	}
}

// AssistantActivity distinguishes a live voice interaction from standalone
// playback. A conversation remains active between capture and the reply.
func (m *Manager) AssistantActivity(appID string) (turn, playback bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.captures {
		if c.appID == appID {
			return true, false
		}
	}
	for _, c := range m.conversations {
		if c.appID == appID {
			return true, false
		}
	}
	for _, p := range m.playbacks {
		if p.appID == appID {
			if p.conversationID != "" {
				return true, true
			}
			playback = true
		}
	}
	return false, playback
}

type StreamInfo struct {
	StreamID   string
	AppID      string
	EndpointID string
	Input      bool
	OpenedNS   uint64
}

func (m *Manager) ActiveStreams() []StreamInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]StreamInfo, 0, len(m.playbacks)+len(m.captures))
	for _, p := range m.playbacks {
		out = append(out, StreamInfo{StreamID: p.id, AppID: p.appID, EndpointID: "audio.output.speaker"})
	}
	for _, c := range m.captures {
		out = append(out, StreamInfo{StreamID: c.id, AppID: c.appID, EndpointID: c.endpoint, Input: true})
	}
	return out
}

// retireCaptureLocked records the last removed capture's cumulative drop count
// so a caller sampling after EndCapture/removal does not see zero. m.mu must be
// held. The snapshot is manager-global and bounded to one entry: it holds the
// most recently removed capture, whatever its app. An intervening removal can
// overwrite it; it is not a per-app history.
func (m *Manager) retireCaptureLocked(c *capture) {
	if c == nil {
		return
	}
	c.mu.Lock()
	total := c.dropTotal
	c.mu.Unlock()
	m.closedDropApp, m.closedDropTotal = c.appID, total
}

// CaptureDroppedFrames reports cumulative frames dropped by appID's active
// capture(s) because the consumer did not drain its queue. If no matching
// capture is active, it reports the retained snapshot of the most recently
// removed capture, and only when that capture belonged to appID. The snapshot
// is manager-global and one entry, so an intervening other-app removal can
// overwrite it. It is a read-only diagnostic/test accessor, not a wire surface.
// It is not the pending count that resets when a later chunk is delivered, and
// it does not become zero merely because EndCapture removed the stream.
func (m *Manager) CaptureDroppedFrames(appID string) uint64 {
	m.mu.Lock()
	caps := make([]*capture, 0, len(m.captures))
	for _, c := range m.captures {
		if c.appID == appID {
			caps = append(caps, c)
		}
	}
	closedApp, closedTotal := m.closedDropApp, m.closedDropTotal
	m.mu.Unlock()
	if len(caps) > 0 {
		var total uint64
		for _, c := range caps {
			c.mu.Lock()
			total += c.dropTotal
			c.mu.Unlock()
		}
		return total
	}
	if closedApp == appID {
		return closedTotal
	}
	return 0
}

func (m *Manager) CaptureFormat() backend.AudioFormat  { return m.dev.CaptureFormat() }
func (m *Manager) PlaybackFormat() backend.AudioFormat { return m.out }

// CaptureProcessingTap reports the processing tap an application capture
// actually receives on CaptureEndpoint. An empty result means the physical
// vendor stream: DSP is disabled or the backend format is not the tuned
// 16 kHz mono S16LE profile. Endpoint advertisement must use this value
// instead of assuming processing is active.
func (m *Manager) CaptureProcessingTap() string {
	if m.dspEnabled {
		return CaptureProcessingTap
	}
	return ""
}

// FrameProcessingTap reports the provenance SubscribeFrames delivers. It is
// the same chain as CaptureProcessingTap because wakeword inference, enrollment
// and application capture must share one declared preprocessing policy.
func (m *Manager) FrameProcessingTap() string { return m.CaptureProcessingTap() }

// ProcessCaptureS16 applies this manager's configured capture cleanup to a
// complete recording, starting from reset state. Enrollment uses it to convert
// legacy raw vendor-tap takes onto the declared runtime profile without
// rewriting the file. The returned tap is empty when the configured profile is
// disabled or unsupported and the input was copied unchanged.
func (m *Manager) ProcessCaptureS16(samples []int16) ([]int16, string) {
	return ProcessCaptureS16(samples, m.opts.CaptureDSP)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
