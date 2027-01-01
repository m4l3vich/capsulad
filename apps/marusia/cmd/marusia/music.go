package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
)

const musicService = "capsulad.contracts.media.v1.MediaPlayerService"
const musicID = "marusia"

type musicTrack struct {
	URL    string `json:"url"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
}
type musicPlayer struct {
	mu                      sync.Mutex
	tracks                  []musicTrack
	index                   int
	repeatTrack, repeatList int
	cancel                  context.CancelFunc
	preloadCancel           context.CancelFunc
	probeCancel             context.CancelFunc
	probes                  map[chan struct{}]struct{}
	paused, buffering       bool
	revision                uint64
	wake                    chan struct{}
	watchers                map[chan struct{}]struct{}
	jobs                    map[chan struct{}]context.CancelFunc
	playbackDone            <-chan struct{}
	itemGen                 uint64
	seekGen                 uint64
	seekFromMS              uint64
	positionMS              uint64
	durationMS              uint64
	seekable                bool
	probedGen               uint64
}

func (p *musicPlayer) cancelProbeLocked() []chan struct{} {
	if p.probeCancel != nil {
		p.probeCancel()
		p.probeCancel = nil
	}
	if len(p.probes) == 0 {
		return nil
	}
	done := make([]chan struct{}, 0, len(p.probes))
	for ch := range p.probes {
		done = append(done, ch)
	}
	return done
}

// resetItemLocked starts a new playback item: a new track, a repeat, or a
// playlist navigation. A seek within the same item keeps this state.
func (p *musicPlayer) resetItemLocked() {
	p.itemGen++
	p.seekGen = 0
	p.seekFromMS = 0
	p.positionMS = 0
	p.durationMS = 0
	p.seekable = false
	p.buffering = true
	p.cancelProbeLocked()
}

func (p *musicPlayer) changed() {
	p.revision++
	for ch := range p.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if p.wake != nil {
		close(p.wake)
		p.wake = make(chan struct{})
	}
}
func (p *musicPlayer) startJobLocked(cancel context.CancelFunc, work func()) <-chan struct{} {
	if p.jobs == nil {
		p.jobs = make(map[chan struct{}]context.CancelFunc)
	}
	done := make(chan struct{})
	p.jobs[done] = cancel
	go func() { defer func() { p.mu.Lock(); delete(p.jobs, done); close(done); p.mu.Unlock() }(); work() }()
	return done
}
func (p *musicPlayer) stop() {
	p.mu.Lock()
	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}
	if p.preloadCancel != nil {
		p.preloadCancel()
		p.preloadCancel = nil
	}
	probes := p.cancelProbeLocked()
	jobs := make([]chan struct{}, 0, len(p.jobs))
	for done, cancel := range p.jobs {
		cancel()
		jobs = append(jobs, done)
	}
	p.tracks = nil
	p.index = 0
	p.repeatTrack = 0
	p.repeatList = 0
	p.paused = false
	p.buffering = false
	p.itemGen++
	p.seekGen = 0
	p.seekFromMS = 0
	p.positionMS = 0
	p.durationMS = 0
	p.seekable = false
	p.changed()
	p.mu.Unlock()
	for _, done := range jobs {
		<-done
	}
	for _, done := range probes {
		<-done
	}
}
func (p *musicPlayer) state() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil || p.index < 0 || p.index >= len(p.tracks) {
		return map[string]any{"present": false, "playing": false}
	}
	t := p.tracks[p.index]
	return map[string]any{"present": true, "playing": !p.paused, "title": t.Title, "artist": t.Artist, "source": "Marusia", "seekable": p.seekable, "positionMs": p.positionMS, "durationMs": p.durationMS}
}
func (p *musicPlayer) snapshot() []any {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil || p.index < 0 || p.index >= len(p.tracks) {
		return []any{}
	}
	t := p.tracks[p.index]
	state := "PLAYBACK_PLAYING"
	actions := []string{"MEDIA_PAUSE", "MEDIA_STOP"}
	if p.paused {
		state = "PLAYBACK_PAUSED"
		actions = []string{"MEDIA_PLAY", "MEDIA_STOP"}
	} else if p.buffering {
		state = "PLAYBACK_BUFFERING"
	}
	if p.seekable {
		actions = append(actions, "MEDIA_SEEK")
	}
	if p.index+1 < len(p.tracks) {
		actions = append(actions, "MEDIA_SKIP_NEXT")
	}
	if p.index > 0 {
		actions = append(actions, "MEDIA_SKIP_PREVIOUS")
	}
	status := map[string]any{"playerId": musicID, "playbackState": state, "supportedActions": actions, "appName": "Marusia", "sourceName": "Marusia", "title": t.Title, "artist": t.Artist, "positionMs": fmt.Sprint(p.positionMS), "revision": fmt.Sprint(p.revision)}
	if p.durationMS > 0 {
		status["durationMs"] = fmt.Sprint(p.durationMS)
	}
	return []any{status}
}
func (p *musicPlayer) control(action string) bool {
	p.mu.Lock()
	if p.cancel == nil {
		p.mu.Unlock()
		return false
	}
	var probes []chan struct{}
	switch action {
	case "play":
		p.paused = false
	case "pause":
		p.paused = true
	case "stop":
		p.cancel()
		p.cancel = nil
		p.tracks = nil
		p.index = 0
		p.paused = false
		p.buffering = false
		probes = p.cancelProbeLocked()
		p.itemGen++
		p.seekGen = 0
		p.seekFromMS = 0
		p.positionMS = 0
		p.durationMS = 0
		p.seekable = false
	case "next":
		if p.index+1 >= len(p.tracks) {
			p.mu.Unlock()
			return false
		}
		p.index++
		p.repeatTrack = 0
		p.resetItemLocked()
	case "previous":
		if p.index <= 0 {
			p.mu.Unlock()
			return false
		}
		p.index--
		p.repeatTrack = 0
		p.resetItemLocked()
	default:
		p.mu.Unlock()
		return false
	}
	p.changed()
	p.mu.Unlock()
	for _, done := range probes {
		<-done
	}
	return true
}

// seek restarts the current seekable track at an absolute position. The
// playback worker discards decoded PCM up to that position; live or
// unconfirmed streams are rejected rather than acknowledging a seek they
// cannot perform.
func (p *musicPlayer) seek(positionMS uint64) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel == nil || p.index < 0 || p.index >= len(p.tracks) {
		return false, "no active music"
	}
	if !p.seekable {
		return false, "track is not seekable"
	}
	if positionMS > maxMusicSeekMS || positionMS*musicBytesPerMS > maxMusicDiscardBytes {
		return false, "seek position too large"
	}
	if p.durationMS > 0 && positionMS > p.durationMS {
		return false, "seek position out of range"
	}
	p.seekFromMS = positionMS
	p.positionMS = positionMS
	p.seekGen++
	p.buffering = true
	p.changed()
	return true, ""
}
func (a *app) startMusic(tracks []musicTrack, appendTracks bool, protocol *vkclient.Client) error {
	if len(tracks) == 0 || len(tracks) > 256 {
		return errors.New("invalid music queue")
	}
	for _, t := range tracks {
		if t.URL == "" {
			return errors.New("music track has no URL")
		}
	}
	p := &a.music
	p.mu.Lock()
	if appendTracks && p.cancel != nil {
		if len(p.tracks)+len(tracks) > 256 {
			p.mu.Unlock()
			return errors.New("music queue too large")
		}
		p.tracks = append(p.tracks, tracks...)
		p.changed()
		p.mu.Unlock()
		return nil
	}
	if p.cancel != nil {
		p.cancel()
	}
	previous := p.playbackDone
	ctx, cancel := context.WithCancel(a.ctx)
	p.cancel = cancel
	p.cancelProbeLocked()
	p.tracks = tracks
	p.index = 0
	p.repeatTrack = 0
	p.repeatList = 0
	p.paused = false
	p.buffering = true
	p.itemGen++
	p.seekGen = 0
	p.seekFromMS = 0
	p.positionMS = 0
	p.durationMS = 0
	p.seekable = false
	p.wake = make(chan struct{})
	p.changed()
	p.playbackDone = p.startJobLocked(cancel, func() {
		if previous != nil {
			<-previous
		}
		if ctx.Err() == nil {
			a.runMusic(ctx, protocol)
		}
	})
	p.mu.Unlock()
	return nil
}

const maxMusicSeekMS = 4 * 60 * 60 * 1000
const musicBytesPerMS = vkclient.SampleRate * 2 / 1000
const maxMusicDiscardBytes = media.MaxBody

func (a *app) runMusic(ctx context.Context, protocol *vkclient.Client) {
	p := &a.music
	defer func() {
		p.mu.Lock()
		if p.cancel != nil && ctx.Err() == nil {
			p.cancel()
			p.cancel = nil
			p.tracks = nil
			p.index = 0
			p.paused = false
			p.buffering = false
			p.seekable = false
			p.durationMS = 0
			p.positionMS = 0
			p.seekFromMS = 0
			p.seekGen = 0
			p.itemGen++
			p.probedGen = p.itemGen
			p.cancelProbeLocked()
			p.changed()
		}
		p.mu.Unlock()
	}()
	for {
		p.mu.Lock()
		if ctx.Err() != nil || p.cancel == nil || p.index < 0 || p.index >= len(p.tracks) {
			p.mu.Unlock()
			return
		}
		index := p.index
		track := p.tracks[index]
		itemGen := p.itemGen
		seekGen := p.seekGen
		startMS := p.seekFromMS
		p.positionMS = startMS
		p.buffering = true
		if p.probedGen != itemGen {
			p.probedGen = itemGen
			p.cancelProbeLocked()
			probeCtx, probeCancel := context.WithCancel(a.ctx)
			p.probeCancel = probeCancel
			done := make(chan struct{})
			if p.probes == nil {
				p.probes = make(map[chan struct{}]struct{})
			}
			p.probes[done] = struct{}{}
			auth := ""
			if protocol != nil {
				auth = mediaAuthorization(track.URL, vendorOrigin(protocol.BaseURL()), authorization(protocol))
			}
			probe := probeMusicTrack
			go func(index int, itemGen uint64, rawURL, auth string) {
				defer func() {
					p.mu.Lock()
					delete(p.probes, done)
					p.mu.Unlock()
					close(done)
				}()
				defer probeCancel()
				info, err := probe(probeCtx, a.fetch, rawURL, auth)
				if err != nil || !info.Seekable {
					return
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if p.cancel == nil || p.itemGen != itemGen || p.index != index || probeCtx.Err() != nil {
					return
				}
				if !p.seekable || (info.DurationMS > 0 && p.durationMS == 0) {
					p.seekable = true
					if info.DurationMS > 0 {
						p.durationMS = info.DurationMS
					}
					p.changed()
				}
			}(index, itemGen, track.URL, auth)
		}
		p.changed()
		p.mu.Unlock()
		trackCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				p.mu.Lock()
				changed := p.index != index || p.itemGen != itemGen || p.seekGen != seekGen || p.cancel == nil
				wake := p.wake
				p.mu.Unlock()
				if changed {
					cancel()
					return
				}
				select {
				case <-trackCtx.Done():
					return
				case <-wake:
				}
			}
		}()
		playback, err := openMusicOutput(trackCtx, a.client)
		if err == nil {
			var next time.Time
			discard := uint64(startMS) * musicBytesPerMS
			var written uint64
			auth := ""
			if protocol != nil {
				auth = mediaAuthorization(track.URL, vendorOrigin(protocol.BaseURL()), authorization(protocol))
			}
			err = a.fetch.StreamMedia(trackCtx, track.URL, auth, func(data []byte) error {
				for len(data) > 0 {
					p.mu.Lock()
					paused := p.paused
					changed := p.index != index || p.itemGen != itemGen || p.seekGen != seekGen || p.cancel == nil
					wake := p.wake
					p.mu.Unlock()
					if changed {
						return context.Canceled
					}
					if paused {
						select {
						case <-trackCtx.Done():
							return trackCtx.Err()
						case <-wake:
							next = time.Time{}
							continue
						}
					}
					if discard > 0 {
						n := uint64(len(data))
						if n > discard {
							n = discard
						}
						if n%2 == 1 && n > 1 {
							n--
						}
						discard -= n
						data = data[n:]
						continue
					}
					p.mu.Lock()
					if p.buffering && !changed {
						p.buffering = false
						p.changed()
					}
					p.mu.Unlock()
					if delay := time.Until(next); delay > 0 {
						timer := time.NewTimer(delay)
						select {
						case <-trackCtx.Done():
							timer.Stop()
							return trackCtx.Err()
						case <-timer.C:
						}
					}
					n := len(data)
					if n > 640 {
						n = 640
					}
					if err := playback.Write(data[:n]); err != nil {
						return err
					}
					written += uint64(n)
					position := uint64(startMS) + written/musicBytesPerMS
					p.mu.Lock()
					if p.index == index && p.itemGen == itemGen && p.seekGen == seekGen {
						p.positionMS = position
					}
					p.mu.Unlock()
					next = time.Now().Add(time.Duration(n) * time.Second / (vkclient.SampleRate * 2))
					data = data[n:]
				}
				return nil
			})
			if err == nil && trackCtx.Err() == nil {
				_ = playback.Close()
			} else {
				_ = playback.Abort()
			}
		}
		cancel()
		<-done
		p.mu.Lock()
		if ctx.Err() != nil || p.cancel == nil {
			p.mu.Unlock()
			return
		}
		if p.index == index && p.itemGen == itemGen && p.seekGen != seekGen {
			// A seek interrupted this stream; replay the same item from the
			// new position without advancing the queue or resetting state.
			p.buffering = true
			p.mu.Unlock()
			continue
		}
		advanced := false
		if p.index == index && p.itemGen == itemGen {
			advanced = true
			if err == nil && (p.repeatTrack == -1 || p.repeatTrack > 1) {
				if p.repeatTrack > 1 {
					p.repeatTrack--
				}
			} else {
				p.repeatTrack = 0
				p.index++
			}
		}
		if p.index >= len(p.tracks) {
			if advanced && err == nil && (p.repeatList == -1 || p.repeatList > 1) {
				if p.repeatList > 1 {
					p.repeatList--
				}
				p.index = 0
			} else {
				p.mu.Unlock()
				return
			}
		}
		if advanced {
			p.resetItemLocked()
		}
		p.changed()
		p.mu.Unlock()
	}
}

type musicOutput interface {
	Write([]byte) error
	Close() error
	Abort() error
}

var openMusicOutput = func(ctx context.Context, client *capsulad.Client) (musicOutput, error) {
	playback, err := client.OpenPlayback(ctx, outputEndpoint, capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: vkclient.SampleRate, Channels: 1}, "")
	if err != nil {
		return nil, err
	}
	return playback, nil
}

func parseMusicPosition(raw json.RawMessage) (uint64, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, errors.New("missing seek position")
	}
	if strings.HasPrefix(text, "\"") {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return 0, errors.New("invalid seek position")
		}
		text = value
	}
	position, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, errors.New("invalid seek position")
	}
	return position, nil
}

type musicProbeInfo struct {
	Seekable   bool
	DurationMS uint64
}

// probeMusicTrack classifies the current track as finite/seekable. It never
// downloads more than a bounded playlist or prefix. A live stream, an
// unsupported container or a probe failure leaves MEDIA_SEEK unadvertised.
var probeMusicTrack = defaultMusicProbe

func defaultMusicProbe(ctx context.Context, fetch *media.Fetch, rawURL, auth string) (musicProbeInfo, error) {
	if fetch == nil {
		return musicProbeInfo{}, errors.New("music: no media fetcher")
	}
	probe, err := fetch.ProbeMedia(ctx, rawURL, auth)
	if err != nil {
		return musicProbeInfo{}, err
	}
	return musicProbeInfo{Seekable: probe.Seekable, DurationMS: uint64(probe.Duration / time.Millisecond)}, nil
}

func (a *app) serveMusic() error {
	a.client.Handle(musicService, "Seek", func(_ context.Context, c *capsulad.ServerCall) {
		var r struct {
			PlayerID   string          `json:"playerId"`
			PositionMS json.RawMessage `json:"positionMs"`
		}
		if err := c.RecvJSON(&r); err != nil {
			_ = c.End(3, err.Error())
			return
		}
		if r.PlayerID != musicID {
			_ = c.End(5, "unknown player")
			return
		}
		position, err := parseMusicPosition(r.PositionMS)
		if err != nil {
			_ = c.End(3, err.Error())
			return
		}
		ok, detail := a.music.seek(position)
		if err := c.SendJSON(map[string]any{"accepted": ok, "detail": detail}); err != nil {
			_ = c.End(13, err.Error())
			return
		}
		_ = c.End(0, "")
	})
	a.client.Handle(musicService, "ListPlayers", func(_ context.Context, c *capsulad.ServerCall) {
		if err := c.SendJSON(map[string]any{"players": a.music.snapshot()}); err != nil {
			_ = c.End(13, err.Error())
			return
		}
		_ = c.End(0, "")
	})
	a.client.Handle(musicService, "GetStatus", func(_ context.Context, c *capsulad.ServerCall) {
		var r struct {
			PlayerID string `json:"playerId"`
		}
		if err := c.RecvJSON(&r); err != nil {
			_ = c.End(3, err.Error())
			return
		}
		s := a.music.snapshot()
		if r.PlayerID != musicID || len(s) == 0 {
			_ = c.End(5, "unknown player")
			return
		}
		if err := c.SendJSON(s[0]); err != nil {
			_ = c.End(13, err.Error())
			return
		}
		_ = c.End(0, "")
	})
	a.client.Handle(musicService, "WatchPlayers", func(ctx context.Context, c *capsulad.ServerCall) {
		p := &a.music
		ch := make(chan struct{}, 1)
		p.mu.Lock()
		if p.watchers == nil {
			p.watchers = make(map[chan struct{}]struct{})
		}
		p.watchers[ch] = struct{}{}
		p.mu.Unlock()
		defer func() { p.mu.Lock(); delete(p.watchers, ch); p.mu.Unlock() }()
		first := true
		last := ""
		for {
			s := p.snapshot()
			b, _ := json.Marshal(s)
			if first || string(b) != last {
				var ev map[string]any
				if first {
					ev = map[string]any{"snapshot": map[string]any{"players": s}}
				} else if len(s) == 0 {
					ev = map[string]any{"removed": map[string]any{"playerId": musicID}}
				} else {
					ev = map[string]any{"updated": s[0]}
				}
				if err := c.SendJSON(ev); err != nil {
					_ = c.End(13, err.Error())
					return
				}
				first = false
				last = string(b)
			}
			select {
			case <-ctx.Done():
				_ = c.End(0, "")
				return
			case <-a.ctx.Done():
				_ = c.End(0, "")
				return
			case <-ch:
			}
		}
	})
	for _, entry := range []struct{ method, action string }{{"Play", "play"}, {"Pause", "pause"}, {"Stop", "stop"}, {"SkipNext", "next"}, {"SkipPrevious", "previous"}} {
		entry := entry
		a.client.Handle(musicService, entry.method, func(_ context.Context, c *capsulad.ServerCall) {
			var r struct {
				PlayerID string `json:"playerId"`
			}
			if err := c.RecvJSON(&r); err != nil {
				_ = c.End(3, err.Error())
				return
			}
			if r.PlayerID != musicID {
				_ = c.End(5, "unknown player")
				return
			}
			ok := a.music.control(entry.action)
			detail := ""
			if !ok {
				detail = "action unavailable"
			}
			if err := c.SendJSON(map[string]any{"accepted": ok, "detail": detail}); err != nil {
				_ = c.End(13, err.Error())
				return
			}
			_ = c.End(0, "")
		})
	}
	return nil
}

func (d *device) mediaCommand(ctx context.Context, cmd vkclient.Command) error {
	kind := strings.ToLower(cmd.TypeURL)
	switch cmd.Kind {
	case vkclient.CommandBgMusic:
		kind = "bg_music"
	case vkclient.CommandBgMusicPreload:
		kind = "bg_music_preload"
	case vkclient.CommandPlayURLsPreload:
		kind = "play_urls_preload"
	case vkclient.CommandPlayURL:
		if cmd.Media {
			kind = "play_url"
		}
	}
	switch kind {
	case "vk_lazy_playlist", "playlist":
		return d.playlist(ctx, cmd)
	case "shuffle_control":
		p := &d.a.music
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.cancel == nil || p.index+1 >= len(p.tracks) {
			return errors.New("no remaining tracks to shuffle")
		}
		rest := p.tracks[p.index+1:]
		rand.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })
		p.changed()
		return nil
	case "media":
		var track struct {
			musicTrack
			Append bool `json:"append"`
		}
		if err := json.Unmarshal(cmd.Payload, &track); err != nil {
			return err
		}
		return d.a.startMusic([]musicTrack{track.musicTrack}, track.Append, d.protocol)
	case "bg_music", "play_url":
		if cmd.URL == "" {
			return errors.New("missing media URL")
		}
		return d.a.startMusic([]musicTrack{{URL: cmd.URL}}, false, d.protocol)
	case "bg_music_preload", "play_urls_preload":
		urls := append([]string(nil), cmd.URLs...)
		if len(urls) == 0 && cmd.URL != "" {
			urls = append(urls, cmd.URL)
		}
		if len(urls) > 4 {
			return errors.New("too many preload URLs")
		}
		if len(urls) == 0 {
			return errors.New("missing preload URLs")
		}
		p := &d.a.music
		p.mu.Lock()
		if p.preloadCancel != nil {
			p.preloadCancel()
		}
		preloadCtx, cancel := context.WithCancel(d.a.ctx)
		p.preloadCancel = cancel
		protocol := d.protocol
		p.startJobLocked(cancel, func() {
			defer cancel()
			for _, u := range urls {
				if preloadCtx.Err() != nil {
					return
				}
				auth := ""
				if protocol != nil {
					auth = mediaAuthorization(u, vendorOrigin(protocol.BaseURL()), authorization(protocol))
				}
				_ = d.a.fetch.Preload(preloadCtx, u, auth)
			}
		})
		p.mu.Unlock()
		return nil
	case "pause_control":
		return d.a.controlMusic(ctx, "pause")
	case "resume_control":
		return d.a.controlMusic(ctx, "play")
	case "stop_control":
		return d.a.controlMusic(ctx, "stop")
	case "next_control":
		return d.a.controlMusic(ctx, "next")
	case "previous_control":
		return d.a.controlMusic(ctx, "previous")
	case "repeat_control", "repeat_playlist_control":
		var r struct {
			Count *int `json:"count"`
		}
		if err := json.Unmarshal(cmd.Payload, &r); err != nil {
			return err
		}
		if r.Count == nil || *r.Count < -1 {
			return errors.New("invalid repeat count")
		}
		selected, err := d.a.selectedMusic(ctx)
		if err != nil {
			return err
		}
		if selected == nil || selected.app != d.a.env.AppID || selected.id != musicID {
			return errors.New("repeat unavailable for selected player")
		}
		p := &d.a.music
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.cancel == nil {
			return errors.New("no active music")
		}
		if kind == "repeat_control" {
			p.repeatTrack = *r.Count
		} else {
			p.repeatList = *r.Count
		}
		p.changed()
		return nil
	case "rewind_control":
		var r struct {
			Position *int     `json:"position"`
			Elapsed  *float64 `json:"elapsed"`
		}
		if err := json.Unmarshal(cmd.Payload, &r); err != nil {
			return err
		}
		if r.Position != nil && *r.Position >= 0 {
			return errors.New("track-relative seek is unavailable")
		}
		if r.Elapsed == nil || *r.Elapsed < 0 || math.IsNaN(*r.Elapsed) || math.IsInf(*r.Elapsed, 0) || *r.Elapsed > float64(math.MaxUint64)/1000 {
			return errors.New("invalid seek position")
		}
		return d.a.seekMusic(ctx, uint64(*r.Elapsed*1000))
	case "go_to_track_in_playlist_control":
		var r struct {
			Index *int `json:"index"`
		}
		if err := json.Unmarshal(cmd.Payload, &r); err != nil {
			return err
		}
		if r.Index == nil {
			return errors.New("missing track index")
		}
		p := &d.a.music
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.cancel == nil || *r.Index < 0 || *r.Index >= len(p.tracks) {
			return errors.New("track index unavailable")
		}
		if p.index != *r.Index {
			p.index = *r.Index
			p.repeatTrack = 0
			p.resetItemLocked()
			p.changed()
		}
		return nil
	default:
		return fmt.Errorf("unsupported media command %q", cmd.TypeURL)
	}
}

// Resolve only media items from the playlist endpoint, never device controls.
// Bound both the number of requests and the total size before replacing playback.
func (d *device) playlist(ctx context.Context, cmd vkclient.Command) error {
	var tracks []musicTrack
	var appendTracks bool
	phrase := cmd.PhraseID
	var token string
	if cmd.TypeURL == "vk_lazy_playlist" {
		var lazy struct {
			ID    string `json:"phrase_id"`
			Delay int    `json:"delay"`
		}
		if json.Unmarshal(cmd.Payload, &lazy) != nil || lazy.ID == "" || lazy.Delay < 0 || lazy.Delay > 30 {
			return errors.New("invalid lazy playlist")
		}
		phrase = lazy.ID
		sleep(ctx, time.Duration(lazy.Delay)*time.Second)
	}
	for page := 0; page < 16; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page > 0 || cmd.TypeURL == "vk_lazy_playlist" {
			commands, err := d.protocol.PlaylistCommands(ctx, phrase, token)
			if err != nil {
				return err
			}
			found := false
			for _, item := range commands {
				if item.TypeURL == "playlist" {
					cmd = item
					found = true
					break
				}
			}
			if !found {
				return errors.New("missing playlist page")
			}
		}
		var q struct {
			Tracks     []musicTrack `json:"tracks"`
			Append     bool         `json:"append"`
			SeekTrack  int          `json:"seek_track"`
			SeekSecond float64      `json:"seek_second"`
			PageToken  string       `json:"page_token"`
		}
		if err := json.Unmarshal(cmd.Payload, &q); err != nil {
			return err
		}
		if page == 0 {
			appendTracks = q.Append
		}
		if q.SeekTrack < 0 || q.SeekTrack >= len(q.Tracks) || q.SeekSecond != 0 {
			return errors.New("unsupported playlist position")
		}
		tracks = append(tracks, q.Tracks[q.SeekTrack:]...)
		if len(tracks) > 256 {
			return errors.New("music queue too large")
		}
		if q.PageToken == "" {
			return d.a.startMusic(tracks, appendTracks, d.protocol)
		}
		if token == q.PageToken {
			return errors.New("repeated playlist page")
		}
		token = q.PageToken
	}
	return errors.New("too many playlist pages")
}

type musicChoice struct {
	app, id, state       string
	actions              []string
	title, artist, album string
	duration, position   uint64
}

func (a *app) selectedMusic(ctx context.Context) (*musicChoice, error) {
	var list struct {
		Interfaces []struct {
			AppID     string `json:"appId"`
			Service   string `json:"grpcService"`
			Available bool   `json:"available"`
		} `json:"interfaces"`
	}
	if err := a.client.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]any{"runningOnly": true}, &list, 5*time.Second); err != nil {
		return nil, err
	}
	sort.Slice(list.Interfaces, func(i, j int) bool { return list.Interfaces[i].AppID < list.Interfaces[j].AppID })
	var selected, paused *musicChoice
	for _, iface := range list.Interfaces {
		if !iface.Available || iface.Service != musicService {
			continue
		}
		var r struct {
			Players []struct {
				ID                   string   `json:"playerId"`
				State                string   `json:"playbackState"`
				Actions              []string `json:"supportedActions"`
				Title, Artist, Album string
				Duration             uint64 `json:"durationMs,string"`
				Position             uint64 `json:"positionMs,string"`
			} `json:"players"`
		}
		if a.client.CallJSON(ctx, iface.AppID, musicService, "ListPlayers", nil, &r, 5*time.Second) != nil {
			continue
		}
		sort.Slice(r.Players, func(i, j int) bool { return r.Players[i].ID < r.Players[j].ID })
		for _, p := range r.Players {
			if p.ID == "" {
				continue
			}
			c := &musicChoice{app: iface.AppID, id: p.ID, state: p.State, actions: p.Actions, title: p.Title, artist: p.Artist, album: p.Album, duration: p.Duration, position: p.Position}
			if p.State == "PLAYBACK_PLAYING" || p.State == "PLAYBACK_BUFFERING" {
				if selected == nil {
					selected = c
				}
			} else if p.State == "PLAYBACK_PAUSED" && paused == nil {
				paused = c
			}
		}
	}
	if selected != nil {
		return selected, nil
	}
	var bt struct {
		Present bool `json:"present"`
		Playing bool `json:"observedPlaying"`
		Paused  bool `json:"observedPaused"`
	}
	if err := a.client.CallJSON(ctx, "", "capsulad.framework.v1.BluetoothMediaService", "GetState", nil, &bt, 5*time.Second); err != nil {
		if paused != nil {
			return paused, nil
		}
		return nil, err
	}
	if bt.Present && bt.Playing {
		return &musicChoice{state: "bluetooth"}, nil
	}
	if paused != nil {
		return paused, nil
	}
	if bt.Present && bt.Paused {
		return &musicChoice{state: "bluetooth"}, nil
	}
	return nil, nil
}
func (a *app) seekMusic(ctx context.Context, position uint64) error {
	selected, err := a.selectedMusic(ctx)
	if err != nil {
		return err
	}
	if selected == nil || selected.state == "bluetooth" {
		return errors.New("selected media cannot seek")
	}
	supported := false
	for _, action := range selected.actions {
		if action == "MEDIA_SEEK" {
			supported = true
			break
		}
	}
	if !supported {
		return errors.New("selected media cannot seek")
	}
	var r struct {
		Accepted bool   `json:"accepted"`
		Detail   string `json:"detail"`
	}
	if err := a.client.CallJSON(ctx, selected.app, musicService, "Seek", map[string]any{"playerId": selected.id, "positionMs": fmt.Sprint(position)}, &r, 5*time.Second); err != nil {
		return err
	}
	if !r.Accepted {
		return errors.New("media seek rejected")
	}
	return nil
}
func (a *app) controlMusic(ctx context.Context, action string) error {
	selected, err := a.selectedMusic(ctx)
	if err != nil {
		return err
	}
	if selected == nil {
		return errors.New("no active media player")
	}
	if selected.state != "bluetooth" {
		methods := map[string]string{"play": "Play", "pause": "Pause", "stop": "Stop", "next": "SkipNext", "previous": "SkipPrevious"}
		if action == "stop" {
			supported := false
			for _, v := range selected.actions {
				if v == "MEDIA_STOP" {
					supported = true
					break
				}
			}
			if !supported {
				return errors.New("selected media cannot stop")
			}
		}
		var r struct {
			Accepted bool   `json:"accepted"`
			Detail   string `json:"detail"`
		}
		if err := a.client.CallJSON(ctx, selected.app, musicService, methods[action], map[string]any{"playerId": selected.id}, &r, 5*time.Second); err != nil {
			return err
		}
		if !r.Accepted {
			return errors.New("media action rejected")
		}
		return nil
	}
	commands := map[string]string{"play": "BLUETOOTH_MEDIA_PLAY", "pause": "BLUETOOTH_MEDIA_PAUSE", "next": "BLUETOOTH_MEDIA_NEXT", "previous": "BLUETOOTH_MEDIA_PREVIOUS"}
	command, ok := commands[action]
	if !ok {
		return errors.New("Bluetooth action unavailable")
	}
	return a.client.CallJSON(ctx, "", "capsulad.framework.v1.BluetoothMediaService", "Command", map[string]any{"command": command}, nil, 5*time.Second)
}
