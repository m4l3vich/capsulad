package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"capsulad/apps/marusia/internal/vkclient"
)

const (
	alarmPrefix    = "alarm:"
	reminderPrefix = "reminder:"
)

// Stock first_time is an absolute Unix second. alarm_time and regular_time
// are seconds from local midnight, indexed by tm_wday (Sunday = 0).
type stockAlarm struct {
	ID       string `json:"id"`
	Enabled  bool   `json:"enabled"`
	First    int64  `json:"first_time"`
	Seconds  int64  `json:"alarm_time"`
	Weekdays []int  `json:"weekdays"`
}

type managedRing struct {
	ID      string  `json:"alarmId"`
	At      int64   `json:"triggerUnixMs,string"`
	Days    uint32  `json:"weekdayMask,omitempty"`
	Seconds int64   `json:"localTimeSeconds,omitempty"`
	Label   string  `json:"label"`
	Music   string  `json:"musicQuery,omitempty"`
	Gain    float64 `json:"gain,omitempty"`
	Silent  bool    `json:"silent,omitempty"`
}

func replaceStockRings(ctx context.Context, c settingsCall, prefix string, items []stockAlarm, volume *int) error {
	rings := make([]managedRing, 0, len(items))
	for _, a := range items {
		if !a.Enabled {
			continue
		}
		if a.ID == "" || a.First < 0 || a.First > math.MaxInt64/1000 {
			return errors.New("invalid alarm id or timestamp")
		}
		r := managedRing{ID: prefix + a.ID, At: a.First * 1000, Label: "Marusia alarm", Music: "marusia:alarm"}
		if prefix == reminderPrefix {
			r.Label = "Marusia reminder"
			r.Music = ""
		} else if volume != nil {
			r.Gain = float64(*volume) / 100
			r.Silent = *volume == 0
		}
		for _, day := range a.Weekdays {
			if day < 0 || day > 6 {
				return errors.New("invalid alarm weekday")
			}
			r.Days |= 1 << day
		}
		if r.Days != 0 {
			if a.Seconds < 0 || a.Seconds >= 86400 {
				return errors.New("invalid local alarm time")
			}
			r.Seconds = a.Seconds
		} else if a.First == 0 {
			return errors.New("missing one-shot timestamp")
		}
		rings = append(rings, r)
	}
	return clockSettingsCall(ctx, c, "ReplaceManagedAlarms", map[string]any{"idPrefix": prefix, "alarms": rings}, nil)
}

func (d *device) alarmCommand(ctx context.Context, cmd vkclient.Command) error {
	d.a.control.settingsMu.Lock()
	defer d.a.control.settingsMu.Unlock()
	c := d.a.client
	switch cmd.TypeURL {
	case "alarms_settings_v1":
		var table struct {
			Alarms []stockAlarm `json:"alarms"`
		}
		if json.Unmarshal(cmd.Payload, &table) != nil || table.Alarms == nil {
			return errors.New("invalid alarm table")
		}
		return d.a.control.stock.replaceAlarms(ctx, c, table.Alarms)
	case "reminder", "reminder_cancel":
		// Both commands invalidate the server snapshot; neither contains an item.
		list, err := d.protocol.Reminders(ctx)
		if err != nil {
			return err
		}
		alarms := make([]stockAlarm, 0, len(list))
		for _, item := range list {
			a := stockAlarm{ID: item.ID, Enabled: true, First: item.Timestamp, Weekdays: item.Weekdays}
			if item.RegularTime != nil {
				a.Seconds = *item.RegularTime
			}
			alarms = append(alarms, a)
		}
		return replaceStockRings(ctx, c, reminderPrefix, alarms, nil)
	case "reminder_stop_ringing":
		var out struct {
			Alarms []struct{ OwnerAppID, ManagedAlarmID, AlertID string }
		}
		if err := clockSettingsCall(ctx, c, "ListAlarms", struct{}{}, &out); err != nil {
			return err
		}
		for _, a := range out.Alarms {
			if a.OwnerAppID == "org.capsulad.marusia" && strings.HasPrefix(a.ManagedAlarmID, reminderPrefix) && a.AlertID != "" {
				if err := clockSettingsCall(ctx, c, "DismissAlert", map[string]string{"alertId": a.AlertID}, nil); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported alarm setting %q", cmd.TypeURL)
	}
}
