package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"capsulad/sdk/capsulad"
)

const openCapsulaPlayerID = "opencapsula"

type mediaWatchState struct {
	mu       sync.Mutex
	watchers map[chan struct{}]struct{}
}

func (a *Assistant) mediaWatchState() *mediaWatchState {
	return &a.mediaWatches
}

func (a *Assistant) notifyMedia() {
	state := a.mediaWatchState()
	state.mu.Lock()
	defer state.mu.Unlock()
	for ch := range state.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (a *Assistant) mediaSnapshot() []any {
	a.mu.Lock()
	s := a.alarmSession
	a.mu.Unlock()
	if s == nil {
		return []any{}
	}
	s.media.mu.Lock()
	defer s.media.mu.Unlock()
	p := s.media.current
	if p == nil || p.ctx.Err() != nil {
		return []any{}
	}
	state := "PLAYBACK_PLAYING"
	action := "MEDIA_PAUSE"
	if p.buffering {
		state = "PLAYBACK_BUFFERING"
	}
	if p.paused {
		state, action = "PLAYBACK_PAUSED", "MEDIA_PLAY"
	}
	return []any{map[string]any{"playerId": openCapsulaPlayerID, "playbackState": state, "appName": "OpenCapsula", "sourceName": "OpenCapsula", "mediaName": p.title, "title": p.title, "durationMs": fmt.Sprint(p.duration.Milliseconds()), "revision": fmt.Sprint(p.revision), "supportedActions": []string{action, "MEDIA_STOP"}}}
}

func (a *Assistant) ServeMediaContract(ctx context.Context) {
	a.client.Handle(mediaService, "ListPlayers", func(_ context.Context, call *capsulad.ServerCall) {
		if err := call.SendJSON(map[string]any{"players": a.mediaSnapshot()}); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})
	a.client.Handle(mediaService, "WatchPlayers", func(callCtx context.Context, call *capsulad.ServerCall) {
		state := a.mediaWatchState()
		updates := make(chan struct{}, 1)
		state.mu.Lock()
		if state.watchers == nil {
			state.watchers = make(map[chan struct{}]struct{})
		}
		state.watchers[updates] = struct{}{}
		state.mu.Unlock()
		defer func() { state.mu.Lock(); delete(state.watchers, updates); state.mu.Unlock() }()
		var last string
		first := true
		for {
			players := a.mediaSnapshot()
			b, _ := json.Marshal(players)
			if first || string(b) != last {
				var event map[string]any
				if first {
					event = map[string]any{"snapshot": map[string]any{"players": players}}
				} else if len(players) == 0 {
					event = map[string]any{"removed": map[string]any{"playerId": openCapsulaPlayerID}}
				} else {
					event = map[string]any{"updated": players[0]}
				}
				if err := call.SendJSON(event); err != nil {
					_ = call.End(13, err.Error())
					return
				}
				last = string(b)
				first = false
			}
			select {
			case <-callCtx.Done():
				_ = call.End(0, "")
				return
			case <-ctx.Done():
				_ = call.End(0, "")
				return
			case <-updates:
			}
		}
	})
	a.client.Handle(mediaService, "GetStatus", func(_ context.Context, call *capsulad.ServerCall) {
		var req struct {
			PlayerID string `json:"playerId"`
		}
		if err := call.RecvJSON(&req); err != nil {
			_ = call.End(3, err.Error())
			return
		}
		players := a.mediaSnapshot()
		if req.PlayerID != openCapsulaPlayerID || len(players) == 0 {
			_ = call.End(5, "unknown player")
			return
		}
		if err := call.SendJSON(players[0]); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})
	for _, entry := range []struct{ method, action string }{{"Play", "play"}, {"Pause", "pause"}, {"Stop", "stop"}, {"SkipNext", "next"}, {"SkipPrevious", "previous"}} {
		entry := entry
		a.client.Handle(mediaService, entry.method, func(_ context.Context, call *capsulad.ServerCall) {
			var req struct {
				PlayerID string `json:"playerId"`
			}
			if err := call.RecvJSON(&req); err != nil {
				_ = call.End(3, err.Error())
				return
			}
			if req.PlayerID != openCapsulaPlayerID {
				_ = call.End(5, "unknown player")
				return
			}
			a.mu.Lock()
			s := a.alarmSession
			a.mu.Unlock()
			accepted, detail := false, "no active playback"
			if s != nil {
				_, ok, err := s.media.control(entry.action)
				accepted = ok && err == nil
				if err != nil {
					detail = err.Error()
				} else if accepted {
					detail = ""
				}
			}
			if err := call.SendJSON(map[string]any{"accepted": accepted, "detail": detail}); err != nil {
				_ = call.End(13, err.Error())
				return
			}
			_ = call.End(0, "")
		})
	}
}
