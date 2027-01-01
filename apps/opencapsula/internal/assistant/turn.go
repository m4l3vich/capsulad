package assistant

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/ring"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/speech"
)

const (
	// listenTimeout bounds the first wait for speech. A follow-up uses the
	// configured follow_up_timeout_ms instead.
	listenTimeout = 6 * time.Second
	// responseTimeout bounds how long the server may stay silent after the
	// utterance ended.
	responseTimeout = 30 * time.Second
	// maxTurn bounds a single reply end to end, including playback.
	maxTurn = 120 * time.Second
	// preRollMS is the audio kept before the detected onset.
	preRollMS = 1200
	// turnCompleteDrain bounds the graceful playback drain. The writer paces
	// the reply at real time before the half-close, so a long answer must be
	// allowed to finish; a barge-in or link loss cancels it sooner.
	turnCompleteDrain = 120 * time.Second
	// cueTimeout bounds one earcon.
	cueTimeout = 4 * time.Second
)

const (
	inputRate     = 16000
	inputChannels = 1
)

var inputFormat = capsulad.AudioFormat{
	SampleFormat: capsulad.SampleFormatPCM16LE,
	SampleRateHz: inputRate,
	Channels:     inputChannels,
}

type turnState int32

const (
	turnStateListening turnState = iota
	turnStateThinking
	turnStateSpeaking
	turnStateEnded
)

func (s turnState) String() string {
	switch s {
	case turnStateListening:
		return "listening"
	case turnStateThinking:
		return "thinking"
	case turnStateSpeaking:
		return "speaking"
	default:
		return "ended"
	}
}

type controlKind int

const (
	controlListenEnd controlKind = iota
	controlInterrupted
	controlComplete
	controlError
)

type control struct {
	kind      controlKind
	turnID    string
	serverErr *protocol.Error
}

type turn struct {
	session    *session
	activation *activationItem
	ready      protocol.Ready
	remote     bool
	askListen  bool
	replyTo    string

	ctx     context.Context
	cancel  context.CancelFunc
	stopped chan struct{}
	state   atomic.Int32

	controls        chan control
	audio           chan []byte
	audioBytes      atomic.Int64
	surfaceCommands surfaceCommandJobs

	mu              sync.Mutex
	id              string
	conversation    *capsulad.Conversation
	conversationID  string
	started         bool
	ended           bool
	completed       bool
	wireCtx         context.Context
	wireCancel      context.CancelFunc
	wireStopped     bool
	cancelSent      bool
	failed          bool
	playbackDropped bool
	replied         bool
	interrupted     bool
	ending          bool
	abortFailure    atomic.Bool
	sink            *playbackSink
	lastDrop        time.Time
}

func newTurn(s *session, activation *activationItem) *turn {
	ctx, cancel := context.WithCancel(s.ctx)
	t := &turn{
		session:    s,
		activation: activation,
		ready:      s.link.Ready(),
		ctx:        ctx,
		cancel:     cancel,
		stopped:    make(chan struct{}),
		controls:   make(chan control, 32),
		audio:      make(chan []byte, 8192),
	}
	t.state.Store(int32(turnStateListening))
	cfg := s.a.Config()
	t.id = s.a.nextTurnID(cfg)
	return t
}

// ID is the current server turn identifier. It changes at a follow-up.
func (t *turn) ID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.id
}

// State is safe for the session's barge-in decision.
func (t *turn) State() turnState { return turnState(t.state.Load()) }

// Cancel aborts the turn; cleanup sends turn_cancel when a server turn was
// already open.
func (t *turn) Cancel() { t.cancel() }

// SetEnding makes the current reply the last one.
func (t *turn) SetEnding() {
	t.mu.Lock()
	t.ending = true
	t.mu.Unlock()
}

// Failed reports a terminal turn failure for the session's error indication.
func (t *turn) Failed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed
}

// PushControl routes one server message, filtering a frame that belongs to a
// turn the client already abandoned.
func (t *turn) PushControl(message control) {
	t.mu.Lock()
	current := t.id
	// Drain does not consume controls. Invalidate the question here, even
	// after turn_complete or if we have just moved to the answer's new ID.
	question := t.replyTo
	if question == "" {
		question = current
	}
	interruptQuestion := t.remote && t.askListen && message.kind == controlInterrupted &&
		(message.turnID == "" || message.turnID == question)
	if message.turnID == "" {
		message.turnID = current
	}
	t.mu.Unlock()
	if interruptQuestion {
		t.cancel()
		return
	}
	if !message.belongsTo(current) {
		return
	}
	select {
	case t.controls <- message:
	default:
		t.fail("control queue full")
		t.abortFailure.Store(true)
		t.cancel()
	}
}

// A tagged control can outlive the turn it was queued for during drain.
func (c control) belongsTo(turnID string) bool {
	return c.turnID == "" || c.turnID == turnID
}

// PushAudio queues one server PCM frame for the reply. The session never
// blocks on a slow playback sink; the queue is bounded and drops are logged.
func (t *turn) PushAudio(pcm []byte) {
	state := t.State()
	if state == turnStateEnded || len(pcm) == 0 {
		return
	}
	if state == turnStateListening && !t.hasStarted() {
		return
	}
	if t.audioBytes.Add(int64(len(pcm))) > 8<<20 {
		t.audioBytes.Add(-int64(len(pcm)))
		t.fail("reply audio exceeds buffer limit")
		t.abortFailure.Store(true)
		t.cancel()
		return
	}
	select {
	case t.audio <- pcm:
	default:
		t.audioBytes.Add(-int64(len(pcm)))
		t.fail("reply audio queue full")
		t.abortFailure.Store(true)
		t.cancel()
	}
}

func (t *turn) setState(state turnState) { t.state.Store(int32(state)) }

func (t *turn) run() {
	defer close(t.stopped)
	defer t.cancel()
	defer t.cleanup()
	defer func() {
		if t.Failed() && !t.remote && (t.ctx.Err() == nil || t.abortFailure.Load()) {
			ctx, cancel := context.WithTimeout(t.session.ctx, cueTimeout)
			defer cancel()
			_ = t.session.a.client.PlayAssistantError(ctx)
		}
	}()
	cfg := t.session.a.Config()
	if t.remote {
		t.runRemote()
		return
	}

	if err := t.session.a.ring.Show(t.ctx, ring.StateListening); err != nil {
		t.fail("ring unavailable: %v", err)
		return
	}
	if !t.beginConversation() {
		return
	}
	activationID := t.activation.activation.ID
	noSpeech := listenTimeout
	for {
		if !t.listenOnce(activationID, noSpeech) {
			break
		}
		if !t.awaitReply() {
			break
		}
		cfg = t.session.a.Config()
		if !t.followUpAllowed(cfg.FollowUp, cfg.FollowUpTimeout) {
			break
		}
		activationID = ""
		noSpeech = cfg.FollowUpTimeout
		t.beginFollowUp()
		cfg = t.session.a.Config()
	}
}

// runRemote only considers the microphone after the question has played.
func (t *turn) runRemote() {
	if t.askListen {
		t.mu.Lock()
		t.replyTo = t.id
		t.mu.Unlock()
	}
	if err := t.session.a.ring.Show(t.ctx, ring.StateThinking); err != nil {
		t.fail("ring unavailable: %v", err)
		return
	}
	if !t.awaitReply() || !t.askListen || !t.announcementPlayed() {
		return
	}
	if !t.prepareAnnouncementReply() {
		return
	}
	defer t.clearAnnouncementConsent()
	if !t.announcementPlayed() {
		return
	}
	t.beginFollowUp()
	if t.listenOnce("", listenTimeout) {
		t.awaitReply()
	}
}

func (t *turn) announcementPlayed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ctx.Err() == nil && t.completed && t.replied && !t.interrupted &&
		!t.failed && !t.ending && !t.playbackDropped
}

func (t *turn) beginConversation() bool {
	conv, err := t.session.a.client.BeginSpeakerControlConversation(t.ctx, t.activation.activation.ID)
	if err != nil {
		t.fail("conversation for activation=%s: %v", t.activation.activation.ID, err)
		return false
	}
	t.mu.Lock()
	t.conversation = conv
	t.conversationID = conv.ID()
	t.mu.Unlock()
	return true
}

func (t *turn) conversationKey() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conversationID
}

func (t *turn) followUpAllowed(followUp bool, timeout time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return followUp && timeout > 0 && t.replied && !t.failed && !t.ending
}

func (t *turn) beginFollowUp() {
	t.mu.Lock()
	if t.wireCancel != nil {
		t.wireCancel()
		t.wireCtx, t.wireCancel = nil, nil
	}
	t.wireStopped = false
	for {
		select {
		case <-t.controls:
		default:
			goto controlsDrained
		}
	}
controlsDrained:
	cfg := t.session.a.Config()
	t.id = t.session.a.nextTurnID(cfg)
	t.started, t.ended, t.completed = false, false, false
	t.cancelSent, t.failed, t.replied, t.interrupted, t.playbackDropped = false, false, false, false, false
	t.mu.Unlock()
	t.setState(turnStateListening)
	t.session.a.ring.Set(ring.StateListening)
	t.session.a.ring.Observe(0)
}

// listenOnce records one request. It returns true when the utterance ended and
// a server turn was sent, false when the turn must be abandoned.
func (t *turn) listenOnce(activationID string, noSpeech time.Duration) bool {
	t.session.a.ring.Set(ring.StateListening)
	t.setState(turnStateListening)

	var micCtx context.Context
	var micCancel context.CancelFunc
	if t.remote {
		micCtx, micCancel = context.WithTimeout(t.ctx, noSpeech+20*time.Second)
	} else {
		micCtx, micCancel = context.WithCancel(t.ctx)
	}
	if micCtx.Err() != nil || (t.remote && !t.session.a.ring.Visible()) {
		micCancel()
		return false
	}
	var mic *capsulad.Mic
	var err error
	if t.remote {
		mic, err = t.session.a.client.OpenDefaultAssistantMic(micCtx, inputFormat)
	} else {
		mic, err = t.session.a.client.OpenMicWithFormat(micCtx, activationID, t.conversationKey(), inputFormat)
	}
	if err == nil && micCtx.Err() != nil {
		_ = mic.Close()
		micCancel()
		return false
	}
	if err != nil {
		micCancel()
		if t.ctx.Err() != nil {
			return false
		}
		t.fail("microphone: %v", err)
		return false
	}
	defer func() {
		micCancel()
		_ = mic.Close()
		select {
		case <-mic.Done():
		case <-time.After(time.Second):
		}
	}()

	var revoked <-chan struct{}
	if t.remote {
		revoked = mic.Done()
		go func() {
			select {
			case <-revoked:
				micCancel()
			case <-micCtx.Done():
			}
		}()
	}
	captureActive := func() bool {
		return captureStillActive(micCtx, revoked) && (!t.remote || t.session.a.ring.Visible())
	}
	sendCaptured := func(pcm []byte) bool {
		return captureActive() && t.sendAudio(micCtx, pcm)
	}

	adapter := newCaptureAdapter()
	var pending []byte
	appendPending := func(tail []byte) {
		if len(tail) > 0 {
			pending = append(pending, tail...)
		}
	}
	configureFormat := func(format *capsulad.AudioFormat) bool {
		if format == nil {
			return true
		}
		tail, err := adapter.configure(*format)
		if err != nil {
			t.fail("%v", err)
			return false
		}
		appendPending(tail)
		return true
	}
	adaptChunk := func(pcm []byte, discontinuity bool) []byte {
		if discontinuity {
			adapter.reset()
			pending = pending[:0]
		}
		out := adapter.process(pcm)
		if len(pending) == 0 {
			return out
		}
		if len(out) == 0 {
			out, pending = pending, nil
			return out
		}
		joined := make([]byte, 0, len(pending)+len(out))
		joined = append(joined, pending...)
		joined = append(joined, out...)
		pending = nil
		return joined
	}
	flushCapture := func() bool {
		tail := adapter.flush()
		if len(pending) > 0 {
			if len(tail) == 0 {
				tail, pending = pending, nil
			} else {
				joined := make([]byte, 0, len(pending)+len(tail))
				joined = append(joined, pending...)
				joined = append(joined, tail...)
				tail, pending = joined, nil
			}
		}
		if len(tail) == 0 {
			return true
		}
		return sendCaptured(tail)
	}

	var endpointer speech.Endpointer
	preRoll := preRollMS
	if t.replyTo != "" {
		preRoll = 0
	}
	pre := newPreroll(preRoll)
	var lastGap time.Time
	var release <-chan struct{}
	if activationID != "" {
		release = t.activation.release
	}
	var speechDeadline <-chan time.Time
	var utteranceDeadline <-chan time.Time
	if release != nil {
		if !t.startServerTurn(micCtx) {
			return false
		}
		utteranceDeadline = time.After(20 * time.Second)
	} else {
		speechDeadline = time.After(noSpeech)
	}

	finishHeld := func() bool {
		if !t.hasStarted() {
			t.fail("no speech before hold-to-talk release")
			return false
		}
		if !t.hasEnded() {
			if !flushCapture() {
				return false
			}
			if !t.send(micCtx, protocol.TypeTurnEnd) {
				return false
			}
			t.markEnded()
		}
		t.setState(turnStateThinking)
		t.session.a.ring.Set(ring.StateThinking)
		return true
	}

	for {
		select {
		case <-micCtx.Done():
			return false
		case <-revoked:
			return false

		case <-speechDeadline:
			if activationID != "" {
				t.fail("no speech in the initial listening window")
			}
			return false

		case <-utteranceDeadline:
			return finishHeld()

		case <-release:
			for {
				select {
				case chunk, ok := <-mic.Chunks():
					if !ok {
						t.fail("microphone stream ended")
						return false
					}
					if chunk.Notice != nil && chunk.Notice.Code != "CLIENT_TOO_SLOW" {
						t.fail("microphone notice %s: %s", chunk.Notice.Code, chunk.Notice.Detail)
						return false
					}
					if !configureFormat(chunk.Format) {
						return false
					}
					if chunk.Chunk != nil {
						pcm := adaptChunk(chunk.Chunk.PCM, chunk.Chunk.Discontinuity)
						if len(pcm) > 0 && !sendCaptured(pcm) {
							return false
						}
					} else if len(pending) > 0 {
						if !sendCaptured(pending) {
							return false
						}
						pending = nil
					}
				default:
					return finishHeld()
				}
			}

		case control := <-t.controls:
			if !control.belongsTo(t.ID()) {
				continue
			}
			if !captureActive() {
				return false
			}
			switch control.kind {
			case controlListenEnd:
				if release != nil {
					continue
				}
				if t.hasStarted() {
					if !t.hasEnded() {
						if !flushCapture() || !t.send(micCtx, protocol.TypeTurnEnd) {
							return false
						}
						t.markEnded()
					}
					t.setState(turnStateThinking)
					t.session.a.ring.Set(ring.StateThinking)
					return true
				}
				return false
			case controlComplete:
				if t.remote && !t.hasStarted() {
					return false
				}
				t.markCompleted()
				t.markEnded()
				return t.hasStarted()
			case controlInterrupted:
				if t.remote {
					return false
				}
			case controlError:
				t.fail("server error during listening: %v", control.serverErr)
				return false
			}

		case chunk, ok := <-mic.Chunks():
			if !captureActive() {
				return false
			}
			if !ok {
				if t.ctx.Err() == nil {
					t.fail("microphone stream ended")
				}
				return false
			}
			if !configureFormat(chunk.Format) {
				return false
			}
			if chunk.Notice != nil {
				switch chunk.Notice.Code {
				case "CLIENT_TOO_SLOW":
					if time.Since(lastGap) > 500*time.Millisecond {
						lastGap = time.Now()
						t.session.log.Printf("opencapsula: microphone is behind: %s", chunk.Notice.Detail)
					}
					if !t.hasStarted() {
						pre.reset()
					}
					continue
				default:
					t.fail("microphone notice %s: %s", chunk.Notice.Code, chunk.Notice.Detail)
					return false
				}
			}
			if chunk.Chunk == nil {
				continue
			}
			discontinuity := chunk.Chunk.Discontinuity
			if discontinuity {
				if time.Since(lastGap) > 500*time.Millisecond {
					lastGap = time.Now()
					t.session.log.Printf("opencapsula: microphone gap dropped=%d",
						chunk.Chunk.DroppedFramesBefore)
				}
				endpointer.Gap()
				if !t.hasStarted() {
					pre.reset()
				}
			}
			pcm := adaptChunk(chunk.Chunk.PCM, discontinuity)
			if len(pcm) > 0 {
				t.session.a.ring.Observe(pcmLevel(pcm))
			}
			feed := speech.FeedLive
			if t.activation != nil && t.activation.activation.MonotonicTimeNS != 0 &&
				chunk.Chunk.MonotonicTimeNS != 0 &&
				chunk.Chunk.MonotonicTimeNS < t.activation.activation.MonotonicTimeNS {
				feed = speech.FeedCalibrate
				if t.activation.activation.MonotonicTimeNS-chunk.Chunk.MonotonicTimeNS < uint64(500*time.Millisecond) {
					feed = speech.FeedWarm
				}
			}
			events := endpointer.Observe(pcm, inputRate, feed)
			if t.replyTo != "" && events.Started {
				pre.reset()
				pre.limit = inputRate * preRollMS / 1000 * 2
			}
			if t.replyTo != "" && events.Rejected {
				pre.reset()
				pre.limit = 0
			}
			if feed != speech.FeedLive && release == nil {
				if len(pcm) > 0 {
					pre.add(pcm)
				}
				continue
			}
			if release != nil {
				if len(pcm) > 0 && !sendCaptured(pcm) {
					return false
				}
			} else if !t.hasStarted() {
				if endpointer.ConfirmedSpeech() || events.Ended {
					if !captureActive() || !t.startServerTurn(micCtx) || !pre.flush(t) {
						return false
					}
					if len(pcm) > 0 && !sendCaptured(pcm) {
						return false
					}
					speechDeadline = nil
					utteranceDeadline = time.After(20 * time.Second)
				} else if len(pcm) > 0 {
					pre.add(pcm)
				}
			} else {
				if len(pcm) > 0 && !sendCaptured(pcm) {
					return false
				}
			}
			if t.hasStarted() && release == nil && !t.ready.ServerVAD && events.Ended {
				if !captureActive() || !flushCapture() || !t.send(micCtx, protocol.TypeTurnEnd) {
					return false
				}
				t.markEnded()
				t.setState(turnStateThinking)
				t.session.a.ring.Set(ring.StateThinking)
				return true
			}
		}
	}
}

func (t *turn) startServerTurn(ctx context.Context) bool {
	t.mu.Lock()
	id := t.id
	if ctx.Err() != nil {
		t.mu.Unlock()
		return false
	}
	t.started = true
	t.mu.Unlock()
	t.session.mu.Lock()
	t.session.wireBlocked = false
	t.session.mu.Unlock()
	if !t.send(ctx, protocol.TypeTurnStart) {
		return false
	}
	t.session.log.Printf("opencapsula: turn %s speech started", id)
	return true
}

func (t *turn) awaitReply() bool {
	t.mu.Lock()
	completed := t.completed
	t.mu.Unlock()
	if completed {
		t.flushAudio()
		t.drainPlayback()
		return t.surfaceCommands.wait(t.ctx)
	}
	t.setState(turnStateThinking)
	t.session.a.ring.Set(ring.StateThinking)
	start := time.Now()
	last := start
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return false

		case pcm := <-t.audio:
			t.audioBytes.Add(-int64(len(pcm)))
			last = time.Now()
			if !t.writeAudio(pcm) {
				return false
			}

		case control := <-t.controls:
			if !control.belongsTo(t.ID()) {
				continue
			}
			last = time.Now()
			switch control.kind {
			case controlComplete:
				t.markCompleted()
				t.flushAudio()
				t.drainPlayback()
				return t.surfaceCommands.wait(t.ctx)
			case controlInterrupted:
				t.interrupt()
				t.dropAudio()
				t.setState(turnStateThinking)
				t.session.a.ring.Set(ring.StateThinking)
			case controlListenEnd:
				// The utterance already ended locally.
			case controlError:
				t.fail("server reported a turn error")
				return false
			}

		case <-ticker.C:
			if time.Since(last) > responseTimeout || time.Since(start) > maxTurn {
				t.fail("server did not finish the turn in time")
				t.sendCancel()
				return false
			}
		}
	}
}

// writeAudio opens the reply stream lazily and paces it through the sink.
func (t *turn) writeAudio(pcm []byte) bool {
	t.mu.Lock()
	sink := t.sink
	t.mu.Unlock()
	if sink == nil {
		var err error
		sink, err = newPlaybackSink(t.ctx, t.session.a.client, t.ready.OutputFormat, t.conversationKey())
		if err != nil {
			t.fail("playback open: %v", err)
			return false
		}
		t.mu.Lock()
		t.sink = sink
		t.replied = true
		t.mu.Unlock()
		t.setState(turnStateSpeaking)
		t.session.a.ring.Set(ring.StateSpeaking)
	} else {
		t.mu.Lock()
		t.replied = true
		t.mu.Unlock()
	}
	if err := sink.Write(pcm); err != nil {
		switch {
		case errors.Is(err, errPlaybackBackpressure):
			t.mu.Lock()
			t.playbackDropped = true
			logNow := time.Since(t.lastDrop) > 500*time.Millisecond
			if logNow {
				t.lastDrop = time.Now()
			}
			t.mu.Unlock()
			if logNow {
				t.session.log.Printf("opencapsula: playback is behind; dropping %d bytes", len(pcm))
			}
		case errors.Is(err, errPlaybackClosed):
			t.mu.Lock()
			t.playbackDropped = true
			t.mu.Unlock()
		default:
			t.fail("playback: %v", err)
			return false
		}
	}
	t.session.a.ring.Observe(pcmLevel(pcm))
	return true
}

func (t *turn) flushAudio() {
	for {
		select {
		case pcm := <-t.audio:
			t.audioBytes.Add(-int64(len(pcm)))
			if !t.writeAudio(pcm) {
				return
			}
		default:
			return
		}
	}
}

func (t *turn) dropAudio() {
	for {
		select {
		case pcm := <-t.audio:
			t.audioBytes.Add(-int64(len(pcm)))
		default:
			return
		}
	}
}

func (t *turn) drainPlayback() {
	t.mu.Lock()
	sink := t.sink
	t.mu.Unlock()
	if sink == nil {
		return
	}
	ctx, cancel := context.WithTimeout(t.ctx, turnCompleteDrain)
	defer cancel()
	if err := sink.Drain(ctx); err != nil {
		t.session.log.Printf("opencapsula: playback drain: %v", err)
		t.mu.Lock()
		t.playbackDropped = true
		t.mu.Unlock()
	}
	t.mu.Lock()
	if t.sink == sink {
		t.sink = nil
	}
	t.mu.Unlock()
}

func (t *turn) interrupt() {
	t.mu.Lock()
	if t.wireCancel != nil {
		t.wireCancel()
	}
	t.interrupted = true
	sink := t.sink
	t.sink = nil
	t.mu.Unlock()
	if sink != nil {
		sink.Abort()
	}
}

func (t *turn) send(ctx context.Context, kind protocol.Type) bool {
	if ctx.Err() != nil {
		return false
	}
	if err := t.session.link.SendMessage(ctx, t.turnMessage(kind)); err != nil {
		if ctx.Err() == nil {
			t.fail("send %s: %v", kind, err)
		}
		return false
	}
	return true
}

func (t *turn) turnMessage(kind protocol.Type) *protocol.Message {
	t.mu.Lock()
	id, replyTo := t.id, t.replyTo
	t.mu.Unlock()
	if kind != protocol.TypeTurnStart {
		replyTo = ""
	}
	return &protocol.Message{Type: kind, TurnID: id, ReplyTo: replyTo}
}

func (t *turn) sendAudio(ctx context.Context, pcm []byte) bool {
	if ctx.Err() != nil {
		return false
	}
	if err := t.session.link.SendAudio(ctx, pcm); err != nil {
		if ctx.Err() == nil {
			t.fail("send audio: %v", err)
		}
		return false
	}
	return true
}

func (t *turn) sendCancel() {
	message := t.takeCancel()
	if message == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = t.session.link.SendMessage(ctx, message)
}

func (t *turn) takeCancel() *protocol.Message {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.wireStopped = true
	if t.wireCancel != nil {
		t.wireCancel()
	}
	if t.cancelSent || (t.completed && (t.replyTo == "" || t.id != t.replyTo)) ||
		(!t.started && t.replyTo == "") {
		return nil
	}
	t.cancelSent = true
	id, replyTo := t.id, t.replyTo
	// Upstream treats cancelling the announcement's own turn ID as busy
	// (retry), not as a declined answer. Declines correlate via ReplyTo.
	if !t.started || id == replyTo {
		id = ""
	}
	return &protocol.Message{Type: protocol.TypeTurnCancel, TurnID: id, ReplyTo: replyTo}
}

func (t *turn) cleanup() {
	t.sendCancel()
	t.interrupt()
	t.setState(turnStateEnded)
	t.mu.Lock()
	conv := t.conversation
	t.mu.Unlock()
	if conv != nil {
		conv.Close()
	}
}

func (t *turn) fail(format string, args ...any) {
	// Surface commits take session.mu before checking the command context.
	// Take the same lock first so a commit and this terminal fence have one
	// order: a commit cannot pass its check and then land after failure.
	t.session.mu.Lock()
	t.mu.Lock()
	// Fence the current wire turn at the failure decision, before deferred
	// microphone cleanup or the error cue can block. Keep t.ctx alive so the
	// cue and cleanup retain their normal bounded lifetime.
	t.wireStopped = true
	if t.wireCancel != nil {
		t.wireCancel()
	}
	t.failed = true
	t.mu.Unlock()
	t.session.mu.Unlock()
	t.session.log.Printf("opencapsula: "+format, args...)
}

func (t *turn) hasStarted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started
}

func (t *turn) hasEnded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ended
}

func (t *turn) markEnded() {
	t.mu.Lock()
	t.ended = true
	t.mu.Unlock()
}

func (t *turn) markCompleted() {
	t.mu.Lock()
	if t.wireCancel != nil {
		t.wireCancel()
	}
	t.completed = true
	t.mu.Unlock()
}

// preroll keeps a bounded tail of pre-onset audio. Frames are not copied: the
// SDK hands each chunk a fresh slice owned by this consumer.
type preroll struct {
	frames [][]byte
	bytes  int
	limit  int
}

func newPreroll(ms int) *preroll {
	return &preroll{limit: inputRate * ms / 1000 * 2}
}

func (p *preroll) add(pcm []byte) {
	p.frames = append(p.frames, pcm)
	p.bytes += len(pcm)
	for p.bytes > p.limit && len(p.frames) > 1 {
		p.bytes -= len(p.frames[0])
		p.frames = p.frames[1:]
	}
	if p.bytes > p.limit && len(p.frames) == 1 {
		p.reset()
	}
}

func (p *preroll) flush(t *turn) bool {
	for _, frame := range p.frames {
		if !t.sendAudio(t.ctx, frame) {
			return false
		}
	}
	p.reset()
	return true
}

func (p *preroll) reset() {
	p.frames = p.frames[:0]
	p.bytes = 0
}
