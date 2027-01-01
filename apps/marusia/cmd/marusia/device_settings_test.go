package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type settingsTestCall struct {
	state    settingsClockState
	calls    []string
	requests []map[string]any
	fail     string
}

func (f *settingsTestCall) CallJSON(_ context.Context, app, service, method string, request, response any, _ time.Duration) error {
	if app == "" && service == assistantRPC && (method == "ControlSpeaker" || method == "SetAssistantLights") {
		f.requests = append(f.requests, request.(map[string]any))
		return nil
	}
	if app != "capsulad.clock" || service != marusiaClockService {
		return errors.New("wrong clock destination")
	}
	f.calls = append(f.calls, method)
	if method == f.fail {
		return errors.New("clock failure")
	}
	if method == "GetState" {
		*response.(*settingsClockState) = f.state
		return nil
	}
	f.requests = append(f.requests, request.(map[string]any))
	return nil
}

func TestStockBluetoothRequiresVoiceTurn(t *testing.T) {
	f := &settingsTestCall{}
	for _, tc := range []struct {
		active        bool
		id, raw, want string
	}{
		{false, "turn", `{"turn_on":true}`, ""},
		{true, "", `{"turn_on":false}`, ""},
		{true, "turn", `{}`, ""},
		{true, "turn", `{"turn_on":"false"}`, ""},
		{true, "turn", `{"turn_on":true}`, "SPEAKER_BLUETOOTH_PAIR"},
		{true, "turn", `{"turn_on":false}`, "SPEAKER_BLUETOOTH_OFF"},
	} {
		f.requests = nil
		err := stockBluetooth(context.Background(), f, tc.active, tc.id, []byte(tc.raw))
		if tc.want == "" {
			if err == nil || len(f.requests) != 0 {
				t.Fatalf("unsafe Bluetooth request: %+v %v", tc, f.requests)
			}
		} else if err != nil || len(f.requests) != 1 || f.requests[0]["conversationId"] != tc.id || f.requests[0]["bluetooth"] != tc.want {
			t.Fatalf("%+v: %v %v", tc, err, f.requests)
		}
	}
}

func TestStockAlarmTable(t *testing.T) {
	f := &settingsTestCall{}
	var stock stockSettings
	if err := stock.profile(context.Background(), f, "general", []byte(`{"alarm_volume":40,"master_volume":85,"clock_enabled":false,"revision":3}`), true, ""); err != nil || len(f.requests) != 0 {
		t.Fatalf("background profile changed local controls: %v %v", err, f.requests)
	}
	err := stock.replaceAlarms(context.Background(), f, []stockAlarm{{ID: "off"}, {ID: "once", Enabled: true, First: 100}, {ID: "weekly", Enabled: true, Weekdays: []int{0, 6}, Seconds: 3600}})
	if err != nil {
		t.Fatal(err)
	}
	rings := f.requests[0]["alarms"].([]managedRing)
	if len(rings) != 2 || rings[0].At != 100000 || rings[1].Days != 65 || rings[1].Seconds != 3600 || rings[1].ID != "alarm:weekly" {
		t.Fatalf("alarm schedule: %v", rings)
	}
	for _, ring := range rings {
		if ring.Music != "marusia:alarm" || ring.Gain != .4 || ring.Silent {
			t.Fatalf("alarm music selector: %v", ring)
		}
	}
	for _, raw := range []string{`{"alarm_volume":0,"revision":4}`, `{"alarm_volume":99,"revision":3}`} {
		if err := stock.profile(context.Background(), f, "general", []byte(raw), false, ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.requests) != 2 || !f.requests[1]["alarms"].([]managedRing)[0].Silent {
		t.Fatalf("silent or stale update: %v", f.requests)
	}
	f = &settingsTestCall{}
	if err := replaceStockRings(context.Background(), f, reminderPrefix, []stockAlarm{{ID: "r", Enabled: true, First: 100}}, stock.alarmVolume); err != nil {
		t.Fatal(err)
	}
	if rings := f.requests[0]["alarms"].([]managedRing); len(rings) != 1 || rings[0].Music != "" || rings[0].Silent {
		t.Fatalf("reminder received alarm music: %v", rings)
	}
}

func TestClockProfiles(t *testing.T) {
	f := &settingsTestCall{}
	var s stockSettings
	apply := func(group, raw string) error {
		return s.profile(context.Background(), f, group, []byte(raw), false, "")
	}
	if err := apply("general", `{"clock_brightness":-1,"clock_night_brightness":15}`); err != nil || f.requests[0]["clockAutomatic"] != true || f.requests[0]["clockBrightness"] != nil {
		t.Fatalf("auto: %v %v", f.requests, err)
	}
	if err := apply("night_mode", `{"revision":7,"scheduled":true,"start_at":79200,"stop_at":36000}`); err != nil {
		t.Fatal(err)
	}
	if got := f.requests[1]["clockNight"]; !reflect.DeepEqual(got, map[string]any{"startSeconds": 79200, "stopSeconds": 36000, "brightness": .15}) {
		t.Fatalf("schedule: %v", got)
	}
	if err := apply("night_mode", `{"revision":6,"enabled":false}`); err != nil || len(f.requests) != 2 {
		t.Fatal("stale revision changed the clock")
	}
	if err := apply("general", `{"clock_brightness":0,"clock_night_brightness":-1}`); err != nil || f.requests[2]["clockAutomatic"] != false || f.requests[2]["clockBrightness"] != float64(0) || f.requests[2]["clockNight"].(map[string]any)["brightness"] != nil {
		t.Fatalf("manual off vs automatic: %v %v", f.requests, err)
	}
	for group, raw := range map[string]string{"general": `{"clock_brightness":-2}`, "night_mode": `{"scheduled":true,"start_at":0,"stop_at":86400}`} {
		if apply(group, raw) == nil || len(f.requests) != 3 {
			t.Fatalf("applied bad %s", group)
		}
	}
	if err := apply("general", `{"master_volume":70}`); err == nil {
		t.Fatal("push changed volume without a conversation")
	}
	if err := apply("night_mode", `{"revision":8,"enabled":false}`); err != nil || f.requests[3]["clockNight"].(map[string]any)["enabled"] != false {
		t.Fatalf("night mode release: %v", err)
	}
}

func TestAlarmPlaybackLease(t *testing.T) {
	var s alarmPlayer
	start := func(id string, lease time.Duration) (*alarmPlayback, bool) {
		p, _, renewed := s.acquire(context.Background(), id, lease)
		return p, renewed
	}
	p, _ := start("first", time.Minute)
	s.stop("first")
	if p.ctx.Err() == nil {
		t.Fatal("dismissal did not cancel pending resolution")
	}
	if late, ok := start("first", time.Minute); late != nil || ok {
		t.Fatal("late start revived dismissed alarm")
	}
	p, _ = start("second", time.Minute)
	defer s.stop("second")
	s.mu.Lock()
	p.started = true
	s.mu.Unlock()
	if next, ok := start("second", time.Millisecond); next != nil || !ok {
		t.Fatal("renewal replaced a playing stream")
	}
	s.stop("first")
	select {
	case <-p.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("lease expiry did not stop playback")
	}
	if next, ok := start("second", time.Minute); next != nil || ok {
		t.Fatal("expired stream did not yield to Clock")
	}
}

func TestStockTimerTableReconcilesOnlyOwnedTimers(t *testing.T) {
	now := time.Unix(1000, 0)
	old := desiredStockTimer{id: 1, deadline: 1200, name: "tea"}
	retained := desiredStockTimer{id: 2, deadline: 1300, name: "bread"}
	f := &settingsTestCall{state: settingsClockState{Timers: []settingsTimer{
		{ID: "owned-old", Label: stockTimerLabel(old), Status: "TIMER_STATUS_RUNNING"},
		{ID: "owned-keep", Label: stockTimerLabel(retained), Status: "TIMER_STATUS_RUNNING"},
		{ID: "foreign", Label: "other timer", Status: "TIMER_STATUS_RUNNING"},
	}}}
	timestamp, delta := int64(1300), int64(300)
	if err := reconcileStockTimers(context.Background(), f, []stockTimer{{ID: 2, Name: "bread", Timestamp: &timestamp, Delta: &delta}}, true, now); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"GetState", "CancelTimer"}) {
		t.Fatalf("calls = %v", f.calls)
	}
	if f.requests[0]["timerId"] != "owned-old" {
		t.Fatalf("cancel request = %v", f.requests[0])
	}
}

func TestStockTimerReplacementAndCompletedAlert(t *testing.T) {
	now := time.Unix(1000, 0)
	old := desiredStockTimer{id: 7, deadline: 999, name: "tea"}
	f := &settingsTestCall{state: settingsClockState{
		Timers: []settingsTimer{{ID: "finished", Label: stockTimerLabel(old), Status: "TIMER_STATUS_COMPLETED"}},
		Alerts: []settingsAlert{{ID: "alert", Source: "finished"}, {ID: "foreign-alert", Source: "foreign"}},
	}}
	delta := int64(60)
	if err := reconcileStockTimers(context.Background(), f, []stockTimer{{ID: 7, Name: "tea", Delta: &delta}}, false, now); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"GetState", "DismissAlert", "StartTimer"}) {
		t.Fatalf("calls = %v", f.calls)
	}
	if f.requests[0]["alertId"] != "alert" {
		t.Fatalf("dismiss request = %v", f.requests[0])
	}
	if f.requests[1]["durationMs"] != int64(60000) {
		t.Fatalf("start request = %v", f.requests[1])
	}
}

func TestStockTimerTableRejectsInvalidBeforeChanges(t *testing.T) {
	f := &settingsTestCall{state: settingsClockState{Timers: []settingsTimer{{ID: "owned", Label: stockTimerLabel(desiredStockTimer{id: 1, deadline: 1200}), Status: "TIMER_STATUS_RUNNING"}}}}
	timestamp := int64(1200)
	err := reconcileStockTimers(context.Background(), f, []stockTimer{{ID: 2, Timestamp: &timestamp}}, true, time.Unix(1000, 0))
	if err == nil {
		t.Fatal("expected invalid table error")
	}
	if !reflect.DeepEqual(f.calls, []string{"GetState"}) {
		t.Fatalf("unexpected mutations: %v", f.calls)
	}
}

func TestStockTimerCancelFailureStopsReplacement(t *testing.T) {
	f := &settingsTestCall{fail: "CancelTimer", state: settingsClockState{Timers: []settingsTimer{{ID: "owned", Label: stockTimerLabel(desiredStockTimer{id: 1, deadline: 1200}), Status: "TIMER_STATUS_RUNNING"}}}}
	delta := int64(400)
	if err := reconcileStockTimers(context.Background(), f, []stockTimer{{ID: 1, Delta: &delta}}, false, time.Unix(1000, 0)); err == nil {
		t.Fatal("expected clock failure")
	}
	if !reflect.DeepEqual(f.calls, []string{"GetState", "CancelTimer"}) {
		t.Fatalf("calls = %v", f.calls)
	}
}
