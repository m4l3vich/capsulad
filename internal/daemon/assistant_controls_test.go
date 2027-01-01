package daemon

import (
	"context"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/bluetooth"
	"capsulad/internal/settings"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type speakerConversationStream struct {
	grpc.ServerStream
	ctx     context.Context
	started chan string
}

func (s *speakerConversationStream) Context() context.Context { return s.ctx }
func (s *speakerConversationStream) Send(event *frameworkv1.ConversationEvent) error {
	if event.GetStarted() != nil {
		s.started <- event.GetStarted().ConversationId
	}
	return nil
}

func TestAssistantSpeakerControlAuthorizationAndVolume(t *testing.T) {
	d := airPlayVolumeDaemon(t)
	runID, _, _, err := d.Launch(airPlayReceiverAppID, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, d, airPlayReceiverAppID, 10*time.Second)
	run, ok := d.sup.Get(runID)
	if !ok {
		t.Fatal("missing ready run")
	}
	patch := settings.UserSettings{Wakewords: []settings.WakewordBinding{{ModelID: "speaker-test", AppID: airPlayReceiverAppID, Enabled: true}}}
	if _, err := d.user.Update(0, patch, []string{"wakewords"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(airPlayVolumeContext(runID, run.PID, true))
	defer cancel()
	svc := &assistantService{d: d}
	stream := &speakerConversationStream{ctx: ctx, started: make(chan string, 1)}
	if err := svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "forged", SpeakerControl: true}, stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("forged activation: %v", err)
	}
	btCommand := func(id string, action frameworkv1.SpeakerBluetooth) error {
		_, err := svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: id, Command: &frameworkv1.ControlSpeakerRequest_Bluetooth{Bluetooth: action}})
		return err
	}
	const (
		pair       = frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_PAIR
		disconnect = frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_DISCONNECT
		enable     = frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_ON
		disable    = frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_OFF
	)
	for _, origin := range []string{"api", "touch"} {
		d.recordActivationGrant(origin, airPlayReceiverAppID, runID, "speaker-test", true, origin, d.clock.NowNS()+uint64(time.Minute))
		temp, end := context.WithCancel(ctx)
		s := &speakerConversationStream{ctx: temp, started: make(chan string, 1)}
		finished := make(chan error, 1)
		go func() {
			finished <- svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: origin, SpeakerControl: true}, s)
		}()
		id := <-s.started
		err := btCommand(id, disable)
		end()
		<-finished
		if origin == "api" && status.Code(err) != codes.PermissionDenied || origin == "touch" && err != nil {
			t.Fatalf("%s Bluetooth action: %v", origin, err)
		}
		if err := btCommand(id, pair); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("closed conversation paired: %v", err)
		}
	}
	d.recordActivationGrant("activation", airPlayReceiverAppID, runID, "speaker-test", true, "wakeword", d.clock.NowNS()+uint64(time.Minute))
	done := make(chan error, 1)
	go func() {
		done <- svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "activation", SpeakerControl: true}, stream)
	}()
	conversation := <-stream.started
	mem := d.bt.(*bluetooth.Memory)
	checkBT := func(incoming, pairing bool) {
		t.Helper()
		got, err := mem.Status(ctx)
		saved := d.user.Get().Values
		if err != nil || !got.Powered || got.IncomingConnections != incoming || got.Discoverable != pairing ||
			saved.BluetoothIncomingConnections != incoming || saved.BluetoothDiscoverable {
			t.Fatalf("want incoming=%v pairing=%v, got %+v err=%v saved=%v/%v", incoming, pairing, got, err, saved.BluetoothIncomingConnections, saved.BluetoothDiscoverable)
		}
	}
	checkBT(false, false)
	command := func(action frameworkv1.SpeakerBluetooth) {
		t.Helper()
		if err := btCommand(conversation, action); err != nil {
			t.Fatalf("%v: %v", action, err)
		}
	}
	command(enable)
	checkBT(true, false)
	command(pair)
	checkBT(true, true)
	timer := func() *time.Timer {
		d.btApplyMu.Lock()
		defer d.btApplyMu.Unlock()
		return d.btPairTimer
	}
	first := timer()
	command(pair)
	expire := func(t *time.Timer) {
		d.btApplyMu.Lock()
		defer d.btApplyMu.Unlock()
		d.expireVoicePairingLocked(t)
	}
	expire(first)
	checkBT(true, true)
	dev := bluetooth.Device{Address: "11:22:33:44:55:66", Name: "phone"}
	if err := mem.SimulateIncomingConnection(dev, bluetooth.MediaState{}); err != nil {
		t.Fatal(err)
	}
	expire(timer())
	checkBT(true, false)
	command(disconnect)
	peers, err := mem.PairedDevices(ctx)
	if err != nil || len(peers) != 1 || peers[0].Connected || !peers[0].Paired {
		t.Fatalf("disconnect lost bond: %v %v", peers, err)
	}
	checkBT(true, false)
	mem.SimulateConnect(dev, bluetooth.MediaState{})
	command(disable)
	checkBT(false, false)
	if media, err := mem.Media(ctx); err != nil || media.Present {
		t.Fatalf("speaker mode off left track: %v %v", media, err)
	}
	set := func(id string, v float32) (*frameworkv1.AudioState, error) {
		return svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: id, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: v}})
	}
	if _, err := svc.ControlSpeaker(airPlayVolumeContext(runID, run.PID, false), &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing peer credentials: %v", err)
	}
	if _, err := set("wrong", .2); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong conversation: %v", err)
	}
	wrongPeer := airPlayVolumeContext(runID, run.PID+1, true)
	if _, err := svc.ControlSpeaker(wrongPeer, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong peer: %v", err)
	}
	otherID, _, _, err := d.Launch("test.probe", map[string]string{"mode": "serve"})
	if err != nil {
		t.Fatal(err)
	}
	waitReady(t, d, "test.probe", 10*time.Second)
	other, ok := d.sup.Get(otherID)
	if !ok {
		t.Fatal("missing other run")
	}
	if _, err := svc.ControlSpeaker(airPlayVolumeContext(otherID, other.PID, true), &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_SetVolume{SetVolume: .2}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("wrong run: %v", err)
	}
	if state, err := svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_AdjustVolume{AdjustVolume: 1}}); err != nil || state.GetMasterVolume() != 1 {
		t.Fatalf("clamped adjustment: %v %v", state, err)
	}
	watchCtx, stopWatch := context.WithTimeout(ctx, 5*time.Second)
	defer stopWatch()
	watch, err := frameworkv1.NewAudioServiceClient(dialTest(t, d.cfg.SocketPath)).WatchAudioState(watchCtx, &frameworkv1.WatchAudioStateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := watch.Recv()
	if err != nil || initial.MasterVolume != 1 {
		t.Fatalf("audio snapshot: %v %v", initial, err)
	}
	checkAudio := func(volume float32, muted, wake bool) {
		t.Helper()
		for {
			got, err := watch.Recv()
			if err != nil {
				t.Fatalf("waiting for volume=%v mute=%v wake=%v: %v", volume, muted, wake, err)
			}
			if got.MasterVolume == volume && got.MicrophoneMuted == muted && got.WakewordEnabled == wake {
				return
			}
		}
	}
	if _, err := set(conversation, .4); err != nil {
		t.Fatal(err)
	}
	checkAudio(.4, initial.MicrophoneMuted, initial.WakewordEnabled)
	d.audio.SetMuted(!initial.MicrophoneMuted)
	checkAudio(.4, !initial.MicrophoneMuted, initial.WakewordEnabled)
	d.audio.SetMuted(initial.MicrophoneMuted)
	d.wake.SetEnabled(!initial.WakewordEnabled)
	checkAudio(.4, initial.MicrophoneMuted, !initial.WakewordEnabled)
	d.wake.SetEnabled(initial.WakewordEnabled)
	stopWatch()
	if err := svc.BeginConversation(&frameworkv1.BeginConversationRequest{ActivationId: "activation", SpeakerControl: true}, stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("reused activation: %v", err)
	}
	if _, err := set(conversation, .4); err != nil {
		t.Fatalf("set: %v", err)
	}
	mute := func(value bool) (*frameworkv1.AudioState, error) {
		return svc.ControlSpeaker(ctx, &frameworkv1.ControlSpeakerRequest{ConversationId: conversation, Command: &frameworkv1.ControlSpeakerRequest_Muted{Muted: value}})
	}
	if state, err := mute(true); err != nil || state.GetMasterVolume() != 0 {
		t.Fatalf("mute: %v %v", state, err)
	}
	if _, err := d.user.Update(0, settings.UserSettings{StartupSoundEnabled: true}, []string{"startup_sound_enabled"}); err != nil {
		t.Fatal(err)
	}
	if state, err := mute(false); err != nil || state.GetMasterVolume() != .4 {
		t.Fatalf("unmute: %v %v", state, err)
	}
	if _, err := mute(true); err != nil {
		t.Fatal(err)
	}
	if err := d.applyMasterVolume(.7); err != nil {
		t.Fatal(err)
	}
	if state, err := mute(false); err != nil || state.GetMasterVolume() != .7 {
		t.Fatalf("override: %v %v", state, err)
	}
	off := false
	brightness := float32(.32)
	switchRing := &frameworkv1.SetAssistantLightsRequest{Lights: &off, ClockBrightness: &brightness}
	before := d.user.Get().Values
	state, err := svc.SetAssistantLights(ctx, switchRing)
	after := d.user.Get().Values
	if err != nil || state.GetLights() || state.GetClockBrightness() != brightness || !after.RingBaselineOff || after.ClockBaselineOff != before.ClockBaselineOff || before.DefaultAppByResource["light.ring.main"] != after.DefaultAppByResource["light.ring.main"] {
		t.Fatalf("independent ring switch: %v %v", state, err)
	}
	auto := true
	if got, err := svc.SetAssistantLights(ctx, &frameworkv1.SetAssistantLightsRequest{ClockAutomatic: &auto}); err != nil || !got.ClockAutomatic || got.ClockBrightness != brightness {
		t.Fatalf("automatic clock: %v %v", got, err)
	}
	night := float32(.08)
	for _, n := range []*frameworkv1.AssistantClockNight{{StartSeconds: new(uint32)}, {StartSeconds: new(uint32), StopSeconds: new(uint32)}, {Brightness: func() *float32 { v := float32(2); return &v }()}} {
		if _, err := svc.SetAssistantLights(ctx, &frameworkv1.SetAssistantLightsRequest{ClockNight: n}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid night schedule accepted: %v", err)
		}
	}
	request := &frameworkv1.SetAssistantLightsRequest{ClockAutomatic: &off, ClockNight: &frameworkv1.AssistantClockNight{Enabled: true, Brightness: &night}}
	if got, err := svc.SetAssistantLights(ctx, request); err != nil || got.ClockAutomatic || got.ClockBrightness != brightness {
		t.Fatalf("night overwrote baseline: %v %v", got, err)
	}
	d.releaseClockNight("old-run")
	if got, ok := d.effectiveBrightness("display.segment.front"); !ok || float32(got) != night {
		t.Fatalf("night brightness: %v", got)
	}
	request.ClockNight.Enabled = false
	if _, err := svc.SetAssistantLights(ctx, request); err != nil {
		t.Fatal(err)
	}
	if got, ok := d.effectiveBrightness("display.segment.front"); !ok || float32(got) != brightness {
		t.Fatalf("day not restored: %v", got)
	}
	if _, err := d.user.Update(0, settings.UserSettings{Wakewords: []settings.WakewordBinding{}}, []string{"wakewords"}); err != nil {
		t.Fatal(err)
	}
	if _, err := set(conversation, .3); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("changed binding: %v", err)
	}
	if err := btCommand(conversation, pair); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unbound assistant paired: %v", err)
	}
	if _, err := svc.SetAssistantLights(ctx, switchRing); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unbound switch: %v", err)
	}
	cancel()
	<-done
	if _, err := set(conversation, .3); status.Code(err) != codes.Canceled {
		t.Fatalf("canceled: %v", err)
	}
}
