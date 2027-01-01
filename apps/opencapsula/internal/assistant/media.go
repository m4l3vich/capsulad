package assistant

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"capsulad/apps/opencapsula/internal/servermedia"
	"capsulad/sdk/capsulad"
)

const mediaService = "capsulad.contracts.media.v1.MediaPlayerService"

type jsonCaller interface {
	CallJSON(context.Context, string, string, string, any, any, time.Duration) error
}

type mediaPlayer struct {
	PlayerID      string `json:"playerId"`
	PlaybackState string `json:"playbackState"`
	Title         string `json:"title"`
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	AppName       string `json:"appName"`
	MediaName     string `json:"mediaName"`
	SourceName    string `json:"sourceName"`
}

type selectedPlayer struct {
	appID string
	mediaPlayer
}

// selectMediaPlayer uses the same playing-before-paused priority as the
// physical media controls. Idle providers do not hide a Bluetooth source.
func selectMediaPlayer(ctx context.Context, caller jsonCaller) (*selectedPlayer, error) {
	var listed struct {
		Interfaces []struct {
			AppID     string `json:"appId"`
			Service   string `json:"grpcService"`
			Available bool   `json:"available"`
		} `json:"interfaces"`
	}
	if err := caller.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]any{"runningOnly": true}, &listed, 5*time.Second); err != nil {
		return nil, err
	}
	sort.Slice(listed.Interfaces, func(i, j int) bool { return listed.Interfaces[i].AppID < listed.Interfaces[j].AppID })
	var paused *selectedPlayer
	for _, iface := range listed.Interfaces {
		if !iface.Available || iface.Service != mediaService {
			continue
		}
		var response struct {
			Players []mediaPlayer `json:"players"`
		}
		if err := caller.CallJSON(ctx, iface.AppID, mediaService, "ListPlayers", nil, &response, 5*time.Second); err != nil {
			continue
		}
		sort.Slice(response.Players, func(i, j int) bool { return response.Players[i].PlayerID < response.Players[j].PlayerID })
		for _, player := range response.Players {
			if player.PlayerID == "" {
				continue
			}
			candidate := &selectedPlayer{appID: iface.AppID, mediaPlayer: player}
			switch player.PlaybackState {
			case "PLAYBACK_PLAYING", "PLAYBACK_BUFFERING":
				return candidate, nil
			case "PLAYBACK_PAUSED":
				if paused == nil {
					paused = candidate
				}
			}
		}
	}
	return paused, nil
}

func (p *selectedPlayer) data() map[string]any {
	return map[string]any{"present": true, "playing": p.PlaybackState == "PLAYBACK_PLAYING" || p.PlaybackState == "PLAYBACK_BUFFERING", "title": p.Title, "artist": p.Artist, "album": p.Album, "media_name": p.MediaName, "source_name": p.SourceName, "source": p.AppName}
}

func (p *selectedPlayer) command(ctx context.Context, caller jsonCaller, operation string) (map[string]any, error) {
	var method string
	switch operation {
	case "play":
		method = "Play"
	case "pause":
		method = "Pause"
	case "toggle":
		if p.PlaybackState == "PLAYBACK_PLAYING" || p.PlaybackState == "PLAYBACK_BUFFERING" {
			method = "Pause"
		} else {
			method = "Play"
		}
	case "stop":
		method = "Stop"
	case "next":
		method = "SkipNext"
	case "previous":
		method = "SkipPrevious"
	default:
		return nil, fmt.Errorf("unsupported media operation %q", operation)
	}
	var result struct {
		Accepted bool   `json:"accepted"`
		Detail   string `json:"detail"`
	}
	if err := caller.CallJSON(ctx, p.appID, mediaService, method, map[string]any{"playerId": p.PlayerID}, &result, 5*time.Second); err != nil {
		return nil, err
	}
	if !result.Accepted {
		return nil, fmt.Errorf("media command rejected: %s", result.Detail)
	}
	// Acknowledgement is not an observed state change.
	return p.data(), nil
}

// serverPlayer is session-owned; replacement and disconnect cancel its stream.
type serverPlayer struct {
	mu       sync.Mutex
	current  *serverPlayback
	stopping bool
	wg       sync.WaitGroup
	notify   func()
	revision uint64
}

func (p *serverPlayer) notifyLocked() {
	p.revision++
	if p.current != nil {
		p.current.revision = p.revision
	}
	if p.notify != nil {
		p.notify()
	}
}

type serverPlayback struct {
	ctx       context.Context
	cancel    context.CancelFunc
	title     string
	duration  time.Duration
	paused    bool
	buffering bool
	revision  uint64
	wake      chan struct{}
	done      chan struct{}
}

func (p *serverPlayer) status() (map[string]any, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil || p.current.ctx.Err() != nil {
		return nil, false
	}
	return p.current.data(), true
}

// data requires the player mutex.
func (p *serverPlayback) data() map[string]any {
	return map[string]any{"present": true, "playing": !p.paused, "title": p.title, "duration_ms": p.duration.Milliseconds(), "source": "OpenCapsula"}
}

func (p *serverPlayer) control(operation string) (map[string]any, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := p.current
	if cur == nil || cur.ctx.Err() != nil {
		return nil, false, nil
	}
	switch operation {
	case "play":
		cur.paused = false
	case "pause":
		cur.paused = true
	case "toggle":
		cur.paused = !cur.paused
	case "stop":
		cur.cancel()
		p.notifyLocked()
		return map[string]any{"present": false, "playing": false}, true, nil
	default:
		return nil, true, fmt.Errorf("unsupported OpenCapsula media operation %q", operation)
	}
	p.notifyLocked()
	select {
	case cur.wake <- struct{}{}:
	default:
	}
	return cur.data(), true, nil
}

func (s *session) startServerMedia(commandCtx context.Context, key, value string) (map[string]any, error) {
	ctx, cancel := context.WithCancel(s.ctx)
	cur := &serverPlayback{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), buffering: true}
	s.media.mu.Lock()
	if s.media.stopping {
		s.media.mu.Unlock()
		cancel()
		return nil, context.Canceled
	}
	previous := s.media.current
	if previous != nil {
		previous.cancel()
	}
	s.media.current = cur
	s.media.notify = s.a.notifyMedia
	s.media.notifyLocked()
	s.media.wg.Add(1)
	s.media.mu.Unlock()
	transferred := false
	defer func() {
		if !transferred {
			s.media.finish(cur)
		}
	}()
	if previous != nil {
		select {
		case <-previous.done:
		case <-commandCtx.Done():
			return nil, commandCtx.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	stopCommandWatch := context.AfterFunc(commandCtx, cancel)
	if commandCtx.Err() != nil {
		cancel()
	}
	track, err := servermedia.OpenWithCA(ctx, s.a.env, s.dialConfig.ServerURL, s.dialConfig.Token, key, value, s.dialConfig.CAPEM, time.Time{})
	if !stopCommandWatch() || commandCtx.Err() != nil {
		cancel()
	}
	if err != nil || ctx.Err() != nil {
		if track != nil {
			_ = track.Close()
		}
		if err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	s.media.mu.Lock()
	if s.media.current != cur || ctx.Err() != nil {
		s.media.mu.Unlock()
		_ = track.Close()
		return nil, context.Canceled
	}
	cur.title = track.Title
	cur.duration = track.Duration
	s.media.notifyLocked()
	data := cur.data()
	s.media.mu.Unlock()
	transferred = true
	go s.playServerMedia(cur, track)
	return data, nil
}

func (p *serverPlayer) finish(cur *serverPlayback) {
	p.mu.Lock()
	if p.current == cur {
		p.current = nil
		p.notifyLocked()
	}
	p.mu.Unlock()
	cur.cancel()
	close(cur.done)
	p.wg.Done()
}

// stop prevents new streams and waits for every open or playback to release its resources.
func (p *serverPlayer) stop() {
	p.mu.Lock()
	p.stopping = true
	if p.current != nil {
		p.current.cancel()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (s *session) playServerMedia(cur *serverPlayback, track *servermedia.Track) {
	defer s.media.finish(cur)
	defer track.Close()
	playback, err := s.a.client.OpenPlayback(cur.ctx, "audio.output.speaker", capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 1,
	}, "")
	if err != nil {
		s.log.Printf("opencapsula: media playback: %v", err)
		return
	}
	defer playback.Abort()
	s.media.mu.Lock()
	if s.media.current == cur {
		cur.buffering = false
		s.media.notifyLocked()
	}
	s.media.mu.Unlock()
	buf := make([]byte, 1920) // 20 ms, mono S16LE
	var next time.Time
	for {
		s.media.mu.Lock()
		paused := cur.paused
		s.media.mu.Unlock()
		if paused {
			select {
			case <-cur.ctx.Done():
				return
			case <-cur.wake:
				next = time.Time{}
				continue
			}
		}
		n, readErr := io.ReadFull(track, buf)
		if n%2 != 0 {
			s.log.Printf("opencapsula: incomplete media sample")
			return
		}
		if n > 0 {
			if wait := time.Until(next); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-cur.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			if cur.ctx.Err() != nil {
				return
			}
			if err := playback.Write(buf[:n]); err != nil {
				s.log.Printf("opencapsula: media write: %v", err)
				return
			}
			next = time.Now().Add(time.Duration(n) * time.Second / 96000)
		}
		if readErr != nil {
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				if err := playback.Close(); err != nil && cur.ctx.Err() == nil {
					s.log.Printf("opencapsula: media drain: %v", err)
				}
			} else if cur.ctx.Err() == nil {
				s.log.Printf("opencapsula: media read: %v", readErr)
			}
			return
		}
	}
}
