package assistant

import (
	"context"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/remote"
	"capsulad/apps/opencapsula/internal/ring"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/websocket"
)

const (
	pingInterval        = 20 * time.Second
	pongTimeout         = 10 * time.Second
	commandResultWrite  = 5 * time.Second
	commandBudget       = 10 * time.Second
	surfaceCommandLimit = 8
	inboundQueue        = 64
)

// session is one established device link and the turn runner that serializes
// conversations on it.
type session struct {
	a               *Assistant
	link            *remote.Link
	log             *log.Logger
	dialConfig      config.Config
	media           serverPlayer
	surfaces        surfaceOutputs
	surfaceHardware surfaceHardware

	ctx    context.Context
	cancel context.CancelFunc

	turns             chan activationItem
	remoteTurns       chan *turn
	alarmUpdates      chan alarmUpdate
	seenRemote        map[string]struct{}
	remoteHistory     []string
	remoteHistoryNext int
	wireBlocked       bool
	wireAmbiguous     bool
	ambiguousRemote   string
	dismissEpoch      uint64
	bridgePending     int    // guarded by mu; bounds plugin tool workers
	commandPending    int    // bounds workers including rejected command result writes
	commandSequence   uint64 // assigned by the websocket dispatcher

	mu      sync.Mutex
	active  *turn
	pending *activationItem
}

type alarmUpdate struct {
	received time.Time
	rings    []protocol.AlarmRing
}

type inboundFrame struct {
	op      websocket.Opcode
	payload []byte
	err     error
}

func newSession(a *Assistant, link *remote.Link, cfg config.Config) *session {
	return &session{
		a:            a,
		link:         link,
		dialConfig:   cfg,
		log:          a.log,
		turns:        make(chan activationItem, activationQueue),
		remoteTurns:  make(chan *turn, 1),
		alarmUpdates: make(chan alarmUpdate, 1),
		seenRemote:   make(map[string]struct{}),
	}
}

// run serves the link until it drops or the app exits. It returns only after
// the turn runner has released the microphone, playback and ring.
func (s *session) run() {
	s.ctx, s.cancel = context.WithCancel(s.a.ctx)
	defer s.cancel()
	s.a.mu.Lock()
	s.a.alarmSession = s
	if s.a.cfg != s.dialConfig {
		s.cancel()
	}
	s.a.mu.Unlock()
	s.a.notifyMedia()
	defer func() {
		s.a.mu.Lock()
		s.a.alarmSession = nil
		s.a.mu.Unlock()
		s.a.notifyMedia()
	}()

	inbound := make(chan inboundFrame, inboundQueue)
	pong := make(chan struct{}, 1)
	s.link.SetPongHandler(func([]byte) {
		select {
		case pong <- struct{}{}:
		default:
		}
	})
	go readInbound(s.ctx, s.link.Read, inbound)
	go s.keepAlive(pong)
	go s.runAlarmUpdates()

	runnerDone := make(chan struct{})
	go s.turnRunner(runnerDone)

	for {
		select {
		case <-s.ctx.Done():
			s.shutdown(runnerDone)
			return
		case item := <-s.a.activations:
			s.onActivation(item)
		case action := <-s.a.actions:
			s.onDismiss(action)
		case frame := <-inbound:
			if frame.err != nil {
				if s.ctx.Err() == nil {
					s.log.Printf("opencapsula: link read: %v", frame.err)
				}
				s.shutdown(runnerDone)
				return
			}
			s.dispatch(frame)
		}
	}
}

func (s *session) shutdown(runnerDone <-chan struct{}) {
	s.cancel()
	s.surfaces.resetAll()
	s.media.stop()
	s.mu.Lock()
	active := s.active
	if s.pending != nil {
		s.a.forgetRelease(s.pending.activation.ID)
	}
	s.pending = nil
	s.mu.Unlock()
	if active != nil {
		active.Cancel()
	}
	s.link.CloseNow()
	select {
	case <-runnerDone:
	case <-time.After(5 * time.Second):
		s.log.Printf("opencapsula: turn runner did not stop promptly")
	}
	s.drainTurns()
	s.a.ring.Release()
}

// readInbound keeps accepted frames ordered before EOF without doing routing
// or calling the framework SDK on the socket reader.
func readInbound(ctx context.Context, read func(context.Context) (websocket.Opcode, []byte, error), inbound chan<- inboundFrame) {
	for {
		op, payload, err := read(ctx)
		select {
		case inbound <- inboundFrame{op: op, payload: payload, err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *session) runAlarmUpdates() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case update := <-s.alarmUpdates:
			if err := s.a.ReplaceManagedAlarms(s.ctx, update.received, update.rings); err != nil && s.ctx.Err() == nil {
				s.log.Printf("opencapsula: managed alarm update failed: %v", err)
			}
		}
	}
}

func (s *session) keepAlive(pong <-chan struct{}) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			select {
			case <-pong:
			default:
			}
			if err := s.link.Ping(s.ctx); err != nil {
				if s.ctx.Err() == nil {
					s.log.Printf("opencapsula: ping: %v", err)
				}
				s.link.CloseNow()
				return
			}
			timer := time.NewTimer(pongTimeout)
			select {
			case <-pong:
				timer.Stop()
			case <-timer.C:
				select {
				case <-pong:
					continue
				default:
				}
				s.log.Printf("opencapsula: no pong within %s; dropping the link", pongTimeout)
				s.link.CloseNow()
				return
			case <-s.ctx.Done():
				timer.Stop()
				return
			}
		}
	}
}

func (s *session) dispatch(frame inboundFrame) {
	if s.ctx.Err() != nil {
		return
	}
	if frame.op == websocket.OpBinary {
		s.mu.Lock()
		active := s.active
		blocked := s.wireBlocked
		ambiguous := s.wireAmbiguous
		s.mu.Unlock()
		if ambiguous {
			s.cancel()
			return
		}
		if active != nil && !blocked {
			active.PushAudio(frame.payload)
		}
		return
	}
	if frame.op != websocket.OpText {
		return
	}
	message, err := protocol.Decode(frame.payload)
	if err != nil {
		s.log.Printf("opencapsula: inbound message: %v", err)
		return
	}
	switch message.Type {
	case protocol.TypeAlarms:
		update := alarmUpdate{received: time.Now(), rings: message.Alarms.Rings}
		select {
		case s.alarmUpdates <- update:
		default:
			select {
			case <-s.alarmUpdates:
			default:
			}
			select {
			case s.alarmUpdates <- update:
			default:
			}
		}
	case protocol.TypeRemoteTurn, protocol.TypeAnnounce:
		s.acceptRemote(message)
	case protocol.TypeTranscript:
		// Transcript content is private conversation data; do not persist it in logs.
	case protocol.TypeCommand:
		if message.Command != nil {
			s.commandSequence++
			s.dispatchCommand(message.TurnID, message.Command, s.commandSequence)
		}
	case protocol.TypeListenEnd:
		s.pushControl(control{kind: controlListenEnd, turnID: message.TurnID})
	case protocol.TypeInterrupted:
		s.mu.Lock()
		if active := s.active; active != nil {
			active.fencePluginCommands(message.TurnID)
		}
		s.mu.Unlock()
		s.pushControl(control{kind: controlInterrupted, turnID: message.TurnID})
	case protocol.TypeTurnComplete:
		s.mu.Lock()
		if s.ambiguousRemote != "" && message.TurnID == s.ambiguousRemote {
			s.wireAmbiguous = false
			s.ambiguousRemote = ""
			s.mu.Unlock()
			return
		}
		active := s.active
		if active != nil && active.fencePluginCommands(message.TurnID) {
			s.wireBlocked = true
		}
		s.mu.Unlock()
		if active != nil {
			active.PushControl(control{kind: controlComplete, turnID: message.TurnID})
		}
	case protocol.TypeError:
		if message.Error != nil {
			s.log.Printf("opencapsula: server error turn=%s code=%s message=%s",
				message.TurnID, message.Error.Code, message.Error.Message)
		}
		s.pushControl(control{kind: controlError, turnID: message.TurnID, serverErr: message.Error})
	case protocol.TypeReady:
		s.log.Printf("opencapsula: duplicate ready ignored")
	default:
		s.log.Printf("opencapsula: ignoring inbound %s", message.Type)
	}
}

// rememberRemote is called with s.mu held and retains a bounded recent history.
func (s *session) rememberRemote(id string) bool {
	if _, seen := s.seenRemote[id]; seen {
		return false
	}
	if len(s.remoteHistory) < 4096 {
		s.remoteHistory = append(s.remoteHistory, id)
	} else {
		delete(s.seenRemote, s.remoteHistory[s.remoteHistoryNext])
		s.remoteHistory[s.remoteHistoryNext] = id
		s.remoteHistoryNext = (s.remoteHistoryNext + 1) % len(s.remoteHistory)
	}
	s.seenRemote[id] = struct{}{}
	return true
}

// Binary audio has no turn ID. A duplicate or overlapping remote turn cannot be
// safely demultiplexed, so terminate the link before accepting more PCM.
func (s *session) acceptRemote(message *protocol.Message) {
	s.mu.Lock()
	if !s.rememberRemote(message.TurnID) || s.active != nil || s.pending != nil || len(s.turns) != 0 {
		if !s.wireAmbiguous && (s.active == nil || s.active.ID() != message.TurnID) {
			s.ambiguousRemote = message.TurnID
		} else {
			s.ambiguousRemote = ""
		}
		s.wireAmbiguous = true
		s.mu.Unlock()
		return
	}
	s.surfaces.dropPending()
	t := newTurn(s, nil)
	t.id = message.TurnID
	t.started = true
	t.remote = true
	t.askListen = message.Announce != nil && message.Announce.Listen
	t.setState(turnStateThinking)
	s.active = t
	s.wireBlocked = false
	s.remoteTurns <- t
	s.mu.Unlock()
}

func (s *session) pushControl(control control) {
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active == nil {
		return
	}
	active.PushControl(control)
}

func (s *session) onActivation(item activationItem) {
	if item.expired() {
		s.a.forgetRelease(item.activation.ID)
		s.log.Printf("opencapsula: activation %s expired before its turn", item.activation.ID)
		return
	}
	s.mu.Lock()
	item.dismissEpoch = s.dismissEpoch
	active := s.active
	if active == nil {
		queued := false
		select {
		case s.turns <- item:
			s.surfaces.dropPending()
			queued = true
		default:
		}
		s.mu.Unlock()
		if !queued {
			s.a.forgetRelease(item.activation.ID)
			s.log.Printf("opencapsula: activation %s dropped; turn queue is full", item.activation.ID)
		}
		return
	}
	state := active.State()
	if state == turnStateListening {
		s.mu.Unlock()
		s.a.forgetRelease(item.activation.ID)
		s.log.Printf("opencapsula: activation %s ignored while listening", item.activation.ID)
		return
	}
	if s.pending != nil {
		s.a.forgetRelease(s.pending.activation.ID)
	}
	s.pending = &item
	// Serialize barge-in cancellation with commitSurface's session lock:
	// the old turn cannot commit an output after its replacement is queued.
	active.Cancel()
	s.mu.Unlock()
	s.log.Printf("opencapsula: activation %s barges in on turn %s (%s)",
		item.activation.ID, active.ID(), state)
}

func (s *session) onDismiss(action actionItem) {
	if s.cancelForAlarm() == nil {
		s.surfaces.resetAll()
	}
	s.a.ring.Release()
	if action.invocation != nil {
		go s.a.notifyAction(action.invocation, true, "dismissed")
	}
}

// cancelForAlarm cancels existing turns and invalidates queued activations.
// It shares the same disposal path as a local dismissal.
func (s *session) cancelForAlarm() *turn {
	s.mu.Lock()
	s.dismissEpoch++
	active := s.active
	if s.pending != nil {
		s.a.forgetRelease(s.pending.activation.ID)
	}
	s.pending = nil
	s.drainTurns()
	// Discard staged work before canceling or releasing the active-turn lock;
	// the turn runner may wake and try to reserve it as soon as Cancel runs.
	s.surfaces.dropPending()
	if active != nil {
		active.Cancel()
	}
	s.mu.Unlock()
	if active != nil {
		s.log.Printf("opencapsula: local interrupt cancels turn %s", active.ID())
	}
	s.drainActivations()
	return active
}

func (s *session) drainTurns() {
	for {
		select {
		case item := <-s.turns:
			s.a.forgetRelease(item.activation.ID)
		default:
			return
		}
	}
}

func (s *session) drainActivations() {
	for {
		select {
		case item := <-s.a.activations:
			s.a.forgetRelease(item.activation.ID)
		default:
			return
		}
	}
}

// Capture the admitted turn on the wire reader, not when a worker eventually
// gets scheduled. Surface workers pin completion until their bounded SDK
// discovery resolves; the reader remains free to process PCM and dismissal.
func (s *session) dispatchCommand(turnID string, command *protocol.Command, sequence uint64) {
	if command == nil {
		return
	}
	pluginTool := isPluginTool(command.Action)
	command = normalizePluginCommand(command)
	s.mu.Lock()
	// Every command, including a refusal, needs a result write. Bound those
	// writers before spawning; a peer that exceeds the bound loses the link
	// rather than creating an unbounded number of blocked goroutines.
	if s.commandPending >= 16 {
		s.cancel()
		s.mu.Unlock()
		s.link.CloseNow()
		return
	}
	s.commandPending++
	active := s.active
	var admitted error
	var finish func()
	var pluginCtx context.Context
	if active == nil {
		admitted = fmt.Errorf("command does not belong to an active turn")
	} else if pluginTool && s.wireBlocked {
		admitted = fmt.Errorf("plugin command requires an active local turn")
	} else if pluginTool {
		pluginCtx, admitted = active.pluginContext(turnID)
		if admitted == nil && s.bridgePending >= 4 {
			admitted = fmt.Errorf("too many pending plugin commands")
			pluginCtx = nil
		}
		if admitted == nil && isSurfaceCommand(command.Action) {
			finish = active.surfaceCommands.start()
			if finish == nil {
				admitted = fmt.Errorf("too many pending surface commands")
				pluginCtx = nil
			}
		}
		if admitted == nil {
			s.bridgePending++
		}
	} else if admitted = active.admitCommand(turnID, command.Action); admitted == nil && isSurfaceCommand(command.Action) {
		if s.wireBlocked || active.ctx.Err() != nil {
			admitted = fmt.Errorf("surface command arrived after turn completion")
		} else if finish = active.surfaceCommands.start(); finish == nil {
			admitted = fmt.Errorf("too many pending surface commands")
		}
	}
	s.mu.Unlock()
	go s.handleCommand(turnID, command, sequence, active, admitted, finish, pluginCtx)
}

func (s *session) handleCommand(turnID string, command *protocol.Command, sequence uint64, active *turn, err error, finish func(), pluginCtx context.Context) {
	defer func() {
		s.mu.Lock()
		if pluginCtx != nil {
			s.bridgePending--
		}
		s.commandPending--
		s.mu.Unlock()
	}()
	var data map[string]any
	if err == nil {
		parent := active.ctx
		if pluginCtx != nil {
			parent = pluginCtx
		}
		ctx, cancel := context.WithTimeout(parent, commandBudget)
		data, err = s.executeCommand(ctx, active, command, sequence)
		cancel()
	}
	if finish != nil {
		finish()
	}
	if pluginCtx != nil && pluginCtx.Err() != nil {
		return
	}
	result := &protocol.CommandResult{ID: command.ID, OK: err == nil, Data: data}
	if err != nil {
		result.Error = err.Error()
		s.log.Printf("opencapsula: command %s failed: %v", command.Action, err)
	} else {
		s.log.Printf("opencapsula: command %s ok", command.Action)
	}
	writeCtx, writeCancel := context.WithTimeout(s.ctx, commandResultWrite)
	defer writeCancel()
	message := &protocol.Message{
		Type:          protocol.TypeCommandResult,
		TurnID:        turnID,
		CommandResult: result,
	}
	if pluginCtx != nil {
		_, err = s.link.SendMessageIf(writeCtx, message, func() bool { return pluginCtx.Err() == nil })
	} else {
		err = s.link.SendMessage(writeCtx, message)
	}
	if err != nil && s.ctx.Err() == nil {
		s.log.Printf("opencapsula: command result for %s: %v", command.Action, err)
	}
}

func (s *session) executeCommand(ctx context.Context, active *turn, command *protocol.Command, sequence uint64) (map[string]any, error) {
	if data, handled, err := s.executeBridgeTool(ctx, command); handled {
		return data, err
	}
	switch command.Action {
	case commands.ActionVolumeGet:
		state, err := s.a.client.AudioState(ctx)
		if err != nil {
			return nil, err
		}
		return commands.VolumeData(state), nil

	case commands.ActionVolumeSet, commands.ActionVolumeAdjust, commands.ActionVolumeMute:
		request := map[string]any{"conversationId": active.conversationKey()}
		switch command.Action {
		case commands.ActionVolumeMute:
			value, ok := command.Args["muted"].(bool)
			if !ok {
				return nil, fmt.Errorf("volume.mute requires muted")
			}
			request["muted"] = value
		default:
			key, field, lo := "level", "setVolume", 0.0
			if command.Action == commands.ActionVolumeAdjust {
				key, field, lo = "delta", "adjustVolume", -100
			}
			value, ok := command.Args[key].(float64)
			if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < lo || value > 100 {
				return nil, fmt.Errorf("%s requires %s in %.0f..100", command.Action, key, lo)
			}
			request[field] = value / 100
		}
		var state capsulad.AudioState
		if err := s.a.client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "ControlSpeaker", request, &state, commandBudget); err != nil {
			return nil, err
		}
		return commands.VolumeData(state), nil

	case commands.ActionMediaStatus:
		if data, ok := s.media.status(); ok {
			return data, nil
		}
		player, err := selectMediaPlayer(ctx, s.a.client)
		if err != nil {
			return nil, err
		}
		if player != nil {
			return player.data(), nil
		}
		state, err := s.a.client.BluetoothMediaState(ctx)
		if err != nil {
			return nil, err
		}
		return commands.MediaData(state), nil

	case commands.ActionMediaControl:
		operation, ok := command.String("operation")
		if !ok {
			return nil, fmt.Errorf("media.control requires an operation")
		}
		if data, ok, err := s.media.control(operation); ok {
			return data, err
		}
		player, err := selectMediaPlayer(ctx, s.a.client)
		if err != nil {
			return nil, err
		}
		if player != nil {
			return player.command(ctx, s.a.client, operation)
		}
		bluetoothCommand, err := commands.BluetoothCommand(operation)
		if err != nil {
			return nil, err
		}
		state, err := s.a.client.BluetoothMediaState(ctx)
		if err != nil {
			return nil, err
		}
		if !state.Present {
			return nil, fmt.Errorf("no Bluetooth audio source is connected")
		}
		state, err = s.a.client.BluetoothMediaCommand(ctx, bluetoothCommand)
		if err != nil {
			return nil, err
		}
		return commands.MediaData(state), nil

	case commands.ActionMediaPlayURL, commands.ActionMediaPlaySearch:
		arg, key := "url", "url"
		if command.Action == commands.ActionMediaPlaySearch {
			arg, key = "query", "q"
		}
		value, ok := command.String(arg)
		if !ok || value == "" {
			return nil, fmt.Errorf("%s requires %s", command.Action, arg)
		}
		return s.startServerMedia(ctx, key, value)

	case commands.ActionLightNight, commands.ActionRingSet, commands.ActionRingReset,
		commands.ActionDisplayShow, commands.ActionDisplayReset, commands.ActionSensorsGet:
		if !s.surfaceHardware.supports(command.Action) {
			return nil, fmt.Errorf("action %q is unavailable on this device", command.Action)
		}
		return s.surfaceCommand(ctx, active, command, sequence)

	case commands.ActionConversationEnd:
		active.SetEnding()
		return map[string]any{"ending": true}, nil
	default:
		return nil, fmt.Errorf("unsupported action %q", command.Action)
	}
}

func (a *Assistant) notifyAction(invocation *capsulad.ActionInvoked, succeeded bool, detail string) {
	if invocation == nil || invocation.ID == "" {
		return
	}
	if err := a.client.NotifyActionResult(invocation.ID, succeeded, detail); err != nil {
		a.log.Printf("opencapsula: action result: %v", err)
	}
}

// turnRunner serializes conversations. A barge-in stores exactly one pending
// activation and cancels the active turn; the runner starts that activation
// after the old microphone, playback and conversation are released.
func (s *session) turnRunner(done chan<- struct{}) {
	defer close(done)
	for {
		var t *turn
		s.mu.Lock()
		if s.active != nil && s.active.remote {
			t = s.active
			select {
			case <-s.remoteTurns:
			default:
			}
			s.mu.Unlock()
		} else {
			s.mu.Unlock()
			item, remoteTurn, ok := s.nextTurn()
			if !ok {
				return
			}
			if remoteTurn != nil {
				t = remoteTurn
			} else {
				if item.expired() {
					s.a.forgetRelease(item.activation.ID)
					continue
				}
				t = newTurn(s, &item)
				s.mu.Lock()
				if item.dismissEpoch != s.dismissEpoch {
					s.mu.Unlock()
					t.cancel()
					s.a.forgetRelease(item.activation.ID)
					continue
				}
				if s.active != nil {
					if s.pending != nil {
						s.a.forgetRelease(s.pending.activation.ID)
					}
					s.pending = &item
					s.mu.Unlock()
					t.cancel()
					continue
				}
				s.active = t
				s.wireBlocked = false
				s.mu.Unlock()
			}
		}
		t.run()
		if t.activation != nil {
			s.a.forgetRelease(t.activation.activation.ID)
		}
		failed := t.Failed()

		s.mu.Lock()
		if failed {
			s.surfaces.dropPending()
		}
		if s.active == t {
			s.active = nil
		}
		hasPending := s.pending != nil
		s.mu.Unlock()

		if hasPending {
			continue
		}
		if s.ctx.Err() != nil {
			return
		}
		if failed {
			s.showError()
		} else {
			s.a.ring.Release()
			s.showSurfaces()
		}
	}
}

func (s *session) nextTurn() (activationItem, *turn, bool) {
	s.mu.Lock()
	if s.pending != nil && s.active == nil {
		item := *s.pending
		s.pending = nil
		s.mu.Unlock()
		return item, nil, true
	}
	s.mu.Unlock()
	select {
	case t := <-s.remoteTurns:
		return activationItem{}, t, true
	case item := <-s.turns:
		return item, nil, true
	case <-s.ctx.Done():
		return activationItem{}, nil, false
	}
}

// showError leaves the red indication visible briefly, unless a newer turn
// already took the ring.
func (s *session) showError() {
	s.a.ring.Set(ring.StateError)
	generation := s.a.ring.Generation()
	go func() {
		timer := time.NewTimer(1200 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			if s.a.ring.Generation() == generation {
				s.a.ring.Release()
			}
		case <-s.ctx.Done():
			return
		}
	}()
}
