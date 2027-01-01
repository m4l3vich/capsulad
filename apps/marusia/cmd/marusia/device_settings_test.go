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

func TestStockAlarmTable(t *testing.T) {
	f := &settingsTestCall{}
	err := replaceStockRings(context.Background(), f, alarmPrefix, []stockAlarm{{ID: "off"}, {ID: "once", Enabled: true, First: 100}, {ID: "weekly", Enabled: true, Weekdays: []int{0, 6}, Seconds: 3600}})
	if err != nil {
		t.Fatal(err)
	}
	rings := f.requests[0]["alarms"].([]managedRing)
	if len(rings) != 2 || rings[0].At != 100000 || rings[1].Days != 65 || rings[1].Seconds != 3600 || rings[1].ID != "alarm:weekly" {
		t.Fatalf("alarm schedule: %v", rings)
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
