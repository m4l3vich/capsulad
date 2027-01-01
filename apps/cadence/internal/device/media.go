package device

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/sdk/capsulad"
)

const mediaService = "capsulad.contracts.media.v1.MediaPlayerService"

type mediaPlayer struct {
	PlayerID         string   `json:"playerId"`
	PlaybackState    string   `json:"playbackState"`
	SupportedActions []string `json:"supportedActions"`
	Title            string   `json:"title"`
	Artist           string   `json:"artist"`
	Album            string   `json:"album"`
	DurationMS       uint64   `json:"durationMs,string"`
	PositionMS       uint64   `json:"positionMs,string"`
	AppName          string   `json:"appName,omitempty"`
	SourceName       string   `json:"sourceName,omitempty"`
	Revision         uint64   `json:"revision,string"`
	artwork          string
}
type selectedMedia struct {
	appID string
	mediaPlayer
	bluetooth bool
}
type caller interface {
	CallJSON(context.Context, string, string, string, any, any, time.Duration) error
}

func selectMedia(ctx context.Context, c caller) (*selectedMedia, error) {
	var list struct {
		Interfaces []struct {
			AppID     string `json:"appId"`
			Service   string `json:"grpcService"`
			Available bool   `json:"available"`
		} `json:"interfaces"`
	}
	if err := c.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]bool{"runningOnly": true}, &list, 5*time.Second); err != nil {
		return nil, err
	}
	sort.Slice(list.Interfaces, func(i, j int) bool { return list.Interfaces[i].AppID < list.Interfaces[j].AppID })
	var paused *selectedMedia
	for _, iface := range list.Interfaces {
		if !iface.Available || iface.Service != mediaService || iface.AppID == cadenceAppID {
			continue
		}
		var response struct {
			Players []mediaPlayer `json:"players"`
		}
		if c.CallJSON(ctx, iface.AppID, mediaService, "ListPlayers", nil, &response, 5*time.Second) != nil {
			continue
		}
		sort.Slice(response.Players, func(i, j int) bool { return response.Players[i].PlayerID < response.Players[j].PlayerID })
		for _, p := range response.Players {
			if p.PlayerID == "" {
				continue
			}
			current := &selectedMedia{appID: iface.AppID, mediaPlayer: p}
			switch p.PlaybackState {
			case "PLAYBACK_PLAYING", "PLAYBACK_BUFFERING":
				return current, nil
			case "PLAYBACK_PAUSED":
				if paused == nil {
					paused = current
				}
			}
		}
	}
	return paused, nil
}
func (b *Bridge) currentMedia(ctx context.Context) (*selectedMedia, error) {
	if local := b.urlStatus(); local != nil {
		return &selectedMedia{appID: cadenceAppID, mediaPlayer: *local}, nil
	}
	p, err := selectMedia(ctx, b.client)
	if p != nil && p.PlaybackState != "PLAYBACK_PAUSED" {
		return p, nil
	}
	bt, e := b.client.BluetoothMediaState(ctx)
	if e == nil && bt.Present && (bt.ObservedPlaying || bt.ObservedPaused) {
		if bt.ObservedPlaying || p == nil {
			state := "PLAYBACK_PAUSED"
			if bt.ObservedPlaying {
				state = "PLAYBACK_PLAYING"
			}
			return &selectedMedia{bluetooth: true, mediaPlayer: mediaPlayer{PlayerID: bt.DeviceAddress, PlaybackState: state, Title: bt.Title, Artist: bt.Artist, Album: bt.Album, DurationMS: bt.DurationMS, PositionMS: bt.PositionMS}}, nil
		}
	}
	return p, err
}
func (b *Bridge) handleMedia(ctx context.Context, cmd *cadencev2.CapabilityCommand) *cadencev2.CommandResult {
	var position *uint64
	if cmd.GetName() == "seek" {
		var a struct {
			Position *uint64 `json:"positionMs"`
		}
		if !decode(cmd.GetJson(), &a) || a.Position == nil {
			return result(cmd, "invalid", nil)
		}
		position = a.Position
	} else {
		var args map[string]json.RawMessage
		if !decode(cmd.GetJson(), &args) || args == nil || len(args) != 0 {
			return result(cmd, "invalid", nil)
		}
	}
	var method, action string
	var bt capsulad.BluetoothMediaCommand
	switch cmd.GetName() {
	case "pause":
		method, action = "Pause", "MEDIA_PAUSE"
		bt = capsulad.BluetoothMediaPause
	case "resume":
		method, action = "Play", "MEDIA_PLAY"
		bt = capsulad.BluetoothMediaPlay
	case "next":
		method, action = "SkipNext", "MEDIA_SKIP_NEXT"
		bt = capsulad.BluetoothMediaNext
	case "previous":
		method, action = "SkipPrevious", "MEDIA_SKIP_PREVIOUS"
		bt = capsulad.BluetoothMediaPrevious
	case "stop":
		method, action = "Stop", "MEDIA_STOP"
	case "seek":
		method, action = "Seek", "MEDIA_SEEK"
	default:
		return result(cmd, "unsupported", nil)
	}
	p, err := b.currentMedia(ctx)
	if err != nil && p == nil {
		return result(cmd, "failed", nil)
	}
	if p == nil {
		return result(cmd, "no_session", nil)
	}
	if p.bluetooth {
		if bt == capsulad.BluetoothMediaCommandUnspecified {
			return result(cmd, "unsupported", nil)
		}
		if _, err = b.client.BluetoothMediaCommand(ctx, bt); err != nil {
			return result(cmd, "failed", nil)
		}
		return result(cmd, "", nil)
	}
	supported := false
	for _, a := range p.SupportedActions {
		if a == action {
			supported = true
			break
		}
	}
	if !supported {
		return result(cmd, "unsupported", nil)
	}
	var reply struct {
		Accepted bool `json:"accepted"`
	}
	request := map[string]any{"playerId": p.PlayerID}
	if position != nil {
		request["positionMs"] = *position
	}
	if b.client.CallJSON(ctx, p.appID, mediaService, method, request, &reply, 5*time.Second) != nil || !reply.Accepted {
		return result(cmd, "unsupported", nil)
	}
	return result(cmd, "", nil)
}

type mediaInterface struct {
	AppID     string `json:"appId"`
	Service   string `json:"grpcService"`
	Available bool   `json:"available"`
}
type interfaceList struct {
	Interfaces []mediaInterface `json:"interfaces"`
}

func (b *Bridge) watchMedia(ctx context.Context, send func(*cadencev2.Envelope) error) {
	changes := make(chan struct{}, 1)
	signal := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	go func() {
		stream, err := b.client.OpenStream(ctx, "capsulad.framework.v1.AppInterfaceService", "WatchInterfaces", map[string]bool{"runningOnly": true})
		if err != nil {
			return
		}
		defer stream.Close()
		watchers := map[string]context.CancelFunc{}
		defer func() {
			for _, cancel := range watchers {
				cancel()
			}
		}()
		for {
			var list interfaceList
			if stream.RecvJSON(&list) != nil {
				return
			}
			active := map[string]bool{}
			for _, it := range list.Interfaces {
				if !it.Available || it.Service != mediaService || it.AppID == cadenceAppID {
					continue
				}
				active[it.AppID] = true
				if _, ok := watchers[it.AppID]; ok {
					continue
				}
				child, cancel := context.WithCancel(ctx)
				watchers[it.AppID] = cancel
				go b.watchPlayer(child, it.AppID, signal)
			}
			for id, cancel := range watchers {
				if !active[id] {
					cancel()
					delete(watchers, id)
				}
			}
			signal()
		}
	}()
	go func() {
		stream, err := b.client.WatchBluetoothMedia(ctx)
		if err != nil {
			return
		}
		defer stream.Close()
		for range stream.C {
			signal()
		}
	}()
	local, unsubscribe := b.subscribeURL()
	defer unsubscribe()
	signal()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
		case <-local:
		}
		p, err := b.currentMedia(ctx)
		if err != nil && p == nil {
			continue
		}
		state := mediaSession(p)
		b.addURLState(state)
		_ = send(&cadencev2.Envelope{Body: &cadencev2.Envelope_MediaSessionState{MediaSessionState: state}})
	}
}
func (b *Bridge) watchPlayer(ctx context.Context, appID string, signal func()) {
	stream, err := b.client.Stream(ctx, appID, mediaService, "WatchPlayers", 0)
	if err != nil {
		return
	}
	defer stream.Close()
	if stream.SendJSON(map[string]any{}) != nil || stream.HalfClose() != nil {
		return
	}
	for {
		var event json.RawMessage
		if stream.RecvJSON(&event) != nil {
			signal()
			return
		}
		signal()
	}
}
func mediaSession(p *selectedMedia) *cadencev2.MediaSessionState {
	s := &cadencev2.MediaSessionState{State: cadencev2.PlaybackState_PLAYBACK_STATE_IDLE}
	if p == nil {
		return s
	}
	s.SessionId = p.appID + ":" + p.PlayerID
	s.Source = cadencev2.MediaSource_MEDIA_SOURCE_EXTERNAL
	s.AudioRoute = cadencev2.AudioRoute_AUDIO_ROUTE_EXTERNAL
	if p.appID == cadenceAppID {
		s.Source = cadencev2.MediaSource_MEDIA_SOURCE_URL
		s.AudioRoute = cadencev2.AudioRoute_AUDIO_ROUTE_MIXER
	}
	if p.bluetooth {
		s.SessionId = "bluetooth:" + p.PlayerID
		s.Source = cadencev2.MediaSource_MEDIA_SOURCE_BLUETOOTH
	}
	switch p.PlaybackState {
	case "PLAYBACK_PLAYING":
		s.State = cadencev2.PlaybackState_PLAYBACK_STATE_PLAYING
	case "PLAYBACK_PAUSED":
		s.State = cadencev2.PlaybackState_PLAYBACK_STATE_PAUSED
	case "PLAYBACK_BUFFERING":
		s.State = cadencev2.PlaybackState_PLAYBACK_STATE_BUFFERING
	}
	s.Metadata = &cadencev2.MediaMetadata{Title: p.Title, Artist: p.Artist, Album: p.Album, ArtworkUrl: p.artwork}
	s.PositionMs = p.PositionMS
	s.PositionAtMs = time.Now().UnixMilli()
	if s.State == cadencev2.PlaybackState_PLAYBACK_STATE_PLAYING {
		s.Rate = 1
	}
	s.DurationMs = p.DurationMS
	if p.bluetooth {
		s.Actions = []string{"pause", "resume", "next", "previous"}
	} else {
		for _, a := range p.SupportedActions {
			switch a {
			case "MEDIA_PLAY":
				s.Actions = append(s.Actions, "resume")
			case "MEDIA_PAUSE":
				s.Actions = append(s.Actions, "pause")
			case "MEDIA_SKIP_NEXT":
				s.Actions = append(s.Actions, "next")
			case "MEDIA_SKIP_PREVIOUS":
				s.Actions = append(s.Actions, "previous")
			case "MEDIA_STOP":
				s.Actions = append(s.Actions, "stop")
			case "MEDIA_SEEK":
				s.Actions = append(s.Actions, "seek")
			}
		}
	}
	return s
}
