package device

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/sdk/capsulad"
)

type fakeClock struct {
	state    clockSnapshot
	methods  []string
	requests []any
	fail     string
}

func (f *fakeClock) Stream(context.Context, string, string, string, time.Duration) (*capsulad.RoutedCall, error) {
	return nil, errors.New("unavailable")
}

func (f *fakeClock) CallJSON(_ context.Context, _, _, method string, request, response any, _ time.Duration) error {
	f.methods = append(f.methods, method)
	f.requests = append(f.requests, request)
	if method == f.fail {
		return errors.New("unavailable")
	}
	switch method {
	case "GetState":
		*response.(*clockSnapshot) = f.state
	case "StartTimer":
		req := request.(map[string]any)
		*response.(*clockTimer) = clockTimer{ID: "native-new", Label: req["label"].(string), Duration: clockNumber(req["durationMs"].(uint64)), Started: 1700000000000, Status: "TIMER_STATUS_RUNNING"}
	case "ReplaceManagedAlarms":
		req := request.(map[string]any)
		remaining := []clockAlarm{}
		for _, alarm := range f.state.Alarms {
			if alarm.Owner != cadenceOwner || alarm.Ringing {
				remaining = append(remaining, alarm)
			}
		}
		for _, occurrence := range req["alarms"].([]managedOccurrence) {
			// Clock reports the next concrete occurrence even for a weekly
			// request without a first-time override. The fixture starts Sunday.
			if occurrence.Days != 0 && occurrence.At == 0 {
				day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
				for occurrence.Days&(1<<day.Weekday()) == 0 {
					day = day.AddDate(0, 0, 1)
				}
				occurrence.At = uint64(day.Add(time.Duration(occurrence.Seconds) * time.Second).UnixMilli())
			}
			remaining = append(remaining, clockAlarm{ID: occurrence.ID, Owner: cadenceOwner, ManagedID: occurrence.ID, Next: clockNumber(occurrence.At), Label: occurrence.Label, Gain: occurrence.Gain, Music: occurrence.Music})
		}
		f.state.Alarms = remaining
	}
	return nil
}

func TestAlarmsDescriptor(t *testing.T) {
	d := (&Alarms{}).Descriptor()
	if d.Id != "alarms" || len(d.Commands) != 8 {
		t.Fatalf("unexpected descriptor: %v", d)
	}
	for name, schema := range d.Commands {
		if !json.Valid([]byte(schema)) {
			t.Fatalf("%s schema invalid", name)
		}
	}
	if !json.Valid([]byte(d.StateSchema)) {
		t.Fatal("invalid state schema")
	}
}

func TestTimerStateAndCommands(t *testing.T) {
	ctx := context.Background()
	f := &fakeClock{state: clockSnapshot{Timers: []clockTimer{
		{ID: "foreign", Label: "Manual", Duration: 10000, Started: 1700000000000, Status: "TIMER_STATUS_RUNNING"},
		{ID: "native", Label: timerPrefix + "abc", Duration: 60000, Started: 1700000000000, Status: "TIMER_STATUS_RUNNING"},
	}, Alerts: []clockAlert{{ID: "alert", Source: "native", Kind: "ALERT_KIND_TIMER"}}}}
	a := &Alarms{client: f}
	state, err := a.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got alarmsState
	if err := json.Unmarshal([]byte(state.Json), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Timers) != 1 || got.Timers[0].ID != "abc" || got.Ringing == nil || got.Ringing.ID != "abc" {
		t.Fatalf("unexpected state: %+v", got)
	}
	for _, tc := range []struct{ name, raw, code string }{
		{"set_timer", `{"id":"new","seconds":10}`, "ok"},
		{"set_timer", `{"id":"abc","seconds":10}`, "ok"},
		{"set_timer", `{"id":"bad-id","seconds":10}`, "invalid"},
		{"set_timer", `{"id":"new","seconds":0}`, "invalid"},
		{"cancel_timer", `{"id":"abc"}`, "ok"},
		{"cancel_timer", `{"id":"abc","all":true}`, "invalid"},
		{"stop_ring", `{"kind":"timer","id":"abc"}`, "ok"},
		{"stop_ring", `{"kind":"alarm"}`, "not_found"},
		{"snooze", `{}`, "ok"},
	} {
		t.Run(tc.name+tc.raw, func(t *testing.T) {
			result := a.Handle(ctx, &cadencev2.CapabilityCommand{RequestId: "req", Name: tc.name, Json: tc.raw})
			if result.Code != tc.code || result.RequestId != "req" {
				t.Fatalf("got %+v", result)
			}
		})
	}
}

func TestTimerReplacementCancelsOldAndSnooze(t *testing.T) {
	m := managedEntry{Kind: "snooze", ID: "tea", TargetKind: "timer", At: time.Now().Add(time.Minute).UnixMilli()}
	key, err := m.key()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeClock{state: clockSnapshot{
		Timers: []clockTimer{{ID: "old", Label: timerPrefix + "tea", Status: "TIMER_STATUS_RUNNING", Duration: 10000}},
		Alarms: []clockAlarm{{Owner: cadenceOwner, ManagedID: key, Next: clockNumber(m.At)}},
	}}
	a := &Alarms{client: f}
	got := a.Handle(context.Background(), &cadencev2.CapabilityCommand{Name: "set_timer", Json: `{"id":"tea","seconds":20}`})
	if got.Code != "ok" {
		t.Fatal(got)
	}
	if len(f.state.Alarms) != 0 {
		t.Fatal("old snooze still scheduled")
	}
	found := false
	for i, method := range f.methods {
		if method == "CancelTimer" && f.requests[i].(map[string]any)["timerId"] == "old" {
			found = true
		}
	}
	if !found {
		t.Fatal("old timer was not cancelled")
	}
}

func TestManagedCommandsAndIsolation(t *testing.T) {
	ctx := context.Background()
	f := &fakeClock{state: clockSnapshot{Timezone: "UTC", Alarms: []clockAlarm{{ID: "manual", Label: "manual"}, {Owner: "another.app", ManagedID: "other", Next: clockNumber(time.Now().Add(time.Hour).UnixMilli())}}}}
	a := &Alarms{client: f}
	handle := func(name, raw string) *cadencev2.CommandResult {
		return a.Handle(ctx, &cadencev2.CapabilityCommand{Name: name, Json: raw})
	}
	if got := handle("set_alarm", `{"sessionId":"s","id":"a1","time":"23:59","days":["mon","wed"]}`); got.Code != "ok" {
		t.Fatalf("set alarm: %v", got)
	}
	if got := handle("set_reminder", `{"id":"r1","label":"Tea","inSeconds":60}`); got.Code != "ok" {
		t.Fatalf("set reminder: %v", got)
	}
	state, err := a.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mapped alarmsState
	if err := json.Unmarshal([]byte(state.Json), &mapped); err != nil {
		t.Fatal(err)
	}
	if len(mapped.Alarms) != 1 || len(mapped.Reminders) != 1 {
		t.Fatalf("wrong state: %s", state.Json)
	}
	if got := handle("cancel_alarm", `{"sessionId":"s","id":"a1"}`); got.Code != "ok" {
		t.Fatalf("cancel alarm: %v", got)
	}
	if got := handle("cancel_reminder", `{"all":true}`); got.Code != "ok" {
		t.Fatalf("cancel reminder: %v", got)
	}
	if len(f.state.Alarms) != 2 || f.state.Alarms[0].ID != "manual" || f.state.Alarms[1].Owner != "another.app" {
		t.Fatalf("foreign alarms changed: %+v", f.state.Alarms)
	}
	if got := handle("set_alarm", `{"sessionId":"s","id":"a1","time":"12:00","soundId":"bell"}`); got.Code != "unsupported" {
		t.Fatalf("unsupported sound: %v", got)
	}
}

func TestManagedSnoozeAndRing(t *testing.T) {
	m := managedEntry{Kind: "reminder", ID: "r1", Label: "Tea", At: time.Now().Add(-time.Minute).UnixMilli()}
	key, err := m.key()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeClock{state: clockSnapshot{Timezone: "UTC", Alarms: []clockAlarm{{Owner: cadenceOwner, ManagedID: key, Ringing: true, AlertID: "alert"}}, Alerts: []clockAlert{{ID: "alert", Kind: "ALERT_KIND_ALARM"}}}}
	a := &Alarms{client: f}
	got := a.Handle(context.Background(), &cadencev2.CapabilityCommand{Name: "snooze", Json: `{"minutes":5}`})
	if got.Code != "ok" {
		t.Fatalf("snooze: %v", got)
	}
	var found bool
	for _, alarm := range f.state.Alarms {
		if m, ok := decodeManaged(alarm); ok && m.Kind == "snooze" && m.TargetKind == "reminder" && m.ID == "r1" {
			found = true
		}
	}
	if !found {
		t.Fatal("no snoozed occurrence")
	}
}

func TestRecurringCalendarAndUnicodeLabel(t *testing.T) {
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC) // Monday
	m := managedEntry{Kind: "reminder", ID: "weekly", Clock: "09:00", Days: []string{"mon"}, Label: strings.Repeat("\U0001f4a1", 80)}
	occ, err := entryOccurrences(m, now, time.UTC)
	if err != nil || len(occ) != 1 {
		t.Fatalf("first occurrence: %v %v", occ, err)
	}
	f := &fakeClock{state: clockSnapshot{Timezone: "UTC", Alarms: []clockAlarm{{Owner: cadenceOwner, ManagedID: occ[0].ID, Next: clockNumber(occ[0].At), Label: m.Label}}}}
	a := &Alarms{client: f}
	state, err := a.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var mapped alarmsState
	if err := json.Unmarshal([]byte(state.Json), &mapped); err != nil {
		t.Fatal(err)
	}
	if len(mapped.Reminders) != 1 || mapped.Reminders[0]["label"] != m.Label {
		t.Fatalf("label lost: %s", state.Json)
	}
	if err := a.replaceManaged(context.Background(), managedOccurrences(f.state)); err != nil {
		t.Fatal(err)
	}
	rule := f.requests[len(f.requests)-1].(map[string]any)["alarms"].([]managedOccurrence)[0]
	if rule.At != 0 || rule.Days != 2 || rule.Seconds != 9*3600 || rule.Label != m.Label {
		t.Fatalf("weekly calendar lost on replacement: %+v", rule)
	}
}

func TestClockJSONNumbers(t *testing.T) {
	var s clockSnapshot
	if err := json.Unmarshal([]byte(`{"timers":[{"durationMs":"1000","startedUnixMs":123}]}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.Timers[0].Duration != 1000 || s.Timers[0].Started != 123 {
		t.Fatal(s)
	}
}

func TestClockFailure(t *testing.T) {
	a := &Alarms{client: &fakeClock{fail: "GetState"}}
	if _, err := a.State(context.Background()); err == nil {
		t.Fatal("expected failure")
	}
	result := a.Handle(context.Background(), &cadencev2.CapabilityCommand{Name: "set_timer", Json: `{"id":"x","seconds":1}`})
	if result.Code != "unavailable" {
		t.Fatal(result.Code)
	}
}
