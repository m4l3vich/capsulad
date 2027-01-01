package device

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/apps/cadence/internal/settings"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
)

const cadenceAppID = "org.capsulad.cadence"
const urlSchema = `{"type":"string","pattern":"^[Hh][Tt][Tt][Pp][Ss]?://.","maxLength":2047}`

const (
	urlSpeakerEndpoint = "audio.output.speaker"
	maxURLWorkers      = 4
	// A seek replays finite media from the start and discards decoded PCM up to
	// the target. One discard is bounded so a request can never trigger an
	// unbounded download; 10 MiB is about 327 s of 16 kHz mono PCM.
	maxSeekDiscardBytes = media.MaxBody
	// maxSeekPositionMS validates the raw position before duration or byte
	// arithmetic so a huge offset cannot overflow.
	maxSeekPositionMS = maxSeekDiscardBytes * 1000 / (media.PlaybackRate * 2)
)

func seekDuration(positionMS uint64) (time.Duration, bool) {
	if positionMS > maxSeekPositionMS {
		return 0, false
	}
	return time.Duration(positionMS) * time.Millisecond, true
}

var errSeekRestart = errors.New("cadence media seek restart")
var errSeekUnreachable = errors.New("cadence media seek target beyond finite end")

func urlDescriptor() *cadencev2.Descriptor {
	return &cadencev2.Descriptor{Id: "media.url", Version: 1, ConfigSchema: emptySchema, Commands: map[string]string{
		"play": `{"type":"object","required":["url"],"additionalProperties":false,"properties":{"url":` + urlSchema + `,"mode":{"enum":["session","overlay"]},"startMs":{"type":"integer","minimum":0},"metadata":{"type":"object","additionalProperties":false,"properties":{"title":{"type":"string"},"artist":{"type":"string"},"album":{"type":"string"},"artworkUrl":` + urlSchema + `}}}}`,
	}}
}

type urlArgs struct {
	URL      string `json:"url"`
	Mode     string `json:"mode"`
	StartMS  uint64 `json:"startMs"`
	Metadata struct {
		Title   string `json:"title"`
		Artist  string `json:"artist"`
		Album   string `json:"album"`
		Artwork string `json:"artworkUrl"`
	} `json:"metadata"`
}

func webURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2047 && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(raw, "\r\n\t ")
}

func mediaPolicy(cfg settings.Config) func(*url.URL, *capsulad.TCPOptions) error {
	origin, _ := url.Parse(cfg.BaseURL)
	return func(u *url.URL, opts *capsulad.TCPOptions) error {
		if !webURL(u.String()) {
			return media.ErrUnsupportedFormat
		}
		// Only the operator's configured server may use private addresses and its
		// private CA. Never send the device token, even to that origin.
		if origin != nil && u.Scheme == origin.Scheme && strings.EqualFold(u.Host, origin.Host) {
			opts.CAPEM = cfg.CAPEM
		} else {
			opts.PublicOnly = true
		}
		return nil
	}
}

type urlOutput interface {
	Write([]byte) error
	Close() error
	Abort() error
}

type conversationPlayback struct {
	playback *capsulad.Playback
	conv     *capsulad.Conversation
}

func (c *conversationPlayback) Write(pcm []byte) error { return c.playback.Write(pcm) }
func (c *conversationPlayback) Close() error {
	err := c.playback.Close()
	c.conv.Close()
	return err
}
func (c *conversationPlayback) Abort() error {
	err := c.playback.Abort()
	c.conv.Close()
	return err
}

type urlPlayer struct {
	mu               sync.Mutex
	current, pending *urlSession
	overlay          *urlSession
	watchers         map[chan struct{}]struct{}
	workers          sync.WaitGroup
	running          int
	closed           bool
	lastError        string
	revision         uint64
	fetch            func() *media.Fetch
	open             func(context.Context) (urlOutput, error)
	openOverlay      func(context.Context) (urlOutput, error)
}

// urlMeta is what a bounded probe learned about a media URL. A stream is
// seekable only when its format and response describe a finite direct item.
type urlMeta struct {
	seekable bool
	duration time.Duration
}

type urlSession struct {
	ctx          context.Context
	cancel       context.CancelFunc
	args         urlArgs
	resume       chan struct{}
	position     time.Duration
	seekable     bool
	duration     time.Duration
	overlay      bool
	started      bool
	replaced     bool
	pendingSeek  bool
	seekTarget   time.Duration
	cancelStream context.CancelFunc
	streamGen    uint64
}

func (b *Bridge) ConfigureMedia(config func() settings.Config) {
	b.urls.fetch = func() *media.Fetch {
		f := media.NewFetch()
		f.DialTimeout = 4 * time.Second
		f.SetURLPolicy(mediaPolicy(config()))
		return f
	}
	b.urls.open = func(ctx context.Context) (urlOutput, error) {
		return b.client.OpenPlayback(ctx, urlSpeakerEndpoint, capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: media.PlaybackRate, Channels: 1}, "")
	}
	b.urls.openOverlay = func(ctx context.Context) (urlOutput, error) {
		conv, err := b.client.BeginConversation(ctx, "")
		if err != nil {
			return nil, err
		}
		playback, err := b.client.OpenPlayback(ctx, urlSpeakerEndpoint, capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: media.PlaybackRate, Channels: 1}, conv.ID())
		if err != nil {
			conv.Close()
			return nil, err
		}
		return &conversationPlayback{playback: playback, conv: conv}, nil
	}
}

func (b *Bridge) CloseMedia() {
	p := &b.urls
	p.mu.Lock()
	p.closed = true
	p.stopLocked()
	if p.overlay != nil {
		p.overlay.cancel()
		p.overlay = nil
	}
	p.mu.Unlock()
	p.workers.Wait()
}

func (p *urlPlayer) changedLocked() {
	p.revision++
	for ch := range p.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Bridge) subscribeURL() (<-chan struct{}, func()) {
	p := &b.urls
	ch := make(chan struct{}, 1)
	p.mu.Lock()
	if p.watchers == nil {
		p.watchers = make(map[chan struct{}]struct{})
	}
	p.watchers[ch] = struct{}{}
	p.mu.Unlock()
	return ch, func() { p.mu.Lock(); delete(p.watchers, ch); p.mu.Unlock() }
}

func (b *Bridge) urlStatus() *mediaPlayer {
	p := &b.urls
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.current
	state := "PLAYBACK_PLAYING"
	actions := []string{"MEDIA_PAUSE", "MEDIA_STOP"}
	if s == nil {
		s = p.pending
		if s == nil {
			return nil
		}
		state = "PLAYBACK_BUFFERING"
		actions = []string{"MEDIA_STOP"}
	} else if s.resume != nil {
		state = "PLAYBACK_PAUSED"
		actions = []string{"MEDIA_PLAY", "MEDIA_STOP"}
	}
	if s == p.current && s.seekable {
		actions = append(actions, "MEDIA_SEEK")
	}
	md := s.args.Metadata
	return &mediaPlayer{PlayerID: mediaURLPlayerID, PlaybackState: state, SupportedActions: actions, Title: md.Title, Artist: md.Artist, Album: md.Album, DurationMS: uint64(s.duration.Milliseconds()), PositionMS: uint64(s.position.Milliseconds()), Revision: p.revision, AppName: "Cadence", SourceName: "URL audio", artwork: md.Artwork}
}

func (b *Bridge) addURLState(state *cadencev2.MediaSessionState) {
	p := &b.urls
	p.mu.Lock()
	defer p.mu.Unlock()
	if state.State == cadencev2.PlaybackState_PLAYBACK_STATE_IDLE {
		state.ErrorCode = p.lastError
	}
}

func (p *urlPlayer) stopLocked() {
	if p.pending != nil {
		p.pending.cancel()
		p.pending = nil
	}
	if p.current != nil {
		p.current.cancel()
		p.current = nil
	}
	p.lastError = ""
	p.changedLocked()
}

func (b *Bridge) urlControl(action string) bool {
	p := &b.urls
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.controlLocked(action)
}
func (p *urlPlayer) controlLocked(action string) bool {
	s := p.current
	if action == "stop" && (s != nil || p.pending != nil) {
		p.stopLocked()
		return true
	}
	if s == nil {
		return false
	}
	switch action {
	case "pause":
		if s.resume == nil {
			s.resume = make(chan struct{})
			p.changedLocked()
		}
	case "resume":
		if s.resume != nil {
			close(s.resume)
			s.resume = nil
			p.changedLocked()
		}
	default:
		return false
	}
	return true
}

func (p *urlPlayer) seekLocked(s *urlSession, positionMS uint64) (bool, string) {
	if s == nil || !s.seekable {
		return false, "unsupported"
	}
	target, ok := seekDuration(positionMS)
	if !ok {
		return false, "unsupported"
	}
	if s.duration > 0 && target >= s.duration {
		return false, "unsupported"
	}
	s.pendingSeek = true
	s.seekTarget = target
	s.position = target
	if s.cancelStream != nil {
		s.cancelStream()
	}
	p.changedLocked()
	return true, ""
}

func (b *Bridge) urlSeek(positionMS uint64) (bool, string) {
	p := &b.urls
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seekLocked(p.current, positionMS)
}

// DispatchMedia reserves a session before the next link command can arrive.
// A nil channel delegates other providers and non-media commands to the turn controller.
func (b *Bridge) DispatchMedia(ctx context.Context, cmd *cadencev2.CapabilityCommand) <-chan *cadencev2.CommandResult {
	if cmd.Capability != "media.url" && cmd.Capability != "media.player" {
		return nil
	}
	p := &b.urls
	p.mu.Lock()
	defer p.mu.Unlock()
	if cmd.Capability == "media.player" && p.current == nil && p.pending == nil {
		return nil
	}
	reply := make(chan *cadencev2.CommandResult, 1)
	respond := func(code string) <-chan *cadencev2.CommandResult { reply <- result(cmd, code, nil); return reply }
	if p.closed || ctx.Err() != nil {
		return respond("cancelled")
	}
	if cmd.Capability == "media.player" {
		if cmd.Name == "seek" {
			var args struct {
				Position *uint64 `json:"positionMs"`
			}
			if !decode(cmd.Json, &args) || args.Position == nil {
				return respond("invalid")
			}
			if p.current == nil {
				return respond("no_session")
			}
			accepted, detail := p.seekLocked(p.current, *args.Position)
			if !accepted {
				return respond(detail)
			}
			return respond("")
		}
		if cmd.Name != "pause" && cmd.Name != "resume" && cmd.Name != "stop" {
			return respond("unsupported")
		}
		var fields map[string]json.RawMessage
		if !decode(cmd.Json, &fields) || fields == nil || len(fields) > 0 {
			return respond("invalid")
		}
		if !p.controlLocked(cmd.Name) {
			return respond("no_session")
		}
		return respond("")
	}
	if cmd.Name != "play" {
		return respond("unsupported")
	}
	var args urlArgs
	if len(cmd.Json) > 16384 || !decode(cmd.Json, &args) || args.URL == "" {
		return respond("invalid")
	}
	if args.Mode != "" && args.Mode != "session" && args.Mode != "overlay" {
		return respond("invalid")
	}
	if !webURL(args.URL) {
		return respond("unsupported")
	}
	md := &args.Metadata
	if len(md.Title) > 255 || len(md.Album) > 255 || len(md.Artist) > 255 || (md.Artwork != "" && !webURL(md.Artwork)) {
		return respond("invalid")
	}
	if md.Title == "" {
		md.Title = "Cadence audio"
	}
	overlay := args.Mode == "overlay"
	// A cancelled native dial can finish after stop. Bound even those workers.
	if !overlay && p.pending != nil {
		return respond("busy")
	}
	if p.running >= maxURLWorkers {
		return respond("busy")
	}
	playCtx, cancel := context.WithCancel(ctx)
	s := &urlSession{ctx: playCtx, cancel: cancel, args: args, overlay: overlay}
	if overlay {
		if p.overlay != nil {
			p.overlay.replaced = true
			p.overlay.cancel()
		}
		p.overlay = s
	} else {
		p.pending = s
		p.lastError = ""
	}
	p.changedLocked()
	p.workers.Add(1)
	p.running++
	go p.play(s, cmd, reply)
	return reply
}

func (p *urlPlayer) probeMedia(ctx context.Context, fetch *media.Fetch, rawURL string) (urlMeta, error) {
	if fetch == nil {
		return urlMeta{}, errors.New("media: no fetcher")
	}
	probe, err := fetch.ProbeMedia(ctx, rawURL, "")
	if err != nil {
		return urlMeta{}, err
	}
	return urlMeta{seekable: probe.Seekable, duration: probe.Duration}, nil
}

func resetTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(0)
}

func (p *urlPlayer) play(s *urlSession, cmd *cadencev2.CapabilityCommand, reply chan<- *cadencev2.CommandResult) {
	defer p.workers.Done()
	defer s.cancel()
	fetch := p.fetch()
	defer fetch.Close()
	var out urlOutput
	started := false
	timedOut := false
	timeout := time.AfterFunc(5*time.Second, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if !s.started && s.ctx.Err() == nil {
			timedOut = true
			s.cancel()
		}
	})
	defer timeout.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()

	start, startValid := seekDuration(s.args.StartMS)
	var meta urlMeta
	var probeErr error
	if startValid {
		meta, probeErr = p.probeMedia(s.ctx, fetch, s.args.URL)
	}
	if s.args.StartMS > 0 {
		code := ""
		switch {
		case !startValid:
			code = "unsupported"
		case s.ctx.Err() != nil:
			code = "cancelled"
		case probeErr != nil:
			if errors.Is(probeErr, media.ErrUnsupportedFormat) {
				code = "unsupported"
			} else {
				code = "failed"
			}
		case !meta.seekable:
			code = "unsupported"
		case meta.duration > 0 && start >= meta.duration:
			code = "unsupported"
		}
		if code != "" {
			p.mu.Lock()
			if s.replaced {
				code = "replaced"
			} else if timedOut {
				code = "timeout"
			}
			p.running--
			if p.overlay == s {
				p.overlay = nil
			}
			if p.pending == s {
				p.pending = nil
			}
			p.changedLocked()
			reply <- result(cmd, code, nil)
			p.mu.Unlock()
			return
		}
	} else if probeErr != nil {
		// A default stream still plays when the bounded probe cannot classify it.
		meta = urlMeta{}
	}
	p.mu.Lock()
	if s.ctx.Err() != nil {
		p.running--
		if p.overlay == s {
			p.overlay = nil
		}
		if p.pending == s {
			p.pending = nil
		}
		code := "cancelled"
		if s.replaced {
			code = "replaced"
		} else if timedOut {
			code = "timeout"
		}
		p.changedLocked()
		reply <- result(cmd, code, nil)
		p.mu.Unlock()
		return
	}
	s.seekable = meta.seekable
	s.duration = meta.duration
	s.position = start
	p.changedLocked()
	p.mu.Unlock()

	var err error
	for {
		if s.ctx.Err() != nil {
			err = s.ctx.Err()
			break
		}
		p.mu.Lock()
		target := s.position
		if s.pendingSeek {
			target = s.seekTarget
			s.pendingSeek = false
		}
		s.position = target
		p.mu.Unlock()
		discard := target.Milliseconds() * media.PlaybackRate * 2 / 1000
		attemptCtx, cancelAttempt := context.WithCancel(s.ctx)
		p.mu.Lock()
		s.streamGen++
		gen := s.streamGen
		if s.ctx.Err() == nil {
			s.cancelStream = cancelAttempt
		}
		p.mu.Unlock()
		restart := false
		resetTimer(timer)
		err = fetch.StreamMedia(attemptCtx, s.args.URL, "", func(pcm []byte) error {
			if len(pcm)%2 != 0 {
				return media.ErrUnsupportedFormat
			}
			if discard > 0 {
				if int64(len(pcm)) <= discard {
					discard -= int64(len(pcm))
					return nil
				}
				pcm = pcm[discard:]
				discard = 0
				if len(pcm)%2 != 0 {
					pcm = pcm[:len(pcm)-1]
					if len(pcm) == 0 {
						return nil
					}
				}
			}
			for len(pcm) > 0 {
				select {
				case <-s.ctx.Done():
					return s.ctx.Err()
				case <-attemptCtx.Done():
					if s.ctx.Err() != nil {
						return s.ctx.Err()
					}
					restart = true
					return errSeekRestart
				case <-timer.C:
				}
				for {
					p.mu.Lock()
					resume := s.resume
					p.mu.Unlock()
					if resume == nil {
						break
					}
					select {
					case <-resume:
					case <-s.ctx.Done():
						return s.ctx.Err()
					case <-attemptCtx.Done():
						if s.ctx.Err() != nil {
							return s.ctx.Err()
						}
						restart = true
						return errSeekRestart
					}
				}
				if err := s.ctx.Err(); err != nil {
					return err
				}
				if out == nil {
					open := p.open
					if s.overlay && p.openOverlay != nil {
						open = p.openOverlay
					}
					stream, err := open(s.ctx)
					if err != nil {
						return err
					}
					out = stream
				}
				n := min(len(pcm), media.PlaybackRate*2/50)
				if err := out.Write(pcm[:n]); err != nil {
					return err
				}
				duration := time.Duration(n) * time.Second / (media.PlaybackRate * 2)
				p.mu.Lock()
				if s.ctx.Err() != nil {
					p.mu.Unlock()
					return s.ctx.Err()
				}
				if !started {
					timeout.Stop()
					if !s.overlay && p.current != nil {
						p.current.replaced = true
						p.current.cancel()
					}
					if !s.overlay {
						p.pending = nil
						p.current = s
					}
					started = true
					s.started = true
					p.changedLocked()
					reply <- result(cmd, "", nil)
				}
				s.position += duration
				p.mu.Unlock()
				timer.Reset(duration)
				pcm = pcm[n:]
			}
			return nil
		})
		p.mu.Lock()
		if s.streamGen == gen {
			s.cancelStream = nil
		}
		p.mu.Unlock()
		cancelAttempt()
		p.mu.Lock()
		pendingSeek := s.pendingSeek
		p.mu.Unlock()
		if restart || errors.Is(err, errSeekRestart) || pendingSeek {
			if s.ctx.Err() != nil {
				err = s.ctx.Err()
				break
			}
			if out != nil {
				_ = out.Abort()
				out = nil
			}
			continue
		}
		if discard > 0 && err == nil {
			if s.overlay || target > 0 {
				err = errSeekUnreachable
			}
		}
		break
	}
	p.mu.Lock()
	replaced := s.replaced
	wasTimedOut := timedOut
	p.mu.Unlock()
	if out != nil {
		if err == nil && started && s.ctx.Err() == nil && !replaced {
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
		} else {
			_ = out.Abort()
		}
	}
	code := ""
	switch {
	case replaced:
		code = "replaced"
	case s.ctx.Err() != nil:
		code = "cancelled"
	case s.overlay && !started && err == nil:
		code = "failed"
	case errors.Is(err, media.ErrUnsupportedFormat) || errors.Is(err, errSeekUnreachable) || (!started && err == nil):
		code = "unsupported"
	case err != nil:
		code = "failed"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running--
	if !started {
		if wasTimedOut {
			code = "timeout"
		}
		if s.overlay {
			if p.overlay == s {
				p.overlay = nil
			}
		} else if p.pending == s {
			p.pending = nil
			p.changedLocked()
		}
		reply <- result(cmd, code, nil)
	} else if s.overlay {
		if p.overlay == s {
			p.overlay = nil
		}
	} else if p.current == s {
		p.current = nil
		if code != "cancelled" {
			p.lastError = code
		}
		p.changedLocked()
	}
}
