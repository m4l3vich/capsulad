package capsulad

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	presentationService = "capsulad.framework.v1.PresentationService"
	audioService        = "capsulad.framework.v1.AudioService"
	assistantService    = "capsulad.framework.v1.AssistantService"
	settingsService     = "capsulad.framework.v1.SettingsService"

	presentationOpenTimeout = 5 * time.Second
	playbackDrainTimeout    = 30 * time.Second
)

// --- presentations ---------------------------------------------------------

type presentationReadyJSON struct {
	PresentationID string `json:"presentationId"`
	ResourceID     string `json:"resourceId"`
	HasValidFrame  bool   `json:"hasValidFrame"`
}

type presentationVisibilityJSON struct {
	Visible bool   `json:"visible"`
	Reason  string `json:"reason"`
}

type presentationOpenJSON struct {
	ResourceID string `json:"resourceId,omitempty"`
}

type presentationEventJSON struct {
	Ready      *presentationReadyJSON      `json:"ready"`
	Visibility *presentationVisibilityJSON `json:"visibility"`
}

// Presentation is one dynamic display/ring presentation.
type Presentation struct {
	resource string

	mu      sync.Mutex
	id      string
	visible bool

	call      *callHandle
	done      chan struct{}
	closeOnce sync.Once
}

// OpenPresentation creates a presentation on resourceID and waits for the
// framework's ready event.
func (c *Client) OpenPresentation(ctx context.Context, resourceID string) (*Presentation, error) {
	return c.openPresentation(ctx, resourceID, false)
}

// OpenCapturePresentation creates a presentation that is eligible only for an
// explicit capture. It can never become a configured baseline and never
// qualifies as a microphone indication.
func (c *Client) OpenCapturePresentation(ctx context.Context, resourceID string) (*Presentation, error) {
	return c.openPresentation(ctx, resourceID, true)
}

func (c *Client) openPresentation(ctx context.Context, resourceID string, captureOnly bool) (*Presentation, error) {
	method := "Open"
	if captureOnly {
		method = "OpenCaptureOnly"
	}
	ctx = orBackground(ctx)
	call, err := c.startCall(ctx, "", presentationService, method, callKindBidi, 0)
	if err != nil {
		return nil, err
	}
	if err := call.sendJSON(presentationRequest{
		Open: &presentationOpenJSON{ResourceID: resourceID},
	}); err != nil {
		call.release()
		return nil, err
	}

	p := &Presentation{resource: resourceID, call: call, done: make(chan struct{})}
	deadline := time.Now().Add(presentationOpenTimeout)
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
	}
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			call.release()
			return nil, context.DeadlineExceeded
		}
		payload, err := call.recvJSONTimeout(timeoutMillis(context.Background(), remaining))
		if err != nil {
			call.release()
			return nil, err
		}
		var event presentationEventJSON
		if err := unmarshalProtoJSON(payload, &event); err != nil {
			call.release()
			return nil, err
		}
		if event.Visibility != nil {
			p.mu.Lock()
			p.visible = event.Visibility.Visible
			p.mu.Unlock()
		}
		if event.Ready != nil {
			p.mu.Lock()
			p.id = event.Ready.PresentationID
			p.mu.Unlock()
			break
		}
	}
	go p.readLoop()
	return p, nil
}

func (p *Presentation) readLoop() {
	defer close(p.done)
	defer p.call.release()
	for {
		payload, err := p.call.recvJSON()
		if err != nil {
			return
		}
		var event presentationEventJSON
		if err := unmarshalProtoJSON(payload, &event); err != nil {
			continue
		}
		if event.Visibility != nil {
			p.mu.Lock()
			p.visible = event.Visibility.Visible
			p.mu.Unlock()
		}
	}
}

// ID is the runtime-assigned presentation ID.
func (p *Presentation) ID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.id
}

// Visible reports the last visibility event.
func (p *Presentation) Visible() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.visible
}

// Done closes when the presentation stream ends.
func (p *Presentation) Done() <-chan struct{} { return p.done }

func (p *Presentation) send(frame *presentationFrame) error {
	p.mu.Lock()
	call := p.call
	p.mu.Unlock()
	if call == nil {
		return ErrClosed
	}
	return call.sendJSON(presentationRequest{Frame: frame})
}

// Segment sends a segment frame. cells are per-digit masks; colon lights both
// separator dots.
func (p *Presentation) Segment(cells []uint16, colon bool) error {
	frame := &presentationFrame{Segment: &segmentFrame{Colon: colon}}
	for _, cell := range cells {
		frame.Segment.Cells = append(frame.Segment.Cells, segmentCell{Mask: uint32(cell)})
	}
	return p.send(frame)
}

// SegmentDots sends a segment frame with the two separator dots controlled
// independently.
func (p *Presentation) SegmentDots(cells []uint16, colonTop, colonBottom bool) error {
	frame := &presentationFrame{Segment: &segmentFrame{
		ColonTop: colonTop, ColonBottom: colonBottom,
	}}
	for _, cell := range cells {
		frame.Segment.Cells = append(frame.Segment.Cells, segmentCell{Mask: uint32(cell)})
	}
	return p.send(frame)
}

// Ring sends one ring frame.
func (p *Presentation) Ring(pixels []RGB) error {
	return p.send(&presentationFrame{Ring: &ringFrame{Pixels: pixels}})
}

// Indicator sends one raw RGB colour to a separate indicator presentation.
func (p *Presentation) Indicator(color RGB) error {
	return p.send(&presentationFrame{Indicator: &indicatorFrame{Color: color}})
}

// Effect shows a built-in ring effect with named parameters.
func (p *Presentation) Effect(effectID string, params map[string]any) error {
	arguments, err := presetArgs(params)
	if err != nil {
		return err
	}
	return p.send(&presentationFrame{RingEffect: &ringEffectFrame{
		EffectID: effectID, Arguments: arguments,
	}})
}

// Face shows a built-in segment face with named parameters.
func (p *Presentation) Face(faceID string, params map[string]any) error {
	arguments, err := presetArgs(params)
	if err != nil {
		return err
	}
	return p.send(&presentationFrame{SegmentFace: &segmentFaceFrame{
		FaceID: faceID, Arguments: arguments,
	}})
}

// Blank explicitly blanks the presentation, which counts as valid content.
func (p *Presentation) Blank() error {
	return p.send(&presentationFrame{Blank: &blankFrame{}})
}

// Close asks the framework to close the presentation and half-closes the
// stream. It is idempotent.
func (p *Presentation) Close() error {
	var err error
	p.closeOnce.Do(func() {
		if sendErr := p.call.sendJSON(presentationRequest{Close: &blankFrame{}}); sendErr != nil &&
			!errors.Is(sendErr, ErrClosed) {
			err = sendErr
		}
		if closeErr := p.call.halfClose(); closeErr != nil && err == nil &&
			!errors.Is(closeErr, ErrClosed) {
			err = closeErr
		}
	})
	return err
}

// --- preset discovery ------------------------------------------------------

// ListPresets discovers built-in effects and faces for a resource.
func (c *Client) ListPresets(ctx context.Context, resourceID string) ([]PresetInfo, error) {
	var response struct {
		Presets []PresetInfo `json:"presets"`
	}
	if err := c.unaryJSON(ctx, presentationService, "ListPresets", struct {
		ResourceID string `json:"resourceId,omitempty"`
	}{ResourceID: resourceID}, &response); err != nil {
		return nil, err
	}
	return response.Presets, nil
}

// --- playback --------------------------------------------------------------

// Playback is one independent PCM playback stream.
type Playback struct {
	call *callHandle
	done chan struct{}

	mu     sync.Mutex
	closed bool
	err    error
}

// OpenPlayback opens a playback stream. A zero AudioFormat selects the
// framework default (PCM s16le, 48000 Hz, stereo).
func (c *Client) OpenPlayback(ctx context.Context, endpoint string, format AudioFormat,
	conversationID string) (*Playback, error) {
	ctx = orBackground(ctx)
	client, err := c.clientHandle()
	if err != nil {
		return nil, err
	}
	if format.isZero() {
		format = DefaultAudioFormat()
	}
	handle, err := audioPlaybackOpenNative(client, endpoint, format, 0, conversationID)
	if err != nil {
		return nil, err
	}
	call := newCallHandle(handle, ctx, "playback")
	p := &Playback{call: call, done: make(chan struct{})}
	go p.readLoop()
	return p, nil
}

func (p *Playback) readLoop() {
	defer close(p.done)
	defer p.call.release()
	for {
		_, err := p.call.recvProto()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, ErrClosed) {
				p.mu.Lock()
				p.err = err
				p.mu.Unlock()
			}
			return
		}
	}
}

// Write enqueues one PCM chunk. The native engine copies the bytes before the
// call returns, so the caller may reuse pcm immediately. Frame count and
// timestamp are derived natively.
func (p *Playback) Write(pcm []byte) error {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return audioPlaybackWriteNative(p.call.value(), pcm, 0, 0, false, 0)
}

// Control sends FLUSH, PAUSE or RESUME.
func (p *Playback) Control(cmd PlaybackCommand) error {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return ErrClosed
	}
	return audioPlaybackControlNative(p.call.value(), cmd)
}

// Close half-closes the request side and waits for the framework to drain and
// end the stream, then releases the native handle. It is bounded and
// context-aware.
func (p *Playback) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	_ = p.call.halfClose()

	timer := time.NewTimer(playbackDrainTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
		p.mu.Lock()
		err := p.err
		p.mu.Unlock()
		return err
	case <-timer.C:
		_ = p.call.release()
		return &StatusError{Op: "playback close", Code: statusTimeout,
			Message: "timed out waiting for queued audio to drain"}
	case <-p.call.ctx.Done():
		_ = p.call.release()
		return p.call.ctx.Err()
	}
}

// Abort cancels playback immediately, discarding queued audio. Use Close for
// graceful drain.
func (p *Playback) Abort() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return p.call.release()
}

// --- microphone capture ----------------------------------------------------

type captureAudioStartedJSON struct {
	StreamID             string       `json:"streamId"`
	ActualFormat         *AudioFormat `json:"actualFormat"`
	IndicationWatchdogMS uint32       `json:"indicationWatchdogMs"`
}

// Mic is one fan-out microphone capture.
type Mic struct {
	chunks  chan MicChunk
	call    *callHandle
	done    chan struct{}
	stop    chan struct{}
	guarded bool
	err     error // published by closing done, never blocks revocation behind PCM

	closeOnce sync.Once
}

// OpenMic opens microphone capture for an activation using the framework's
// default format preference. Capture still delivers the backend's actual
// format; read MicChunk.Format.
func (c *Client) OpenMic(ctx context.Context, activationID, conversationID string) (*Mic, error) {
	return c.OpenMicWithFormat(ctx, activationID, conversationID, DefaultAudioFormat())
}

// OpenMicWithFormat opens microphone capture with an explicit format
// preference. The format is sent as CaptureAudioRequest.preferred_format; the
// daemon may still deliver the backend's capture format, which the started
// event reports as MicChunk.Format. A zero format selects DefaultAudioFormat.
func (c *Client) OpenMicWithFormat(ctx context.Context, activationID, conversationID string,
	format AudioFormat) (*Mic, error) {
	ctx = orBackground(ctx)
	client, err := c.clientHandle()
	if err != nil {
		return nil, err
	}
	if format.isZero() {
		format = DefaultAudioFormat()
	}
	handle, err := audioCaptureOpenNative(client, "audio.input.microphone", format,
		0, activationID, conversationID)
	if err != nil {
		return nil, err
	}
	m := &Mic{
		chunks: make(chan MicChunk, 8),
		call:   newCallHandle(handle, ctx, "microphone"),
		done:   make(chan struct{}),
		stop:   make(chan struct{}),
	}
	go m.readLoop()
	return m, nil
}

// OpenDefaultAssistantMic opens a framework-guarded microphone capture for the
// configured default assistant's reply path. It has no activation or pre-roll.
func (c *Client) OpenDefaultAssistantMic(ctx context.Context, format AudioFormat) (*Mic, error) {
	ctx = orBackground(ctx)
	if format.isZero() {
		format = DefaultAudioFormat()
	}
	call, err := c.startCall(ctx, "", audioService, "CaptureDefaultAssistant", callKindServerStream, 0)
	if err != nil {
		return nil, err
	}
	request := struct {
		EndpointID      string      `json:"endpointId,omitempty"`
		PreferredFormat AudioFormat `json:"preferredFormat,omitempty"`
	}{EndpointID: "audio.input.microphone", PreferredFormat: format}
	if err := call.sendJSON(request); err != nil {
		_ = call.release()
		return nil, err
	}
	if err := call.halfClose(); err != nil {
		_ = call.release()
		return nil, err
	}
	m := &Mic{
		chunks:  make(chan MicChunk),
		call:    call,
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
		guarded: true,
	}
	go m.readLoop()
	return m, nil
}

func (m *Mic) readLoop() {
	defer close(m.chunks)
	defer close(m.done)
	defer m.call.release()

	var format *AudioFormat
	var streamID string
	var dropped uint64
	for {
		event, status, detail := audioCaptureRecvNative(m.call.value(), waitForever)
		if status != statusOK {
			if status != statusEndOfStream {
				m.err = nativeError("microphone", status, detail)
				if detail != "" && errors.Is(m.err, ErrClosed) {
					m.err = fmt.Errorf("microphone: %s: %w", detail, m.err)
				}
			}
			return
		}

		switch event.kind {
		case 1: // started
			var started captureAudioStartedJSON
			if err := unmarshalProtoJSON(event.json, &started); err != nil {
				continue
			}
			if started.ActualFormat != nil {
				copied := *started.ActualFormat
				format = &copied
			}
			streamID = started.StreamID
			startedChunk := MicChunk{Format: format, StreamID: streamID}
			if m.guarded {
				// A missed Started event must not delay terminal detection.
				select {
				case m.chunks <- startedChunk:
				case <-m.stop:
					return
				default:
				}
				continue
			}
			select {
			case m.chunks <- startedChunk:
			case <-m.stop:
				return
			}
		case 2: // chunk
			chunk := &AudioChunk{
				Sequence:            event.sequence,
				FirstFrame:          event.firstFrame,
				MonotonicTimeNS:     event.monotonic,
				FrameCount:          event.frameCount,
				PCM:                 event.pcm,
				Discontinuity:       event.discontinuity,
				DroppedFramesBefore: event.dropped,
			}
			// Do not block the guarded reader behind a slow PCM consumer:
			// it must still observe a terminal revocation and close Done.
			if m.guarded {
				chunk.DroppedFramesBefore += dropped
				chunk.Discontinuity = chunk.Discontinuity || dropped != 0
				select {
				case m.chunks <- MicChunk{Chunk: chunk, Format: format, StreamID: streamID}:
					dropped = 0
				case <-m.stop:
					return
				default:
					dropped = chunk.DroppedFramesBefore + uint64(chunk.FrameCount)
				}
				continue
			}
			select {
			case m.chunks <- MicChunk{Chunk: chunk, Format: format}:
			case <-m.stop:
				return
			}
		case 3: // notice
			var notice AudioNotice
			if err := unmarshalProtoJSON(event.json, &notice); err != nil {
				continue
			}
			if m.guarded {
				if notice.Code != "CLIENT_TOO_SLOW" {
					m.err = fmt.Errorf("microphone: %s: %s", notice.Code, notice.Detail)
					return
				}
				continue
			}
			select {
			case m.chunks <- MicChunk{Notice: &notice}:
			case <-m.stop:
				return
			}
		}
	}
}

// Chunks streams capture events; it closes when the capture ends.
func (m *Mic) Chunks() <-chan MicChunk { return m.chunks }

// Done closes when the capture stream ends.
func (m *Mic) Done() <-chan struct{} { return m.done }

// Err reports the terminal capture error after Done or Chunks closes.
// It returns nil while capturing and at a clean end of stream.
func (m *Mic) Err() error {
	select {
	case <-m.done:
		return m.err
	default:
		return nil
	}
}

// Close cancels the capture and releases the native handle.
func (m *Mic) Close() error {
	var err error
	m.closeOnce.Do(func() {
		close(m.stop)
		err = m.call.release()
	})
	return err
}

// --- assistant conversations ----------------------------------------------

type conversationEventJSON struct {
	Started *struct {
		ConversationID string `json:"conversationId"`
	} `json:"started"`
	Notice *AudioNotice `json:"notice"`
}

// Conversation is a ducking lifetime marker for one assistant activation.
type Conversation struct {
	id   string
	call *callHandle
	once sync.Once
}

// BeginConversation starts the conversation lifetime for activationID.
func (c *Client) BeginConversation(ctx context.Context, activationID string) (*Conversation, error) {
	return c.beginConversation(ctx, activationID, false)
}

// BeginSpeakerControlConversation consumes an activation's one-shot speaker
// control grant. Keep the returned conversation open while issuing commands.
func (c *Client) BeginSpeakerControlConversation(ctx context.Context, activationID string) (*Conversation, error) {
	return c.beginConversation(ctx, activationID, true)
}

func (c *Client) beginConversation(ctx context.Context, activationID string, speakerControl bool) (*Conversation, error) {
	ctx = orBackground(ctx)
	call, err := c.startCall(ctx, "", assistantService, "BeginConversation", callKindServerStream, 0)
	if err != nil {
		return nil, err
	}
	if err := call.sendJSON(struct {
		ActivationID   string `json:"activationId,omitempty"`
		SpeakerControl bool   `json:"speakerControl,omitempty"`
	}{ActivationID: activationID, SpeakerControl: speakerControl}); err != nil {
		call.release()
		return nil, err
	}
	if err := call.halfClose(); err != nil {
		call.release()
		return nil, err
	}
	payload, err := call.recvJSONTimeout(timeoutMillis(ctx, 10*time.Second))
	if err != nil {
		call.release()
		return nil, err
	}
	var event conversationEventJSON
	if err := unmarshalProtoJSON(payload, &event); err != nil {
		call.release()
		return nil, err
	}
	if event.Started == nil || event.Started.ConversationID == "" {
		call.release()
		if event.Notice != nil && event.Notice.Detail != "" {
			return nil, fmt.Errorf("capsulad: conversation did not start: %s", event.Notice.Detail)
		}
		return nil, fmt.Errorf("capsulad: conversation did not start")
	}
	conversation := &Conversation{id: event.Started.ConversationID, call: call}
	go func() {
		// Drain notices so the stream does not back up.
		for {
			if _, err := call.recvProto(); err != nil {
				call.release()
				return
			}
		}
	}()
	return conversation, nil
}

// ID is the framework conversation ID.
func (k *Conversation) ID() string { return k.id }

// Close ends the conversation marker. It is idempotent.
func (k *Conversation) Close() {
	k.once.Do(func() {
		_ = k.call.release()
	})
}

// --- settings and mixer state ---------------------------------------------

// UserSettings returns the device-wide settings snapshot and its revision.
//
// Device settings are a local-administrator operation: a supervised app
// receives PermissionDenied. Per-turn rules an assistant needs (for example
// hold-to-talk) arrive on its Activation instead, and app configuration is
// available through the application-configuration methods.
func (c *Client) UserSettings(ctx context.Context) (UserSettings, uint64, error) {
	var snapshot struct {
		Revision uint64        `json:"revision"`
		Values   *UserSettings `json:"values"`
	}
	if err := c.unaryJSON(ctx, settingsService, "GetSettings", struct{}{}, &snapshot); err != nil {
		return UserSettings{}, 0, err
	}
	if snapshot.Values == nil {
		return UserSettings{}, snapshot.Revision, nil
	}
	return *snapshot.Values, snapshot.Revision, nil
}

// AudioState returns the current system mixer and mute state.
func (c *Client) AudioState(ctx context.Context) (AudioState, error) {
	var state AudioState
	err := c.unaryJSON(ctx, audioService, "GetAudioState", struct{}{}, &state)
	return state, err
}

// WatchAudioState delivers a snapshot first and coalesced updates thereafter.
// It runs onState synchronously until the stream ends or ctx is canceled.
func (c *Client) WatchAudioState(ctx context.Context, onState func(AudioState)) error {
	return watchSnapshots(ctx, c, audioService, "WatchAudioState", onState)
}

// AssistantLights reports the baseline switches, not temporary captures.
type AssistantLights struct {
	Lights          bool    `json:"lights"`
	Clock           bool    `json:"clock"`
	ClockBrightness float32 `json:"clockBrightness"`
	ClockAutomatic  bool    `json:"clockAutomatic"`
}

func (c *Client) AssistantLights(ctx context.Context) (AssistantLights, error) {
	var state AssistantLights
	err := c.unaryJSON(ctx, assistantService, "GetAssistantLights", struct{}{}, &state)
	return state, err
}

// SetAssistantLights preserves any switch passed as nil.
func (c *Client) SetAssistantLights(ctx context.Context, lights, clock *bool) (AssistantLights, error) {
	var state AssistantLights
	err := c.unaryJSON(ctx, assistantService, "SetAssistantLights", struct {
		Lights *bool `json:"lights,omitempty"`
		Clock  *bool `json:"clock,omitempty"`
	}{lights, clock}, &state)
	return state, err
}

func (c *Client) WatchAssistantLights(ctx context.Context, onState func(AssistantLights)) error {
	return watchSnapshots(ctx, c, assistantService, "WatchAssistantLights", onState)
}

func watchSnapshots[T any](ctx context.Context, c *Client, service, method string, onState func(T)) error {
	if onState == nil {
		return errors.New("capsulad: state callback is required")
	}
	ctx = orBackground(ctx)
	call, err := c.startCall(ctx, "", service, method, callKindServerStream, 0)
	if err != nil {
		return err
	}
	defer call.release()
	if err := call.sendJSON(struct{}{}); err != nil {
		return err
	}
	if err := call.halfClose(); err != nil {
		return err
	}
	for {
		payload, err := call.recvJSON()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		var state T
		if err := unmarshalProtoJSON(payload, &state); err != nil {
			return err
		}
		onState(state)
	}
}

// PlayAssistantError requests the framework's terminal failure cue.
func (c *Client) PlayAssistantError(ctx context.Context) error {
	return c.unaryJSON(ctx, assistantService, "PlayAssistantError", struct{}{}, nil)
}

// SetMasterVolume persists the device master volume, in [0,1], and returns the
// updated mixer state. Local administrators may always call it. A supervised
// app may call it only from the installed AirPlay 2 receiver's authenticated
// READY run; every other app receives PERMISSION_DENIED. A host without
// process peer credentials (the simulator) refuses the app path.
//
// The level is the same durable setting the physical keys and the Web UI
// change. It is not a per-app gain: the mixer still applies it once after
// summing app streams.
func (c *Client) SetMasterVolume(ctx context.Context, volume float32) (AudioState, error) {
	var state AudioState
	err := c.unaryJSON(ctx, audioService, "SetMasterVolume", struct {
		Volume float32 `json:"volume,omitempty"`
	}{Volume: volume}, &state)
	return state, err
}

// ListAudioEndpoints discovers available capture and playback endpoints.
func (c *Client) ListAudioEndpoints(ctx context.Context) ([]AudioEndpoint, error) {
	var response struct {
		Endpoints []AudioEndpoint `json:"endpoints"`
	}
	if err := c.unaryJSON(ctx, audioService, "ListEndpoints", struct{}{}, &response); err != nil {
		return nil, err
	}
	return response.Endpoints, nil
}

// unaryJSON performs a bounded unary framework call and decodes the response.
func (c *Client) unaryJSON(ctx context.Context, service, method string, request, response any) error {
	ctx = orBackground(ctx)
	call, err := c.startCall(ctx, "", service, method, callKindUnary, 10*time.Second)
	if err != nil {
		return err
	}
	defer call.release()

	payload, err := marshalProtoJSON(request)
	if err != nil {
		return err
	}
	if err := call.sendJSONNative(payload); err != nil {
		return err
	}
	if err := call.halfClose(); err != nil {
		return err
	}
	var first []byte
	for {
		message, err := call.recvJSON()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if first == nil {
			first = message
		}
	}
	if response != nil && first != nil {
		return unmarshalProtoJSON(first, response)
	}
	return nil
}
