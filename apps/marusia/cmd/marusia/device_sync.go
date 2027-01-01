package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"capsulad/apps/marusia/internal/vkclient"
)

const assistantRPC = "capsulad.framework.v1.AssistantService"

// settingsMu serializes publication, never the network reads. A push that
// arrives during a fetch wins even for tables without server revisions.
type stockSettings struct {
	changes                                       map[string]uint64
	generalRevision, nightRevision, lightRevision *uint64
	night                                         *nightSettings
	nightBrightness, alarmVolume                  *int
	alarms                                        []stockAlarm
}

func (s *stockSettings) changed(group string) {
	if s.changes == nil {
		s.changes = make(map[string]uint64)
	}
	s.changes[group]++
}

func (s *stockSettings) replaceAlarms(ctx context.Context, c settingsCall, alarms []stockAlarm) error {
	if err := replaceStockRings(ctx, c, alarmPrefix, alarms, s.alarmVolume); err != nil {
		return err
	}
	s.alarms = alarms
	s.changed("alarms")
	return nil
}

type generalSettings struct {
	Revision   *uint64 `json:"revision"`
	Clock      *bool   `json:"clock_enabled"`
	Brightness *int    `json:"clock_brightness"`
	Night      *int    `json:"clock_night_brightness"`
	Alarm      *int    `json:"alarm_volume"`
	Volume     *int    `json:"master_volume"`
}

type nightSettings struct {
	Revision  *uint64 `json:"revision"`
	Enabled   *bool   `json:"enabled"`
	Scheduled *bool   `json:"scheduled"`
	Start     *int    `json:"start_at"`
	Stop      *int    `json:"stop_at"`
}

func invalidLevel(p *int, min int) bool { return p != nil && (*p < min || *p > 100) }
func older(rev, prev *uint64) bool      { return rev != nil && prev != nil && *rev <= *prev }

func (s *stockSettings) profile(ctx context.Context, c settingsCall, group string, raw json.RawMessage, snapshot bool, conversation string) error {
	var g generalSettings
	next := *s
	request := map[string]any{}
	switch group {
	case "general":
		if json.Unmarshal(raw, &g) != nil || invalidLevel(g.Brightness, -1) || invalidLevel(g.Night, -1) || invalidLevel(g.Alarm, 0) || invalidLevel(g.Volume, 0) {
			return errors.New("invalid general settings")
		}
		if older(g.Revision, s.generalRevision) {
			return nil
		}
		if g.Revision != nil {
			next.generalRevision = g.Revision
		}
		// Saved local volume and daytime display preferences are not a cloud
		// backup. Only explicit commands may change them.
		if snapshot {
			g.Volume, g.Clock, g.Brightness = nil, nil, nil
		}
		if g.Volume != nil && conversation == "" {
			return errors.New("speaker control requires an active voice turn")
		}
		if g.Clock == nil && g.Brightness == nil && g.Volume == nil && g.Night == nil && g.Alarm == nil {
			return errors.New("no supported general settings")
		}
		if g.Clock != nil {
			request["clock"] = *g.Clock
		}
		if g.Brightness != nil {
			request["clockAutomatic"] = *g.Brightness == -1
			if *g.Brightness >= 0 {
				request["clockBrightness"] = float64(*g.Brightness) / 100
			}
		}
		if g.Night != nil {
			next.nightBrightness = g.Night
		}
		if g.Alarm != nil {
			next.alarmVolume = g.Alarm
		}
	case "night_mode":
		var n nightSettings
		if json.Unmarshal(raw, &n) != nil || n.Enabled == nil && n.Scheduled == nil {
			return errors.New("invalid night settings")
		}
		if older(n.Revision, s.nightRevision) {
			return nil
		}
		if n.Revision != nil {
			next.nightRevision = n.Revision
		}
		if n.Scheduled != nil && *n.Scheduled {
			if n.Start == nil || n.Stop == nil || *n.Start < 0 || *n.Stop < 0 || *n.Start >= 86400 || *n.Stop >= 86400 || *n.Start == *n.Stop {
				return errors.New("invalid night schedule")
			}
		} else if n.Enabled == nil {
			return errors.New("night mode missing enabled")
		}
		next.night = &n
	default:
		return errors.New("unknown profile")
	}
	if n := next.night; n != nil && (group == "night_mode" || g.Night != nil) {
		profile := map[string]any{}
		if n.Scheduled != nil && *n.Scheduled {
			profile["startSeconds"], profile["stopSeconds"] = *n.Start, *n.Stop
		} else {
			profile["enabled"] = *n.Enabled
		}
		if b := next.nightBrightness; b != nil && *b >= 0 {
			profile["brightness"] = float64(*b) / 100
		}
		request["clockNight"] = profile
	}
	if len(request) > 0 {
		if err := c.CallJSON(ctx, "", assistantRPC, "SetAssistantLights", request, nil, 5*time.Second); err != nil {
			return err
		}
	}
	if g.Volume != nil {
		if err := c.CallJSON(ctx, "", assistantRPC, "ControlSpeaker", map[string]any{"conversationId": conversation, "setVolume": float64(*g.Volume) / 100}, nil, 5*time.Second); err != nil {
			return err
		}
	}
	if g.Alarm != nil && len(s.alarms) > 0 && (s.alarmVolume == nil || *s.alarmVolume != *g.Alarm) {
		if err := replaceStockRings(ctx, c, alarmPrefix, s.alarms, g.Alarm); err != nil {
			return err
		}
	}
	*s = next
	s.changed(group)
	return nil
}

func (d *device) applyProfile(ctx context.Context, group string, raw json.RawMessage) error {
	c := &d.a.control
	c.settingsMu.Lock()
	defer c.settingsMu.Unlock()
	id := ""
	if d.active {
		id = d.conversationID
	}
	return c.stock.profile(ctx, d.a.client, group, raw, false, id)
}

func (d *device) refreshSettings(ctx context.Context) {
	c := &d.a.control
	for _, group := range []string{"general", "night_mode", "alarms", "alarm_music", "night_light"} {
		if ctx.Err() != nil {
			return
		}
		c.settingsMu.Lock()
		before := c.stock.changes[group]
		c.settingsMu.Unlock()
		rows, err := d.protocol.DeviceSettings(ctx, group)
		if ctx.Err() != nil {
			return
		}
		if vkclient.IsCode(err, vkclient.CodeUnauthenticated) || vkclient.IsCode(err, vkclient.CodePermissionDenied) {
			log.Print("marusia: settings access rejected")
			return
		}
		if err == nil {
			c.settingsMu.Lock()
			if c.stock.changes[group] == before && ctx.Err() == nil {
				err = d.applyCollection(ctx, group, rows)
			}
			c.settingsMu.Unlock()
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("marusia: could not refresh %s; retaining prior settings", group)
		}
	}
}

// Called under settingsMu. Only the alarm table has authoritative empty-list
// semantics. An absent optional light or ringtone is not a command to reset it.
func (d *device) applyCollection(ctx context.Context, group string, rows []json.RawMessage) error {
	s := &d.a.control.stock
	switch group {
	case "alarms":
		alarms := make([]stockAlarm, len(rows))
		for i, raw := range rows {
			var row struct {
				Enabled *bool `json:"enabled"`
			}
			if json.Unmarshal(raw, &row) != nil || row.Enabled == nil || json.Unmarshal(raw, &alarms[i]) != nil || alarms[i].ID == "" {
				return errors.New("invalid alarm snapshot")
			}
		}
		return s.replaceAlarms(ctx, d.a.client, alarms)
	case "alarm_music":
		if len(rows) == 0 {
			return nil
		}
		raw, _ := json.Marshal(map[string]any{"alarm_ringtones": rows})
		return d.a.updateAlarmRingtone(ctx, raw)
	default:
		if len(rows) == 0 {
			return nil
		}
		if len(rows) != 1 {
			return errors.New("ambiguous device profile")
		}
		if group == "night_light" {
			var row struct {
				Revision *uint64 `json:"revision"`
			}
			if json.Unmarshal(rows[0], &row) != nil || row.Revision == nil {
				return errors.New("missing light revision")
			}
			return d.nightLight(ctx, rows[0])
		}
		return s.profile(ctx, d.a.client, group, rows[0], true, "")
	}
}
