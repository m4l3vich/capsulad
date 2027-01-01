package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"capsulad/apps/marusia/internal/settings"
	"capsulad/apps/marusia/internal/vkclient"
)

const marusiaClockService = "capsulad.contracts.clock.v1.ClockService"
const marusiaTimerPrefix = "marusia:timer:"

type settingsCall interface {
	CallJSON(context.Context, string, string, string, any, any, time.Duration) error
}

type stockTimer struct {
	ID        int64  `json:"timer_id"`
	Name      string `json:"name"`
	Timestamp *int64 `json:"timestamp"`
	Delta     *int64 `json:"timestamp_delta"`
	Cancel    *bool  `json:"cancel"`
}

type settingsTimer struct {
	ID     string `json:"timerId"`
	Label  string `json:"label"`
	Status string `json:"status"`
}

type settingsAlert struct {
	ID     string `json:"alertId"`
	Source string `json:"sourceId"`
}

type settingsClockState struct {
	Timers []settingsTimer `json:"timers"`
	Alerts []settingsAlert `json:"activeAlerts"`
}

type desiredStockTimer struct {
	id       int64
	deadline int64
	name     string
}

func stockTimerLabel(t desiredStockTimer) string {
	return fmt.Sprintf("%s%d:%d:%s", marusiaTimerPrefix, t.id, t.deadline, base64.RawURLEncoding.EncodeToString([]byte(t.name)))
}

func parseStockTimerLabel(label string) (desiredStockTimer, bool) {
	var t desiredStockTimer
	if !strings.HasPrefix(label, marusiaTimerPrefix) {
		return t, false
	}
	parts := strings.SplitN(strings.TrimPrefix(label, marusiaTimerPrefix), ":", 3)
	if len(parts) != 3 {
		return t, false
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id < 0 || strconv.FormatInt(id, 10) != parts[0] {
		return t, false
	}
	deadline, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || deadline <= 0 || strconv.FormatInt(deadline, 10) != parts[1] {
		return t, false
	}
	name, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return t, false
	}
	t = desiredStockTimer{id: id, deadline: deadline, name: string(name)}
	return t, stockTimerLabel(t) == label
}

func clockSettingsCall(ctx context.Context, c settingsCall, method string, req, out any) error {
	return c.CallJSON(ctx, "capsulad.clock", marusiaClockService, method, req, out, 5*time.Second)
}

func reconcileStockTimers(ctx context.Context, c settingsCall, raw []stockTimer, replace bool, now time.Time) error {
	var state settingsClockState
	if err := clockSettingsCall(ctx, c, "GetState", struct{}{}, &state); err != nil {
		return err
	}
	desired := make(map[int64]desiredStockTimer, len(raw))
	cancel := make(map[int64]bool)
	for _, item := range raw {
		if item.ID < 0 || item.ID > 4294967295 {
			return errors.New("invalid stock timer id")
		}
		if _, ok := desired[item.ID]; ok || cancel[item.ID] {
			return errors.New("duplicate stock timer id")
		}
		if !replace && item.Cancel != nil && *item.Cancel {
			cancel[item.ID] = true
			continue
		}
		var deadline int64
		if replace {
			if item.Timestamp == nil || item.Delta == nil {
				return errors.New("timer table requires timestamp and timestamp_delta")
			}
			deadline = *item.Timestamp
		} else if item.Delta != nil {
			if *item.Delta <= 0 || *item.Delta > 2592000 {
				return errors.New("invalid timer duration")
			}
			deadline = now.Unix() + *item.Delta
		} else if item.Timestamp != nil {
			deadline = *item.Timestamp
		} else {
			return errors.New("timer requires timestamp or timestamp_delta")
		}
		if deadline <= 0 || deadline > now.Unix()+2592000 {
			return errors.New("invalid timer deadline")
		}
		desired[item.ID] = desiredStockTimer{id: item.ID, deadline: deadline, name: item.Name}
	}
	owned := make(map[int64][]settingsTimer)
	for _, t := range state.Timers {
		if s, ok := parseStockTimerLabel(t.Label); ok {
			owned[s.id] = append(owned[s.id], t)
		}
	}
	for id, target := range desired {
		if target.deadline <= now.Unix() {
			found := false
			for _, t := range owned[id] {
				if existing, ok := parseStockTimerLabel(t.Label); ok && existing.deadline == target.deadline {
					found = true
					break
				}
			}
			if !found {
				return errors.New("stock timer deadline has already passed")
			}
		}
	}
	for id, timers := range owned {
		target, wanted := desired[id]
		if !replace && !wanted && !cancel[id] {
			continue
		}
		kept := false
		for _, t := range timers {
			existing, _ := parseStockTimerLabel(t.Label)
			if wanted && !kept && existing.deadline == target.deadline {
				kept = true
				continue
			}
			switch t.Status {
			case "TIMER_STATUS_RUNNING":
				if err := clockSettingsCall(ctx, c, "CancelTimer", map[string]any{"timerId": t.ID}, nil); err != nil {
					return err
				}
			case "TIMER_STATUS_COMPLETED":
				found := false
				for _, alert := range state.Alerts {
					if alert.Source == t.ID && alert.ID != "" {
						found = true
						if err := clockSettingsCall(ctx, c, "DismissAlert", map[string]any{"alertId": alert.ID}, nil); err != nil {
							return err
						}
					}
				}
				if !found {
					return errors.New("completed stock timer has no dismissible alert")
				}
			default:
				return fmt.Errorf("cannot remove stock timer in state %q", t.Status)
			}
		}
		if kept {
			delete(desired, id)
		}
	}
	for _, target := range desired {
		duration := time.Unix(target.deadline, 0).Sub(now).Milliseconds()
		if duration <= 0 {
			return errors.New("stock timer deadline has already passed")
		}
		if err := clockSettingsCall(ctx, c, "StartTimer", map[string]any{"durationMs": duration, "label": stockTimerLabel(target)}, nil); err != nil {
			return err
		}
	}
	return nil
}

func stockBluetooth(ctx context.Context, client settingsCall, active bool, conversation string, payload []byte) error {
	if !active || conversation == "" {
		return errors.New("Bluetooth requires an active voice turn")
	}
	var command struct {
		On *bool `json:"turn_on"`
	}
	if json.Unmarshal(payload, &command) != nil || command.On == nil {
		return errors.New("bluetooth_pair requires boolean turn_on")
	}
	action := "SPEAKER_BLUETOOTH_OFF"
	if *command.On {
		action = "SPEAKER_BLUETOOTH_PAIR"
	}
	return client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "ControlSpeaker",
		map[string]any{"conversationId": conversation, "bluetooth": action}, nil, 10*time.Second)
}

func (a *app) alarmRingtone() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.values.AlarmRingtone
}

// Stock resolves the first entry's id, not music_id. Keep the opaque ID
// separate from connection settings so changing it cannot restart /connect.
func (a *app) updateAlarmRingtone(ctx context.Context, payload []byte) error {
	var table struct {
		Ringtones []struct {
			ID string `json:"id"`
		} `json:"alarm_ringtones"`
	}
	if json.Unmarshal(payload, &table) != nil || strings.TrimSpace(string(payload)) == "null" {
		return errors.New("invalid alarm music settings")
	}
	var id string
	if len(table.Ringtones) > 0 {
		id = table.Ringtones[0].ID
		if strings.TrimSpace(id) == "" || len(id) > 256 {
			return errors.New("invalid alarm ringtone ID")
		}
	}
	a.control.settingsMu.Lock()
	defer a.control.settingsMu.Unlock()
	a.mu.Lock()
	current, revision := a.values.AlarmRingtone, a.revision
	a.mu.Unlock()
	if id == current {
		return nil
	}
	value, _ := json.Marshal(id)
	for attempt := 0; ; attempt++ {
		if revision == 0 || a.env.AppID == "" {
			return errors.New("alarm settings not initialized")
		}
		err := a.putTextSetting(ctx, settings.KeyAlarmRingtone, strconv.FormatUint(revision, 10), value)
		if err == nil || attempt != 0 || !staleRevision(err) {
			return err
		}
		revision, err = a.settingsRevision(ctx)
		if err != nil {
			return err
		}
	}
}

func (d *device) settingsCommand(ctx context.Context, cmd vkclient.Command) error {
	if d == nil || d.a == nil || d.a.client == nil {
		return errors.New("device settings unavailable")
	}
	switch cmd.TypeURL {
	case "bluetooth_pair":
		return stockBluetooth(ctx, d.a.client, d.active, d.conversationID, cmd.Payload)
	case "timer", "set_timers_table":
		var entries []stockTimer
		if cmd.TypeURL == "timer" {
			var t stockTimer
			if err := json.Unmarshal(cmd.Payload, &t); err != nil {
				return fmt.Errorf("invalid timer: %w", err)
			}
			if t.Cancel == nil {
				return errors.New("timer requires cancel")
			}
			entries = []stockTimer{t}
		} else {
			var table struct {
				Table *[]stockTimer `json:"table"`
			}
			if err := json.Unmarshal(cmd.Payload, &table); err != nil {
				return fmt.Errorf("invalid timer table: %w", err)
			}
			if table.Table == nil {
				return errors.New("timer table missing")
			}
			entries = *table.Table
		}
		d.a.control.settingsMu.Lock()
		defer d.a.control.settingsMu.Unlock()
		return reconcileStockTimers(ctx, d.a.client, entries, cmd.TypeURL == "set_timers_table", time.Now())
	case "volume_control":
		if !d.active || d.conversationID == "" {
			return errors.New("speaker control requires an active voice turn")
		}
		var v struct {
			Level *int `json:"level"`
		}
		if err := json.Unmarshal(cmd.Payload, &v); err != nil || v.Level == nil || *v.Level < 0 || *v.Level > 100 {
			return errors.New("invalid volume level")
		}
		return d.a.client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "ControlSpeaker", map[string]any{"conversationId": d.conversationID, "setVolume": float64(*v.Level) / 100}, nil, 5*time.Second)
	case "general_settings_v1":
		var payload struct {
			Settings *struct {
				MasterVolume    *int  `json:"master_volume"`
				ClockEnabled    *bool `json:"clock_enabled"`
				ClockBrightness *int  `json:"clock_brightness"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(cmd.Payload, &payload); err != nil || payload.Settings == nil {
			return errors.New("invalid general settings")
		}
		s := payload.Settings
		if s.MasterVolume != nil {
			if *s.MasterVolume < 0 || *s.MasterVolume > 100 {
				return errors.New("invalid master volume")
			}
			if !d.active || d.conversationID == "" {
				return errors.New("speaker control requires an active voice turn")
			}
		}
		if s.ClockBrightness != nil && (*s.ClockBrightness < 0 || *s.ClockBrightness > 100) {
			return errors.New("invalid clock brightness")
		}
		if s.ClockEnabled == nil && s.ClockBrightness == nil && s.MasterVolume == nil {
			return errors.New("no supported general settings")
		}
		if s.ClockEnabled != nil || s.ClockBrightness != nil {
			request := make(map[string]any)
			if s.ClockEnabled != nil {
				request["clock"] = *s.ClockEnabled
			}
			if s.ClockBrightness != nil {
				request["clockBrightness"] = float64(*s.ClockBrightness) / 100
			}
			if err := d.a.client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "SetAssistantLights", request, nil, 5*time.Second); err != nil {
				return err
			}
		}
		if s.MasterVolume != nil {
			return d.a.client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "ControlSpeaker", map[string]any{"conversationId": d.conversationID, "setVolume": float64(*s.MasterVolume) / 100}, nil, 5*time.Second)
		}
		return nil
	case "night_light_settings_v1":
		var payload struct {
			Settings *struct {
				Enabled *bool  `json:"enabled"`
				Mode    string `json:"mode"`
				Color   string `json:"color"`
			} `json:"settings"`
		}
		if err := json.Unmarshal(cmd.Payload, &payload); err != nil || payload.Settings == nil || payload.Settings.Enabled == nil {
			return errors.New("invalid night light settings")
		}
		s := payload.Settings
		if *s.Enabled {
			if s.Mode != "" && s.Mode != "static" {
				return errors.New("unsupported night light mode")
			}
			if len(s.Color) != 7 || s.Color[0] != '#' {
				return errors.New("unsupported night light color")
			}
			if _, err := strconv.ParseUint(s.Color[1:], 16, 24); err != nil {
				return errors.New("unsupported night light color")
			}
			snapshot := struct {
				Revision json.RawMessage `json:"revision"`
			}{Revision: json.RawMessage(`"0"`)}
			if err := d.a.client.CallJSON(ctx, "capsulad.ring", "capsulad.contracts.ring.v1.RingService", "GetSettings", struct{}{}, &snapshot, 5*time.Second); err != nil {
				return err
			}
			request := map[string]any{
				"expectedRevision": snapshot.Revision,
				"values":           map[string]any{"effect": "static", "palette": s.Color},
				"updateFields":     []string{"effect", "palette"},
			}
			if err := d.a.client.CallJSON(ctx, "capsulad.ring", "capsulad.contracts.ring.v1.RingService", "UpdateSettings", request, nil, 5*time.Second); err != nil {
				return err
			}
		}
		_, err := d.a.client.SetAssistantLights(ctx, s.Enabled, nil)
		return err
	case "alarm_music_settings_v1":
		return d.a.updateAlarmRingtone(ctx, cmd.Payload)
	case "alarms_settings_v1", "reminder", "reminder_cancel", "reminder_stop_ringing":
		return d.alarmCommand(ctx, cmd)
	default:
		return fmt.Errorf("unsupported stock settings command %q", cmd.TypeURL)
	}
}
