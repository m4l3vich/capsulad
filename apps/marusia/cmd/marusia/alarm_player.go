package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"time"

	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/sdk/capsulad"
)

const alarmPlayerService = "capsulad.contracts.clock.v1.ManagedAlarmPlayer"

type alarmPlayback struct {
	id       string
	ctx      context.Context
	cancel   context.CancelFunc
	timer    *time.Timer
	deadline time.Time
	done     chan struct{}
	started  bool
}

type alarmPlayer struct {
	mu      sync.Mutex
	current *alarmPlayback
	stopped map[string]time.Time
}

func (a *app) alarmClockCaller(ctx context.Context, call *capsulad.ServerCall) bool {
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
	if a.client.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]any{"runningOnly": true}, &result, 2*time.Second) != nil {
		return false
	}
	for _, entry := range result.Interfaces {
		if entry.AppID == "capsulad.clock" && entry.Service == marusiaClockService && entry.RunID == id && entry.Available {
			return true
		}
	}
	return false
}

func (a *app) serveAlarm() {
	a.client.Handle(alarmPlayerService, "StartManagedAlarm", func(ctx context.Context, call *capsulad.ServerCall) {
		if !a.alarmClockCaller(ctx, call) {
			_ = call.End(7, "clock caller required")
			return
		}
		var req struct {
			AlertID    string  `json:"alertId"`
			MusicQuery string  `json:"musicQuery"`
			Gain       float64 `json:"gain"`
			LeaseMS    uint32  `json:"leaseMs"`
		}
		if call.RecvJSON(&req) != nil || req.AlertID == "" || req.LeaseMS == 0 || req.LeaseMS > 30000 || math.IsNaN(req.Gain) || req.Gain < 0 || req.Gain > 1 {
			_ = call.End(3, "invalid alarm playback request")
			return
		}
		if req.MusicQuery != "marusia:alarm" {
			_ = call.SendJSON(map[string]any{"started": false})
			_ = call.End(0, "")
			return
		}
		p, old, renewed := a.alarm.acquire(a.ctx, req.AlertID, time.Duration(req.LeaseMS)*time.Millisecond)
		if p == nil {
			_ = call.SendJSON(map[string]any{"started": renewed})
			_ = call.End(0, "")
			return
		}
		ready := make(chan bool, 1)
		go func() {
			defer close(p.done)
			defer p.cancel()
			defer p.timer.Stop()
			if old != nil {
				select {
				case <-old.done:
				case <-p.ctx.Done():
					ready <- false
					return
				}
			}
			a.playAlarm(p, req.Gain, ready)
		}()
		started := false
		select {
		case started = <-ready:
		case <-ctx.Done():
			p.cancel()
		case <-p.ctx.Done():
		}
		if ctx.Err() != nil || p.ctx.Err() != nil {
			started = false
		}
		if call.SendJSON(map[string]any{"started": started}) != nil {
			p.cancel()
			_ = call.End(13, "alarm response failed")
			return
		}
		_ = call.End(0, "")
	})
	a.client.Handle(alarmPlayerService, "StopManagedAlarm", func(ctx context.Context, call *capsulad.ServerCall) {
		if !a.alarmClockCaller(ctx, call) {
			_ = call.End(7, "clock caller required")
			return
		}
		var req struct {
			AlertID string `json:"alertId"`
		}
		if call.RecvJSON(&req) != nil || req.AlertID == "" {
			_ = call.End(3, "invalid alarm stop")
			return
		}
		a.alarm.stop(req.AlertID)
		_ = call.SendJSON(map[string]any{})
		_ = call.End(0, "")
	})
}

// Only a new alert starts a worker. Renewals of a failed or expired stream
// must return false so Clock switches to its chime instead of restarting it.
func (s *alarmPlayer) acquire(parent context.Context, id string, lease time.Duration) (play, previous *alarmPlayback, renewed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if parent.Err() != nil || now.Before(s.stopped[id]) {
		return nil, nil, false
	}
	old := s.current
	if old != nil {
		if old.id == id {
			if !old.started || old.ctx.Err() != nil || !now.Before(old.deadline) {
				return nil, nil, false
			}
			old.deadline = now.Add(lease)
			old.timer.Reset(lease)
			return nil, nil, true
		}
		old.timer.Stop()
		old.cancel()
	}
	ctx, cancel := context.WithCancel(parent)
	p := &alarmPlayback{id: id, ctx: ctx, cancel: cancel, done: make(chan struct{}), deadline: now.Add(lease)}
	p.timer = time.AfterFunc(lease, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current == p && !time.Now().Before(p.deadline) {
			p.cancel()
		}
	})
	s.current = p
	return p, old, false
}

func (s *alarmPlayer) stop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A stop can overtake a start while the caller identity is being checked.
	if s.stopped == nil {
		s.stopped = make(map[string]time.Time)
	}
	now := time.Now()
	for key, until := range s.stopped {
		if !now.Before(until) {
			delete(s.stopped, key)
		}
	}
	s.stopped[id] = now.Add(time.Minute)
	if p := s.current; p != nil && p.id == id {
		p.timer.Stop()
		p.cancel()
	}
}

func (a *app) playAlarm(p *alarmPlayback, gain float64, ready chan<- bool) {
	started := false
	defer func() {
		if !started {
			ready <- false
		}
	}()
	a.mu.Lock()
	protocol, ringtone, capabilities := a.protocol, a.values.AlarmRingtone, a.cfg.CapabilitiesJSON
	a.mu.Unlock()
	if protocol == nil || ringtone == "" || p.ctx.Err() != nil {
		return
	}
	url, err := protocol.ResolveAlarmMusic(p.ctx, ringtone, capabilities)
	if err != nil || p.ctx.Err() != nil {
		return
	}
	a.music.control("pause")
	playback, err := a.client.OpenPlayback(p.ctx, outputEndpoint, capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: vkclient.SampleRate, Channels: 1}, "")
	if err != nil {
		return
	}
	defer playback.Abort()
	auth := mediaAuthorization(url, vendorOrigin(protocol.BaseURL()), authorization(protocol))
	var next time.Time
	for p.ctx.Err() == nil {
		wrote := false
		err = a.fetch.StreamMedia(p.ctx, url, auth, func(pcm []byte) error {
			for len(pcm) > 0 {
				if delay := time.Until(next); delay > 0 {
					timer := time.NewTimer(delay)
					select {
					case <-p.ctx.Done():
						timer.Stop()
						return p.ctx.Err()
					case <-timer.C:
					}
				}
				n := min(len(pcm), 640) &^ 1
				if n == 0 {
					return errors.New("alarm audio is not aligned to 16-bit samples")
				}
				if gain > 0 && gain < 1 {
					for i := 0; i+1 < n; i += 2 {
						sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
						binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(float64(sample)*gain)))
					}
				}
				if err := p.ctx.Err(); err != nil {
					return err
				}
				if err := playback.Write(pcm[:n]); err != nil {
					return err
				}
				wrote = true
				if !started {
					a.alarm.mu.Lock()
					if p.ctx.Err() != nil || a.alarm.current != p {
						a.alarm.mu.Unlock()
						return context.Canceled
					}
					p.started = true
					a.alarm.mu.Unlock()
					started = true
					ready <- true
				}
				next = time.Now().Add(time.Duration(n) * time.Second / (vkclient.SampleRate * 2))
				pcm = pcm[n:]
			}
			return nil
		})
		if err != nil || !wrote {
			return
		}
	}
}
