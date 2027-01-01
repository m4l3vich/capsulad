package assistant

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/servermedia"
	"capsulad/sdk/capsulad"
)

const managedAlarmService = "capsulad.contracts.clock.v1.ManagedAlarmPlayer"

type managedPlayback struct {
	id       string
	ctx      context.Context
	cancel   context.CancelFunc
	timer    *time.Timer
	deadline time.Time
	done     chan struct{}
}
type managedAlarmState struct {
	mu       sync.Mutex
	playback *managedPlayback
}

func (a *Assistant) authorizedClock(ctx context.Context, call *capsulad.ServerCall) bool {
	id := call.CallerRunID()
	if id == "" {
		return false
	}
	var result struct {
		Interfaces []struct {
			AppID     string `json:"appId"`
			Service   string `json:"grpcService"`
			RunID     string `json:"runId"`
			Available bool   `json:"available"`
		} `json:"interfaces"`
	}
	if err := a.client.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]any{"runningOnly": true}, &result, 2*time.Second); err != nil {
		return false
	}
	for _, entry := range result.Interfaces {
		if entry.AppID == "capsulad.clock" && entry.Service == "capsulad.contracts.clock.v1.ClockService" && entry.Available && entry.RunID == id {
			return true
		}
	}
	return false
}
func (a *Assistant) managedState() *managedAlarmState {
	return &a.managedAlarms
}

func (a *Assistant) ReplaceManagedAlarms(ctx context.Context, received time.Time, rings []protocol.AlarmRing) error {
	alarms := managedAlarmSnapshot(received, rings)
	return a.client.CallJSON(ctx, "capsulad.clock", "capsulad.contracts.clock.v1.ClockService", "ReplaceManagedAlarms", map[string]any{"alarms": alarms}, nil, 5*time.Second)
}

func managedAlarmSnapshot(now time.Time, rings []protocol.AlarmRing) []any {
	alarms := make([]any, 0, len(rings))
	for _, r := range rings {
		at := now.Add(time.Duration(r.InMS) * time.Millisecond)
		alarms = append(alarms, map[string]any{"alarmId": r.AlarmID, "triggerUnixMs": fmt.Sprint(at.UnixMilli()), "label": r.Label, "musicQuery": r.Music, "gain": float64(r.Volume) / 100})
	}
	return alarms
}

func (a *Assistant) ServeManagedAlarmContract(ctx context.Context) {
	state := a.managedState()
	a.client.Handle(managedAlarmService, "StartManagedAlarm", func(callCtx context.Context, call *capsulad.ServerCall) {
		if !a.authorizedClock(callCtx, call) {
			_ = call.End(7, "clock caller required")
			return
		}
		var req struct {
			AlertID    string  `json:"alertId"`
			MusicQuery string  `json:"musicQuery"`
			Gain       float64 `json:"gain"`
			LeaseMS    uint32  `json:"leaseMs"`
		}
		if err := call.RecvJSON(&req); err != nil {
			_ = call.End(3, err.Error())
			return
		}
		if req.AlertID == "" || req.LeaseMS == 0 || req.LeaseMS > 30000 || math.IsNaN(req.Gain) || req.Gain < 0 || req.Gain > 1 {
			_ = call.End(3, "invalid alarm playback request")
			return
		}
		if req.MusicQuery == "" {
			a.mu.Lock()
			s := a.alarmSession
			a.mu.Unlock()
			if s != nil {
				s.cancelForAlarm()
				_, _, _ = s.media.control("pause")
			}
			if err := call.SendJSON(map[string]any{"started": false}); err != nil {
				_ = call.End(13, err.Error())
				return
			}
			_ = call.End(0, "")
			return
		}
		state.mu.Lock()
		if p := state.playback; p != nil && p.id == req.AlertID {
			select {
			case <-p.done:
				state.playback = nil
			case <-p.ctx.Done():
				state.playback = nil
			default:
				p.deadline = time.Now().Add(time.Duration(req.LeaseMS) * time.Millisecond)
				p.timer.Reset(time.Until(p.deadline))
				state.mu.Unlock()
				_ = call.SendJSON(map[string]any{"started": true})
				_ = call.End(0, "")
				return
			}
		}
		if p := state.playback; p != nil {
			p.timer.Stop()
			p.cancel()
		}
		a.mu.Lock()
		current := a.alarmSession
		a.mu.Unlock()
		if current != nil {
			current.cancelForAlarm()
			_, _, _ = current.media.control("pause")
		}
		playCtx, cancel := context.WithCancel(ctx)
		p := &managedPlayback{id: req.AlertID, ctx: playCtx, cancel: cancel, done: make(chan struct{}), deadline: time.Now().Add(time.Duration(req.LeaseMS) * time.Millisecond)}
		p.timer = time.AfterFunc(time.Until(p.deadline), func() {
			state.mu.Lock()
			defer state.mu.Unlock()
			if state.playback != p {
				return
			}
			if remaining := time.Until(p.deadline); remaining > 0 {
				p.timer.Reset(remaining)
				return
			}
			p.cancel()
		})
		state.playback = p
		state.mu.Unlock()
		ready := make(chan bool, 1)
		go func() {
			defer close(p.done)
			defer cancel()
			defer p.timer.Stop()
			a.runManagedAlarm(playCtx, req.MusicQuery, req.Gain, ready)
		}()
		started := false
		select {
		case started = <-ready:
		case <-callCtx.Done():
			cancel()
		case <-playCtx.Done():
		}
		if err := call.SendJSON(map[string]any{"started": started}); err != nil {
			cancel()
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})
	a.client.Handle(managedAlarmService, "StopManagedAlarm", func(callCtx context.Context, call *capsulad.ServerCall) {
		if !a.authorizedClock(callCtx, call) {
			_ = call.End(7, "clock caller required")
			return
		}
		var req struct {
			AlertID string `json:"alertId"`
		}
		if err := call.RecvJSON(&req); err != nil {
			_ = call.End(3, err.Error())
			return
		}
		state.mu.Lock()
		if p := state.playback; p != nil && p.id == req.AlertID {
			p.timer.Stop()
			p.cancel()
			state.playback = nil
		}
		state.mu.Unlock()
		if err := call.SendJSON(map[string]any{}); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})
}

func attenuateManagedPCM(pcm []byte, gain float64) {
	if gain == 0 {
		return
	}
	for i := 0; i+1 < len(pcm); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
		binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(float64(sample)*gain)))
	}
}

func (a *Assistant) runManagedAlarm(ctx context.Context, query string, gain float64, ready chan<- bool) {
	started := false
	defer func() {
		if !started {
			ready <- false
		}
	}()
	a.mu.Lock()
	cfg := a.cfg
	s := a.alarmSession
	a.mu.Unlock()
	if s == nil || s.ctx.Err() != nil || cfg.ServerURL != s.dialConfig.ServerURL || cfg.Token != s.dialConfig.Token || cfg.DeviceID != s.dialConfig.DeviceID || cfg.CAPEM != s.dialConfig.CAPEM {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	track, err := servermedia.OpenWithCA(ctx, a.env, cfg.ServerURL, cfg.Token, "q", query, cfg.CAPEM, time.Now().Add(2*time.Second))
	if err != nil {
		return
	}
	defer track.Close()
	buf := make([]byte, 1920)
	n, readErr := io.ReadFull(track, buf)
	if n == 0 || n%2 != 0 {
		return
	}
	playback, err := a.client.OpenPlayback(ctx, "audio.output.speaker", capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 48000, Channels: 1}, "")
	if err != nil {
		return
	}
	defer playback.Abort()
	for {
		if n%2 != 0 || ctx.Err() != nil {
			return
		}
		if n > 0 {
			attenuateManagedPCM(buf[:n], gain)
			if playback.Write(buf[:n]) != nil {
				return
			}
			if !started {
				started = true
				ready <- true
			}
		}
		if readErr != nil {
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				_ = playback.Close()
			}
			return
		}
		next := time.Now().Add(20 * time.Millisecond)
		n, readErr = io.ReadFull(track, buf)
		if wait := time.Until(next); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}
