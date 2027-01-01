package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"capsulad/apps/marusia/internal/settings"
	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/apps/marusia/internal/vkproto/clientpb"
	"capsulad/apps/marusia/internal/vkproto/optionspb"
	"capsulad/apps/marusia/internal/vkproto/phrasepb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// A control socket belongs to the authenticated client, not to an activation.
// A settings change joins the reader before closing its transport. Pushes have
// neither a speaker-control grant nor authority to open a microphone.
type deviceControl struct {
	mu           sync.Mutex
	protocol     *vkclient.Client
	capabilities string
	cancel       context.CancelFunc
	done         chan struct{}
	settingsMu   sync.Mutex
	stock        stockSettings
	executing    atomic.Pointer[clientpb.PhraseExecuting]
	// Accessed only by the serialized activation worker, under protocolMu.
	next dialogState
}

type dialogState struct {
	callback []byte
	dialog   *optionspb.RequestDialogOptions
	flow     *phrasepb.SpeechRequestFlowmodeOptions
}

type device struct {
	a              *app
	protocol       *vkclient.Client
	config         settings.Config
	conversationID string
	active, listen bool
	speaking       func()
}

func newDevice(a *app, p *vkclient.Client, cfg settings.Config, id string) *device {
	return &device{a: a, protocol: p, config: cfg, conversationID: id, active: true}
}

func (a *app) stopControlLocked() {
	c := &a.control
	if c.cancel != nil {
		c.cancel()
		<-c.done
		c.settingsMu.Lock()
		hadNight := c.stock.night != nil
		c.stock = stockSettings{}
		c.settingsMu.Unlock()
		if hadNight && a.ctx.Err() == nil {
			_ = a.client.CallJSON(a.ctx, "", assistantRPC, "SetAssistantLights", map[string]any{"clockNight": map[string]any{"enabled": false}}, nil, 2*time.Second)
		}
		c.cancel, c.done, c.protocol = nil, nil, nil
	}
}

func (a *app) stopControl() {
	c := &a.control
	c.mu.Lock()
	defer c.mu.Unlock()
	a.stopControlLocked()
	a.music.stop()
}

func (a *app) startControl(p *vkclient.Client, cfg settings.Config) {
	if !p.Session().Present() || a.ctx.Err() != nil {
		return
	}
	c := &a.control
	c.mu.Lock()
	defer c.mu.Unlock()
	token := vkclient.CapabilitiesHex(cfg.CapabilitiesJSON)
	if c.protocol == p && c.capabilities == token {
		return
	}
	a.stopControlLocked()
	ctx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})
	c.cancel, c.done, c.protocol, c.capabilities = cancel, done, p, token
	go func() {
		defer close(done)
		d := &device{a: a, protocol: p, config: cfg}
		delay := time.Second
		for ctx.Err() == nil {
			opened := time.Now()
			err := p.WatchControl(ctx, token, d.refreshSettings, d.execute)
			if ctx.Err() != nil || vkclient.IsCode(err, vkclient.CodeUnauthenticated) || vkclient.IsCode(err, vkclient.CodePermissionDenied) {
				return
			}
			if time.Since(opened) > time.Minute {
				delay = time.Second
			}
			sleep(ctx, delay)
			delay = min(delay*2, time.Minute)
		}
	}()
}

func (d *device) execute(ctx context.Context, cmd vkclient.Command) error {
	remaining := 256
	return d.dispatch(ctx, cmd, 0, &remaining)
}

func (d *device) dispatch(ctx context.Context, cmd vkclient.Command, depth int, remaining *int) error {
	if *remaining <= 0 {
		return errors.New("too many event commands")
	}
	*remaining--
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case cmd.Kind == vkclient.CommandListen || cmd.TypeURL == "enter_flowmode":
		if !d.active {
			return errors.New("a control push cannot start listening")
		}
		var fields struct {
			DialogMode string `json:"dialog_mode"`
			ChatID     string `json:"chat_id"`
		}
		if len(cmd.Payload) > 0 && json.Unmarshal(cmd.Payload, &fields) != nil {
			return errors.New("invalid dialog command")
		}
		next := dialogState{callback: cmd.CallbackData}
		if fields.DialogMode != "" || fields.ChatID != "" {
			next.dialog = &optionspb.RequestDialogOptions{DialogMode: fields.DialogMode, ChatId: fields.ChatID}
		}
		if cmd.TypeURL == "enter_flowmode" {
			next.flow = &phrasepb.SpeechRequestFlowmodeOptions{}
		}
		d.a.control.next = next
		d.listen = true
		return nil
	case cmd.Kind == vkclient.CommandSendEvent:
		if depth >= 4 {
			return errors.New("recursive skill event")
		}
		opts := vkclient.SpeechOptions{CapabilitiesJSON: d.config.CapabilitiesJSON}
		d.a.snapshotSpeaker(ctx, &opts)
		reply, err := d.protocol.SendEvent(ctx, cmd, opts)
		if err != nil {
			return err
		}
		for _, step := range reply {
			if err := d.dispatch(ctx, step, depth+1, remaining); err != nil {
				return err
			}
		}
		return nil
	case cmd.Kind == vkclient.CommandPlayURL && !cmd.Media:
		if cmd.URL == "" {
			return errors.New("empty playback URL")
		}
		player := speaker{client: d.a.client, fetch: d.a.fetch, protocol: d.protocol, conversationID: d.conversationID, vendorOrigin: vendorOrigin(d.protocol.BaseURL())}
		if d.speaking != nil {
			return player.PlayStarted(ctx, cmd.URL, d.speaking)
		}
		return player.Play(ctx, cmd.URL)
	case cmd.Media || cmd.Kind == vkclient.CommandBgMusic || cmd.Kind == vkclient.CommandPlayURLsPreload || cmd.Kind == vkclient.CommandBgMusicPreload:
		return d.mediaCommand(ctx, cmd)
	case cmd.Kind == vkclient.CommandDevice:
		return d.settingsCommand(ctx, cmd)
	case cmd.Kind == vkclient.CommandShowText:
		return nil // No general-purpose text display on these speakers.
	default:
		return fmt.Errorf("unsupported command %q", cmd.TypeURL)
	}
}

func (a *app) applyDialog(opts *vkclient.SpeechOptions) {
	next := a.control.next
	a.control.next = dialogState{}
	if opts.ActivationType != "listen_command" {
		return
	}
	opts.CallbackData, opts.Dialog, opts.Flow = next.callback, next.dialog, next.flow
	if next.flow != nil {
		opts.ActivationType = "flowmode"
	}
}

// Take one bounded snapshot before opening the phrase. The control socket is
// deliberately not a source of truth for the speaker's physical state.
func (a *app) fillSpeechState(parent context.Context, opts *vkclient.SpeechOptions) {
	a.applyDialog(opts)
	a.snapshotSpeaker(parent, opts)
}

func (a *app) snapshotSpeaker(parent context.Context, opts *vkclient.SpeechOptions) {
	ctx, cancel := context.WithTimeout(parent, 500*time.Millisecond)
	defer cancel()
	state := &clientpb.PlatformSpecific_Capsula{MicOn: true, PhraseExecuting: a.control.executing.Load()}
	opts.State = state
	info := &clientpb.PlayerPlaybackInfo{MediaState: clientpb.MediaState_MEDIA_STATE_STOP}
	opts.Player = &clientpb.PlayerData{PlaybackInfo: info}
	if audio, err := a.client.AudioState(ctx); err == nil {
		state.MicOn = !audio.MicrophoneMuted
		state.Volume = audio.MasterVolume
		opts.Player.Volume = wrapperspb.Int32(int32(math.Round(float64(audio.MasterVolume) * 100)))
	}
	if lights, err := a.client.AssistantLights(ctx); err == nil && lights.Clock {
		state.ClockBrightness = int32(math.Round(float64(lights.ClockBrightness) * 100))
		if lights.ClockAutomatic {
			state.ClockBrightness = -1
		}
	}
	var metadata struct {
		Model string `json:"model"`
	}
	if a.client.CallJSON(ctx, "", deviceService, "GetInfo", nil, &metadata, 500*time.Millisecond) == nil {
		opts.Brand = metadata.Model
	}
	selected, err := a.selectedMusic(ctx)
	if err == nil && selected != nil && selected.state != "bluetooth" {
		selected.report(info)
	} else if bt, err := a.client.BluetoothMediaState(ctx); err == nil && (bt.ObservedPlaying || bt.ObservedPaused) {
		info.Runner = &clientpb.PlayerPlaybackInfo_Bluetooth{Bluetooth: &clientpb.PlayerRunnerBluetooth{}}
		reportTrack(info, bt.Title, bt.Artist, bt.Album, uint64(bt.DurationMS), uint64(bt.PositionMS), bt.ObservedPlaying)
	} else if player := a.music.state(); player["present"] == true {
		// AppBus enumeration can time out. Local playback remains observable.
		info.Runner = &clientpb.PlayerPlaybackInfo_PhrasePlaylist{PhrasePlaylist: &clientpb.PlayerRunnerPhrasePlaylist{}}
		reportTrack(info, player["title"].(string), player["artist"].(string), "", player["durationMs"].(uint64), player["positionMs"].(uint64), player["playing"] == true)
	}
	opts.MediaState = info.MediaState
}

func (choice *musicChoice) report(info *clientpb.PlayerPlaybackInfo) {
	if choice.app == "org.capsulad.marusia" && choice.id == musicID {
		info.Runner = &clientpb.PlayerPlaybackInfo_PhrasePlaylist{PhrasePlaylist: &clientpb.PlayerRunnerPhrasePlaylist{}}
	}
	// The protocol has no generic runner. Never label another provider as
	// Spotify, Bluetooth or a playlist started by this phrase.
	reportTrack(info, choice.title, choice.artist, choice.album, choice.duration, choice.position, choice.state == "PLAYBACK_PLAYING" || choice.state == "PLAYBACK_BUFFERING")
}

func reportTrack(info *clientpb.PlayerPlaybackInfo, title, artist, album string, duration, position uint64, playing bool) {
	info.TrackMeta = &clientpb.PlayerTrackMeta{Title: title, Artist: artist, Album: album}
	if duration > 0 {
		seconds := wrapperspb.Double(float64(duration) / 1000)
		info.TrackMeta.Duration = seconds
		info.SeekableTrackState = &clientpb.PlayerSeekableTrackState{Elapsed: float64(min(position, duration)) / 1000, Duration: seconds}
	}
	if playing {
		info.MediaState = clientpb.MediaState_MEDIA_STATE_PLAY
	} else {
		info.MediaState = clientpb.MediaState_MEDIA_STATE_STOP
	}
}

func (a *app) commandProgress(id string, executed, left int, tts bool) {
	if id == "" {
		a.control.executing.Store(nil)
		return
	}
	state := &clientpb.PhraseExecuting{PhraseId: id, CommandsExecuted: int32(executed), CommandsLeft: int32(left)}
	if tts {
		state.CurrentCommandType = clientpb.PhraseExecuting_COMMAND_TYPE_TTS
	}
	a.control.executing.Store(state)
}
