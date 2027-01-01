package device

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/sdk/capsulad"
)

const clockService = "capsulad.contracts.clock.v1.ClockService"
const timerPrefix = "cadence:timer:"

var cadenceID = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

type clockCaller interface {
	CallJSON(context.Context, string, string, string, any, any, time.Duration) error
	Stream(context.Context, string, string, string, time.Duration) (*capsulad.RoutedCall, error)
}

type Alarms struct {
	client clockCaller
	mu     sync.Mutex
}

func NewAlarms(client *capsulad.Client) *Alarms { return &Alarms{client: client} }

func (a *Alarms) Descriptor() *cadencev2.Descriptor {
	id := `{"type":"string","pattern":"^[a-z0-9]{1,16}$"}`
	session := `{"type":"string","minLength":1,"maxLength":63}`
	seconds := `{"type":"integer","minimum":1,"maximum":86400}`
	clock := `{"type":"string","pattern":"^([01][0-9]|2[0-3]):[0-5][0-9]$"}`
	days := `{"type":"array","items":{"enum":["mon","tue","wed","thu","fri","sat","sun"]},"minItems":1,"maxItems":7,"uniqueItems":true}`
	date := `{"type":"string","pattern":"^[0-9]{4}-[0-9]{2}-[0-9]{2}$"}`
	level := `{"type":"integer","minimum":1,"maximum":100}`
	kind := `{"enum":["alarm","timer","reminder"]}`
	options := `,"level":` + level + `,"rampSeconds":{"type":"integer","minimum":0,"maximum":1800},"rampFrom":{"enum":["current","quiet"]},"limitSeconds":{"type":"integer","minimum":60,"maximum":3600},"soundId":` + id
	instant := `{"type":"string","format":"date-time"}`
	alarmStateSchema := `{"type":"object","properties":{"id":` + id + `,"time":` + clock + `,"days":` + days + `,"date":` + date + options + `,"next":` + instant + `},"required":["id","time","level"],"additionalProperties":false}`
	reminderStateSchema := `{"type":"object","properties":{"id":` + id + `,"time":` + clock + `,"days":` + days + `,"date":` + date + `,"at":` + instant + `,"label":{"type":"string","minLength":1,"maxLength":80},"soundId":` + id + `,"level":` + level + `,"next":` + instant + `},"required":["id","label"],"additionalProperties":false}`
	timerStateSchema := `{"type":"object","properties":{"id":` + id + `,"seconds":` + seconds + `,"endsAt":` + instant + `,"next":` + instant + `},"required":["id","seconds","endsAt"],"additionalProperties":false}`
	ringSchema := `{"type":"object","properties":{"kind":` + kind + `,"id":` + id + `},"required":["kind","id"],"additionalProperties":false}`
	snoozeSchema := `{"type":"object","properties":{"kind":` + kind + `,"id":` + id + `,"until":` + instant + `},"required":["kind","id","until"],"additionalProperties":false}`
	lastRingSchema := `{"type":"object","properties":{"kind":` + kind + `,"id":` + id + `,"at":` + instant + `,"stoppedBy":{"enum":["button","volume","wake","word","timeout","snooze","remote"]}},"required":["kind","id","at","stoppedBy"],"additionalProperties":false}`
	return &cadencev2.Descriptor{Id: "alarms", Version: 1,
		StateSchema: `{"type":"object","properties":{"alarms":{"type":"array","maxItems":10,"items":` + alarmStateSchema + `},"timers":{"type":"array","maxItems":5,"items":` + timerStateSchema + `},"reminders":{"type":"array","maxItems":20,"items":` + reminderStateSchema + `},"ringing":{"oneOf":[{"type":"null"},` + ringSchema + `]},"snoozed":{"type":"array","maxItems":35,"items":` + snoozeSchema + `},"lastRing":{"oneOf":[{"type":"null"},` + lastRingSchema + `]}}, "required":["alarms","timers","ringing"],"additionalProperties":false}`,
		Commands: map[string]string{
			"set_alarm":       `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"time":` + clock + `,"days":` + days + `,"date":` + date + options + `},"required":["sessionId","id","time"],"not":{"required":["days","date"]},"additionalProperties":false}`,
			"cancel_alarm":    `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"time":` + clock + `,"all":{"const":true}},"required":["sessionId"],"oneOf":[{"required":["id"]},{"required":["time"]},{"required":["all"]}],"additionalProperties":false}`,
			"set_timer":       `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"seconds":` + seconds + `},"required":["id","seconds"],"additionalProperties":false}`,
			"cancel_timer":    `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"seconds":` + seconds + `,"all":{"const":true}},"not":{"anyOf":[{"required":["id","seconds"]},{"required":["id","all"]},{"required":["seconds","all"]}]},"additionalProperties":false}`,
			"snooze":          `{"type":"object","properties":{"sessionId":` + session + `,"kind":` + kind + `,"id":` + id + `,"minutes":{"type":"integer","minimum":1,"maximum":60}},"additionalProperties":false}`,
			"stop_ring":       `{"type":"object","properties":{"sessionId":` + session + `,"kind":` + kind + `,"id":` + id + `},"additionalProperties":false}`,
			"set_reminder":    `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"time":` + clock + `,"days":` + days + `,"date":` + date + `,"inSeconds":{"type":"integer","minimum":1,"maximum":604800},"label":{"type":"string","minLength":1,"maxLength":80},"soundId":` + id + `,"level":` + level + `},"required":["id","label"],"oneOf":[{"required":["time"],"not":{"required":["days","date"]}},{"required":["inSeconds"],"not":{"anyOf":[{"required":["time"]},{"required":["days"]},{"required":["date"]}]}}],"additionalProperties":false}`,
			"cancel_reminder": `{"type":"object","properties":{"sessionId":` + session + `,"id":` + id + `,"all":{"const":true}},"oneOf":[{"required":["id"]},{"required":["all"]}],"additionalProperties":false}`,
		},
	}
}

type clockNumber uint64

func (n *clockNumber) UnmarshalJSON(b []byte) error {
	var s string
	if len(b) > 0 && b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
	} else {
		s = string(b)
	}
	v, err := strconv.ParseUint(s, 10, 64)
	*n = clockNumber(v)
	return err
}

type clockTimer struct {
	ID       string      `json:"timerId"`
	Label    string      `json:"label"`
	Duration clockNumber `json:"durationMs"`
	Started  clockNumber `json:"startedUnixMs"`
	Finished clockNumber `json:"finishedUnixMs"`
	Status   string      `json:"status"`
}

type clockAlert struct {
	ID     string `json:"alertId"`
	Source string `json:"sourceId"`
	Kind   string `json:"kind"`
}

type clockAlarm struct {
	ID        string      `json:"alarmId"`
	Owner     string      `json:"ownerAppId"`
	ManagedID string      `json:"managedAlarmId"`
	Next      clockNumber `json:"nextTriggerUnixMs"`
	Ringing   bool        `json:"ringing"`
	AlertID   string      `json:"alertId"`
	Label     string      `json:"label"`
	Gain      float64     `json:"gain"`
	Music     string      `json:"musicQuery"`
}

type clockSnapshot struct {
	Timezone string       `json:"timezone"`
	Timers   []clockTimer `json:"timers"`
	Alarms   []clockAlarm `json:"alarms"`
	Alerts   []clockAlert `json:"activeAlerts"`
}

type timerState struct {
	ID      string `json:"id"`
	Seconds uint64 `json:"seconds"`
	EndsAt  string `json:"endsAt"`
	Next    string `json:"next"`
}

type ringState struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type alarmsState struct {
	Alarms    []map[string]any `json:"alarms"`
	Timers    []timerState     `json:"timers"`
	Reminders []map[string]any `json:"reminders"`
	Ringing   *ringState       `json:"ringing"`
	Snoozed   []map[string]any `json:"snoozed"`
	LastRing  any              `json:"lastRing"`
}

func timerID(t clockTimer) string {
	if len(t.Label) <= len(timerPrefix) || t.Label[:len(timerPrefix)] != timerPrefix {
		return ""
	}
	id := t.Label[len(timerPrefix):]
	if !cadenceID.MatchString(id) {
		return ""
	}
	return id
}

func timerView(t clockTimer) timerState {
	end := uint64(t.Started) + uint64(t.Duration)
	if t.Finished != 0 {
		end = uint64(t.Finished)
	}
	s := time.UnixMilli(int64(end)).UTC().Format(time.RFC3339)
	return timerState{ID: timerID(t), Seconds: uint64(t.Duration) / 1000, EndsAt: s, Next: s}
}

func (a *Alarms) call(ctx context.Context, method string, req, out any) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("clock unavailable")
	}
	return a.client.CallJSON(ctx, "capsulad.clock", clockService, method, req, out, 5*time.Second)
}

func (a *Alarms) snapshot(ctx context.Context) (clockSnapshot, error) {
	var s clockSnapshot
	err := a.call(ctx, "GetState", nil, &s)
	return s, err
}

func (a *Alarms) State(ctx context.Context) (*cadencev2.StateDelta, error) {
	s, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return mapClockState(s)
}

func mapClockState(s clockSnapshot) (*cadencev2.StateDelta, error) {
	state := alarmsState{Alarms: []map[string]any{}, Timers: []timerState{}, Reminders: []map[string]any{}, Snoozed: []map[string]any{}}
	for _, entry := range managedEntries(s) {
		view := entry.view()
		switch entry.Kind {
		case "alarm":
			state.Alarms = append(state.Alarms, view)
		case "reminder":
			state.Reminders = append(state.Reminders, view)
		case "snooze":
			state.Snoozed = append(state.Snoozed, view)
		}
	}
	if target, _, _, _ := activeManagedRing(s); target != nil {
		state.Ringing = target
	}
	for _, t := range s.Timers {
		if timerID(t) != "" && t.Status == "TIMER_STATUS_RUNNING" {
			state.Timers = append(state.Timers, timerView(t))
		}
	}
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return &cadencev2.StateDelta{Capability: "alarms", Json: string(b)}, nil
}

// The clock sounds its first active alert; later queued alerts must not be
// reported or dismissed as though they were currently ringing.
func activeManagedRing(s clockSnapshot) (*ringState, string, int, string) {
	if len(s.Alerts) == 0 {
		return nil, "", 0, ""
	}
	alert := s.Alerts[0]
	for _, alarm := range s.Alarms {
		m, ok := decodeManaged(alarm)
		if !ok || !alarm.Ringing || alarm.AlertID != alert.ID {
			continue
		}
		kind := m.Kind
		if kind == "snooze" {
			kind = m.TargetKind
		}
		return &ringState{Kind: kind, ID: m.ID}, alert.ID, m.Level, alarm.Label
	}
	if alert.Kind == "ALERT_KIND_TIMER" {
		for _, timer := range s.Timers {
			if id := timerID(timer); id != "" && alert.Source == timer.ID {
				return &ringState{Kind: "timer", ID: id}, alert.ID, 0, ""
			}
		}
	}
	return nil, "", 0, ""
}

func (a *Alarms) Watch(ctx context.Context, callback func(*cadencev2.StateDelta)) error {
	if a == nil || a.client == nil {
		return fmt.Errorf("clock unavailable")
	}
	stream, err := a.client.Stream(ctx, "capsulad.clock", clockService, "WatchState", 0)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := stream.SendJSON(map[string]any{}); err != nil {
		return err
	}
	if err := stream.HalfClose(); err != nil {
		return err
	}
	var previous string
	for {
		var snapshot clockSnapshot
		if err := stream.RecvJSON(&snapshot); err != nil {
			return err
		}
		state, err := mapClockState(snapshot)
		if err != nil {
			return err
		}
		if state.Json != previous {
			previous = state.Json
			callback(state)
		}
	}
}

type timerArgs struct {
	SessionID string `json:"sessionId"`
	ID        string `json:"id"`
	Seconds   int    `json:"seconds"`
	All       bool   `json:"all"`
	Kind      string `json:"kind"`
}

func decodeArgs(raw string, allowed map[string]bool) (timerArgs, map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	var args timerArgs
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return args, nil, fmt.Errorf("invalid")
	}
	for key, value := range fields {
		if !allowed[key] || string(value) == "null" {
			return args, nil, fmt.Errorf("invalid")
		}
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return args, nil, err
	}
	if _, ok := fields["sessionId"]; ok && (args.SessionID == "" || len(args.SessionID) > 63) {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["id"]; ok && !cadenceID.MatchString(args.ID) {
		return args, nil, fmt.Errorf("invalid")
	}
	return args, fields, nil
}

func (a *Alarms) Handle(ctx context.Context, cmd *cadencev2.CapabilityCommand) *cadencev2.CommandResult {
	if cmd == nil {
		return &cadencev2.CommandResult{Code: "invalid"}
	}
	if cmd.Name != "set_timer" && cmd.Name != "cancel_timer" {
		return a.handleManaged(ctx, cmd)
	}
	result := &cadencev2.CommandResult{RequestId: cmd.RequestId}
	fail := func(code string) *cadencev2.CommandResult { result.Code = code; return result }
	allowed := map[string]bool{"sessionId": true, "id": true}
	switch cmd.Name {
	case "set_timer":
		allowed["seconds"] = true
	case "cancel_timer":
		allowed["seconds"] = true
		allowed["all"] = true
	case "stop_ring":
		allowed["kind"] = true
	default:
		return fail("unsupported")
	}
	args, fields, err := decodeArgs(cmd.Json, allowed)
	if err != nil {
		return fail("invalid")
	}
	_, hasID := fields["id"]
	_, hasSeconds := fields["seconds"]
	_, hasAll := fields["all"]
	if hasSeconds && (args.Seconds < 1 || args.Seconds > 86400) || hasAll && !args.All {
		return fail("invalid")
	}
	if cmd.Name == "set_timer" && (!hasID || !hasSeconds) {
		return fail("invalid")
	}
	if cmd.Name == "cancel_timer" && boolCount(hasID, hasSeconds, hasAll) > 1 {
		return fail("invalid")
	}
	if cmd.Name == "stop_ring" && args.Kind != "" && args.Kind != "timer" && args.Kind != "alarm" && args.Kind != "reminder" {
		return fail("invalid")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.snapshot(ctx)
	if err != nil {
		return fail("unavailable")
	}
	if cmd.Name == "stop_ring" {
		for _, alert := range s.Alerts {
			for _, t := range s.Timers {
				id := timerID(t)
				if id == "" || alert.Source != t.ID || alert.Kind != "ALERT_KIND_TIMER" || args.Kind != "" && args.Kind != "timer" || hasID && args.ID != id {
					continue
				}
				if err := a.call(ctx, "DismissAlert", map[string]any{"alertId": alert.ID}, nil); err != nil {
					return fail("unavailable")
				}
				b, _ := json.Marshal(map[string]any{"stopped": ringState{Kind: "timer", ID: id}})
				result.Code = "ok"
				result.Json = string(b)
				return result
			}
		}
		return fail("not_found")
	}
	owned := make([]clockTimer, 0)
	for _, t := range s.Timers {
		if timerID(t) != "" && t.Status == "TIMER_STATUS_RUNNING" {
			owned = append(owned, t)
		}
	}
	sort.SliceStable(owned, func(i, j int) bool {
		return uint64(owned[i].Started)+uint64(owned[i].Duration) < uint64(owned[j].Started)+uint64(owned[j].Duration)
	})
	if cmd.Name == "set_timer" {
		var previous *clockTimer
		for i := range owned {
			if timerID(owned[i]) == args.ID {
				previous = &owned[i]
				break
			}
		}
		if len(owned) >= 5 && previous == nil {
			return fail("full")
		}
		var t clockTimer
		if err := a.call(ctx, "StartTimer", map[string]any{"durationMs": uint64(args.Seconds) * 1000, "label": timerPrefix + args.ID}, &t); err != nil {
			return fail("unavailable")
		}
		oldOccurrences := managedOccurrences(s)
		remaining := make([]managedOccurrence, 0, len(oldOccurrences))
		for _, occurrence := range oldOccurrences {
			m, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: occurrence.ID})
			if ok && m.Kind == "snooze" && m.TargetKind == "timer" && m.ID == args.ID {
				continue
			}
			remaining = append(remaining, occurrence)
		}
		removedSnooze := len(remaining) != len(oldOccurrences)
		if removedSnooze && a.replaceManaged(ctx, remaining) != nil {
			_ = a.call(ctx, "CancelTimer", map[string]any{"timerId": t.ID}, nil)
			return fail("unavailable")
		}
		if previous != nil {
			if err := a.call(ctx, "CancelTimer", map[string]any{"timerId": previous.ID}, nil); err != nil {
				_ = a.call(ctx, "CancelTimer", map[string]any{"timerId": t.ID}, nil)
				if removedSnooze {
					_ = a.replaceManaged(ctx, oldOccurrences)
				}
				return fail("unavailable")
			}
		}
		b, _ := json.Marshal(map[string]any{"timer": timerView(t)})
		result.Code = "ok"
		result.Json = string(b)
		return result
	}
	cancelled := []string{}
	for _, t := range owned {
		id := timerID(t)
		if hasID && id != args.ID || hasSeconds && uint64(t.Duration) != uint64(args.Seconds)*1000 {
			continue
		}
		if err := a.call(ctx, "CancelTimer", map[string]any{"timerId": t.ID}, nil); err != nil {
			return fail("unavailable")
		}
		cancelled = append(cancelled, id)
		if !hasAll {
			break
		}
	}
	if hasID || hasAll {
		out := make([]managedOccurrence, 0)
		removed := false
		for _, occurrence := range managedOccurrences(s) {
			m, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: occurrence.ID})
			if ok && m.Kind == "snooze" && m.TargetKind == "timer" && (hasAll || m.ID == args.ID) {
				removed = true
				found := false
				for _, id := range cancelled {
					if id == m.ID {
						found = true
						break
					}
				}
				if !found {
					cancelled = append(cancelled, m.ID)
				}
				continue
			}
			out = append(out, occurrence)
		}
		if removed && a.replaceManaged(ctx, out) != nil {
			return fail("unavailable")
		}
	}
	if len(cancelled) == 0 {
		return fail("not_found")
	}
	b, _ := json.Marshal(map[string]any{"cancelled": cancelled})
	result.Code = "ok"
	result.Json = string(b)
	return result
}

func boolCount(values ...bool) int {
	n := 0
	for _, v := range values {
		if v {
			n++
		}
	}
	return n
}

const cadenceOwner = "org.capsulad.cadence"
const managedPrefix = "cadence1."

// The clock persists this metadata as the owner-scoped occurrence ID. Keeping
// it with each occurrence makes the calendar recoverable after either restart.
type managedEntry struct {
	Kind       string   `json:"k"`
	ID         string   `json:"i"`
	Clock      string   `json:"t,omitempty"`
	Days       []string `json:"d,omitempty"`
	Date       string   `json:"date,omitempty"`
	At         int64    `json:"a,omitempty"`
	Label      string   `json:"-"`
	Level      int      `json:"v,omitempty"`
	TargetKind string   `json:"target,omitempty"`
	Next       int64    `json:"-"`
}

type managedOccurrence struct {
	ID      string  `json:"alarmId"`
	At      uint64  `json:"triggerUnixMs"`
	Days    uint32  `json:"weekdayMask,omitempty"`
	Seconds int     `json:"localTimeSeconds,omitempty"`
	Label   string  `json:"label,omitempty"`
	Music   string  `json:"musicQuery,omitempty"`
	Gain    float64 `json:"gain,omitempty"`
}

func (m managedEntry) key() (string, error) {
	m.Next = 0
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	key := managedPrefix + base64.RawURLEncoding.EncodeToString(b)
	if len(key) > 320 {
		return "", fmt.Errorf("managed alarm metadata too large")
	}
	return key, nil
}

func decodeManaged(a clockAlarm) (managedEntry, bool) {
	var m managedEntry
	if a.Owner != cadenceOwner || !strings.HasPrefix(a.ManagedID, managedPrefix) {
		return m, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(a.ManagedID, managedPrefix))
	if err != nil || json.Unmarshal(raw, &m) != nil || !cadenceID.MatchString(m.ID) {
		return m, false
	}
	switch m.Kind {
	case "alarm", "reminder", "snooze":
	default:
		return m, false
	}
	m.Next = int64(a.Next)
	if m.Kind == "reminder" {
		m.Label = a.Label
	}
	return m, true
}

func managedEntries(s clockSnapshot) []managedEntry {
	out := make([]managedEntry, 0)
	index := make(map[string]int)
	for _, alarm := range s.Alarms {
		m, ok := decodeManaged(alarm)
		if !ok {
			continue
		}
		key := m.Kind + ":" + m.ID
		if m.Kind == "snooze" {
			key += ":" + m.TargetKind
		}
		if i, ok := index[key]; ok {
			if m.Next != 0 && (out[i].Next == 0 || m.Next < out[i].Next) {
				out[i].Next = m.Next
			}
			continue
		}
		index[key] = len(out)
		out = append(out, m)
	}
	return out
}

func (m managedEntry) view() map[string]any {
	if m.Kind == "snooze" {
		return map[string]any{"kind": m.TargetKind, "id": m.ID, "until": time.UnixMilli(m.At).UTC().Format(time.RFC3339)}
	}
	v := map[string]any{"id": m.ID}
	if m.Clock != "" {
		v["time"] = m.Clock
	}
	if len(m.Days) != 0 {
		v["days"] = m.Days
	}
	if m.Date != "" {
		v["date"] = m.Date
	}
	if m.Kind == "alarm" {
		v["level"] = m.Level
	} else {
		v["label"] = m.Label
		if m.At != 0 {
			v["at"] = time.UnixMilli(m.At).UTC().Format(time.RFC3339)
		}
		if m.Level != 0 {
			v["level"] = m.Level
		}
	}
	if m.Next != 0 {
		v["next"] = time.UnixMilli(m.Next).UTC().Format(time.RFC3339)
	}
	return v
}

func managedOccurrences(s clockSnapshot) []managedOccurrence {
	out := make([]managedOccurrence, 0)
	for _, a := range s.Alarms {
		if a.Owner != cadenceOwner || a.Ringing || a.Next == 0 {
			continue
		}
		out = append(out, managedOccurrence{ID: a.ManagedID, At: uint64(a.Next), Label: a.Label, Gain: a.Gain, Music: a.Music})
	}
	return out
}

func (a *Alarms) replaceManaged(ctx context.Context, occurrences []managedOccurrence) error {
	if occurrences == nil {
		occurrences = []managedOccurrence{}
	}
	// Clock owns the calendar even when the link or the app is down. Rebuild
	// the local rule from the persisted ID on every replacement; the next
	// trigger shown by ListAlarms is not an absolute first-time override.
	for i := range occurrences {
		o := &occurrences[i]
		m, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: o.ID})
		if !ok || len(m.Days) == 0 {
			continue
		}
		t, err := time.Parse("15:04", m.Clock)
		if err != nil {
			return err
		}
		o.At = 0
		o.Seconds = t.Hour()*3600 + t.Minute()*60
		for day, name := range weekdayNames {
			for _, d := range m.Days {
				if d == name {
					o.Days |= 1 << day
					break
				}
			}
		}
	}
	return a.call(ctx, "ReplaceManagedAlarms", map[string]any{"alarms": occurrences}, nil)
}

var weekdayNames = [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

func entryOccurrences(m managedEntry, now time.Time, loc *time.Location) ([]managedOccurrence, error) {
	key, err := m.key()
	if err != nil {
		return nil, err
	}
	makeOccurrence := func(at time.Time) managedOccurrence {
		label := m.Label
		if label == "" {
			label = "Alarm"
		}
		gain := float64(m.Level) / 100
		return managedOccurrence{ID: key, At: uint64(at.UnixMilli()), Label: label, Gain: gain}
	}
	if m.At != 0 {
		at := time.UnixMilli(m.At)
		if !at.After(now) || at.After(now.Add(29*24*time.Hour)) {
			return nil, fmt.Errorf("time outside clock horizon")
		}
		return []managedOccurrence{makeOccurrence(at)}, nil
	}
	parsed, err := time.Parse("15:04", m.Clock)
	if err != nil {
		return nil, err
	}
	local := now.In(loc)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	horizon := now.Add(29 * 24 * time.Hour)
	for day := start; !day.After(horizon.In(loc)); day = day.AddDate(0, 0, 1) {
		if m.Date != "" && day.Format("2006-01-02") != m.Date {
			continue
		}
		if len(m.Days) > 0 {
			matched := false
			for _, name := range m.Days {
				if name == weekdayNames[day.Weekday()] {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		at := time.Date(day.Year(), day.Month(), day.Day(), parsed.Hour(), parsed.Minute(), 0, 0, loc)
		// A nonexistent local wall time must not silently move to another time.
		if at.Hour() != parsed.Hour() || at.Minute() != parsed.Minute() || !at.After(now) || at.After(horizon) {
			continue
		}
		return []managedOccurrence{makeOccurrence(at)}, nil
	}
	return nil, fmt.Errorf("no future occurrence in clock horizon")
}

type managedArgs struct {
	SessionID    string   `json:"sessionId"`
	ID           string   `json:"id"`
	Time         string   `json:"time"`
	Days         []string `json:"days"`
	Date         string   `json:"date"`
	InSeconds    int      `json:"inSeconds"`
	Label        string   `json:"label"`
	Level        *int     `json:"level"`
	SoundID      string   `json:"soundId"`
	RampSeconds  *int     `json:"rampSeconds"`
	RampFrom     string   `json:"rampFrom"`
	LimitSeconds *int     `json:"limitSeconds"`
	All          bool     `json:"all"`
	Kind         string   `json:"kind"`
	Minutes      int      `json:"minutes"`
}

func parseManagedArgs(raw string, keys ...string) (managedArgs, map[string]json.RawMessage, error) {
	var args managedArgs
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return args, nil, fmt.Errorf("invalid")
	}
	allowed := map[string]bool{"sessionId": true}
	for _, k := range keys {
		allowed[k] = true
	}
	for k, v := range fields {
		if !allowed[k] || string(v) == "null" {
			return args, nil, fmt.Errorf("invalid")
		}
	}
	if json.Unmarshal([]byte(raw), &args) != nil {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["sessionId"]; ok && (args.SessionID == "" || len(args.SessionID) > 63) {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["id"]; ok && !cadenceID.MatchString(args.ID) {
		return args, nil, fmt.Errorf("invalid")
	}
	if args.Level != nil && (*args.Level < 1 || *args.Level > 100) {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["all"]; ok && !args.All {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["kind"]; ok && args.Kind != "alarm" && args.Kind != "timer" && args.Kind != "reminder" {
		return args, nil, fmt.Errorf("invalid")
	}
	if _, ok := fields["minutes"]; ok && (args.Minutes < 1 || args.Minutes > 60) {
		return args, nil, fmt.Errorf("invalid")
	}
	return args, fields, nil
}

func validCalendar(args managedArgs, fields map[string]json.RawMessage) bool {
	if _, ok := fields["time"]; ok {
		t, err := time.Parse("15:04", args.Time)
		if err != nil || t.Format("15:04") != args.Time {
			return false
		}
	}
	if _, ok := fields["date"]; ok {
		t, err := time.Parse("2006-01-02", args.Date)
		if err != nil || t.Format("2006-01-02") != args.Date {
			return false
		}
	}
	if _, ok := fields["days"]; ok {
		if len(args.Days) < 1 || len(args.Days) > 7 {
			return false
		}
		seen := map[string]bool{}
		for _, day := range args.Days {
			found := false
			for _, d := range weekdayNames {
				if day == d {
					found = true
					break
				}
			}
			if !found || seen[day] {
				return false
			}
			seen[day] = true
		}
	}
	_, days := fields["days"]
	_, date := fields["date"]
	return !days || !date
}

func (a *Alarms) handleManaged(ctx context.Context, cmd *cadencev2.CapabilityCommand) *cadencev2.CommandResult {
	result := &cadencev2.CommandResult{RequestId: cmd.RequestId}
	fail := func(code string) *cadencev2.CommandResult { result.Code = code; return result }
	success := func(value any) *cadencev2.CommandResult {
		b, _ := json.Marshal(value)
		result.Code = "ok"
		result.Json = string(b)
		return result
	}
	var keys []string
	switch cmd.Name {
	case "set_alarm":
		keys = []string{"id", "time", "days", "date", "level", "soundId", "rampSeconds", "rampFrom", "limitSeconds"}
	case "set_reminder":
		keys = []string{"id", "time", "days", "date", "inSeconds", "label", "soundId", "level"}
	case "cancel_alarm":
		keys = []string{"id", "time", "all"}
	case "cancel_reminder":
		keys = []string{"id", "all"}
	case "snooze":
		keys = []string{"kind", "id", "minutes"}
	case "stop_ring":
		keys = []string{"kind", "id"}
	default:
		return fail("unsupported")
	}
	args, fields, err := parseManagedArgs(cmd.Json, keys...)
	if err != nil || !validCalendar(args, fields) {
		return fail("invalid")
	}
	_, hasID := fields["id"]
	_, hasTime := fields["time"]
	_, hasAll := fields["all"]
	_, hasIn := fields["inSeconds"]
	_, hasDays := fields["days"]
	_, hasDate := fields["date"]
	switch cmd.Name {
	case "set_alarm":
		if !hasID || !hasTime || args.SessionID == "" {
			return fail("invalid")
		}
	case "set_reminder":
		if !hasID || args.Label == "" || len([]rune(args.Label)) > 80 || hasTime == hasIn || hasIn && (hasDays || hasDate) || hasIn && (args.InSeconds < 1 || args.InSeconds > 604800) {
			return fail("invalid")
		}
	case "cancel_alarm":
		if args.SessionID == "" || boolCount(hasID, hasTime, hasAll) != 1 {
			return fail("invalid")
		}
	case "cancel_reminder":
		if boolCount(hasID, hasAll) != 1 {
			return fail("invalid")
		}
	}
	if _, ok := fields["soundId"]; ok && !cadenceID.MatchString(args.SoundID) {
		return fail("invalid")
	}
	if args.SoundID != "" || args.RampFrom != "" || args.RampSeconds != nil || args.LimitSeconds != nil {
		return fail("unsupported")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := a.snapshot(ctx)
	if err != nil {
		return fail("unavailable")
	}
	now := time.Now()
	if cmd.Name == "stop_ring" || cmd.Name == "snooze" {
		targetPtr, alertID, snoozeLevel, snoozeLabel := activeManagedRing(s)
		if targetPtr == nil || args.Kind != "" && args.Kind != targetPtr.Kind || hasID && args.ID != targetPtr.ID {
			return fail("not_found")
		}
		target := *targetPtr
		if snoozeLabel == "" {
			snoozeLabel = "Snooze"
		}
		if cmd.Name == "snooze" {
			minutes := args.Minutes
			if minutes == 0 {
				minutes = 10
			}
			m := managedEntry{Kind: "snooze", ID: target.ID, TargetKind: target.Kind, At: now.Add(time.Duration(minutes) * time.Minute).UnixMilli(), Label: snoozeLabel, Level: snoozeLevel}
			occ, err := entryOccurrences(m, now, time.UTC)
			if err != nil {
				return fail("unavailable")
			}
			previous := managedOccurrences(s)
			out := make([]managedOccurrence, 0, len(previous)+1)
			for _, old := range previous {
				existing, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: old.ID})
				if ok && existing.Kind == "snooze" && existing.TargetKind == target.Kind && existing.ID == target.ID {
					continue
				}
				out = append(out, old)
			}
			if err := a.replaceManaged(ctx, append(out, occ...)); err != nil {
				return fail("unavailable")
			}
			if err := a.call(ctx, "DismissAlert", map[string]any{"alertId": alertID}, nil); err != nil {
				_ = a.replaceManaged(ctx, previous)
				return fail("unavailable")
			}
			return success(map[string]any{"snoozed": m.view()})
		}
		if err := a.call(ctx, "DismissAlert", map[string]any{"alertId": alertID}, nil); err != nil {
			return fail("unavailable")
		}
		return success(map[string]any{"stopped": target})
	}
	existing := managedEntries(s)
	kind := "alarm"
	if strings.Contains(cmd.Name, "reminder") {
		kind = "reminder"
	}
	if cmd.Name == "cancel_alarm" || cmd.Name == "cancel_reminder" {
		cancelled := []string{}
		selected := map[string]bool{}
		for _, m := range existing {
			if m.Kind != kind {
				continue
			}
			if hasID && m.ID != args.ID || hasTime && m.Clock != args.Time {
				continue
			}
			selected[m.ID] = true
			cancelled = append(cancelled, m.ID)
		}
		if len(cancelled) == 0 {
			return fail("not_found")
		}
		out := make([]managedOccurrence, 0)
		for _, o := range managedOccurrences(s) {
			m, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: o.ID})
			if ok && selected[m.ID] && (m.Kind == kind || m.Kind == "snooze" && m.TargetKind == kind) {
				continue
			}
			out = append(out, o)
		}
		if err := a.replaceManaged(ctx, out); err != nil {
			return fail("unavailable")
		}
		return success(map[string]any{"cancelled": cancelled})
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return fail("unavailable")
	}
	m := managedEntry{Kind: kind, ID: args.ID, Clock: args.Time, Days: args.Days, Date: args.Date, Label: args.Label}
	if kind == "alarm" {
		m.Level = 50
	}
	if args.Level != nil {
		m.Level = *args.Level
	}
	if hasIn {
		m.At = now.Add(time.Duration(args.InSeconds) * time.Second).UnixMilli()
	}
	occurrences, err := entryOccurrences(m, now, loc)
	if err != nil {
		return fail("invalid")
	}
	if m.Date == "" && len(m.Days) == 0 && m.At == 0 {
		m.Date = time.UnixMilli(int64(occurrences[0].At)).In(loc).Format("2006-01-02")
		occurrences, err = entryOccurrences(m, now, loc)
		if err != nil {
			return fail("invalid")
		}
	}
	m.Next = int64(occurrences[0].At)
	replaced := false
	count := 0
	for _, old := range existing {
		if old.Kind == kind {
			count++
			if old.ID == m.ID {
				replaced = true
			}
		}
	}
	limit := 10
	if kind == "reminder" {
		limit = 20
	}
	if !replaced && count >= limit {
		return fail("full")
	}
	out := make([]managedOccurrence, 0)
	for _, o := range managedOccurrences(s) {
		old, ok := decodeManaged(clockAlarm{Owner: cadenceOwner, ManagedID: o.ID})
		if ok && old.Kind == kind && old.ID == m.ID {
			continue
		}
		out = append(out, o)
	}
	out = append(out, occurrences...)
	if len(out) > 256 {
		return fail("full")
	}
	if err := a.replaceManaged(ctx, out); err != nil {
		return fail("unavailable")
	}
	if kind == "alarm" {
		return success(map[string]any{"alarm": m.view(), "replaced": replaced})
	}
	return success(map[string]any{"reminder": m.view()})
}
