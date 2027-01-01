package device

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"capsulad/sdk/capsulad"
)

const mediaURLPlayerID = "url"

type mediaPlayers struct {
	Players []*mediaPlayer `json:"players"`
}

type mediaPlayerRemoved struct {
	PlayerID string `json:"playerId"`
}

type mediaPlayerEvent struct {
	Snapshot *mediaPlayers       `json:"snapshot,omitempty"`
	Updated  *mediaPlayer        `json:"updated,omitempty"`
	Removed  *mediaPlayerRemoved `json:"removed,omitempty"`
}

type mediaPlayerCommandResult struct {
	Accepted bool   `json:"accepted"`
	Detail   string `json:"detail,omitempty"`
}

func (b *Bridge) ServeMedia() {
	b.client.Handle(mediaService, "ListPlayers", func(_ context.Context, call *capsulad.ServerCall) {
		players := make([]*mediaPlayer, 0, 1)
		if status := b.urlStatus(); status != nil {
			players = append(players, status)
		}
		if err := call.SendJSON(mediaPlayers{Players: players}); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})

	b.client.Handle(mediaService, "WatchPlayers", func(_ context.Context, call *capsulad.ServerCall) {
		updates, unsubscribe := b.subscribeURL()
		defer unsubscribe()
		status := b.urlStatus()
		players := make([]*mediaPlayer, 0, 1)
		if status != nil {
			players = append(players, status)
		}
		if err := call.SendJSON(mediaPlayerEvent{Snapshot: &mediaPlayers{Players: players}}); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		lastActive := status != nil
		var lastRevision uint64
		if status != nil {
			lastRevision = status.Revision
		}
		for {
			select {
			case <-call.Context().Done():
				_ = call.End(0, "")
				return
			case _, ok := <-updates:
				if !ok {
					_ = call.End(0, "")
					return
				}
				status := b.urlStatus()
				if status == nil {
					if lastActive {
						if err := call.SendJSON(mediaPlayerEvent{Removed: &mediaPlayerRemoved{PlayerID: mediaURLPlayerID}}); err != nil {
							_ = call.End(13, err.Error())
							return
						}
					}
					lastActive = false
					lastRevision = 0
					continue
				}
				if !lastActive || status.Revision != lastRevision {
					if err := call.SendJSON(mediaPlayerEvent{Updated: status}); err != nil {
						_ = call.End(13, err.Error())
						return
					}
					lastActive = true
					lastRevision = status.Revision
				}
			}
		}
	})

	b.client.Handle(mediaService, "GetStatus", func(_ context.Context, call *capsulad.ServerCall) {
		var request struct {
			PlayerID string `json:"playerId"`
		}
		if err := call.RecvJSON(&request); err != nil {
			_ = call.End(3, err.Error())
			return
		}
		if request.PlayerID != mediaURLPlayerID {
			_ = call.End(5, "unknown player")
			return
		}
		status := b.urlStatus()
		if status == nil {
			_ = call.End(5, "unknown player")
			return
		}
		if err := call.SendJSON(status); err != nil {
			_ = call.End(13, err.Error())
			return
		}
		_ = call.End(0, "")
	})

	commands := []struct {
		method string
		action string
	}{
		{"Play", "resume"},
		{"Pause", "pause"},
		{"Stop", "stop"},
		{"SkipNext", ""},
		{"SkipPrevious", ""},
		{"Seek", ""},
	}
	for _, entry := range commands {
		b.client.Handle(mediaService, entry.method, func(_ context.Context, call *capsulad.ServerCall) {
			var request struct {
				PlayerID   string          `json:"playerId"`
				PositionMS json.RawMessage `json:"positionMs"`
			}
			if err := call.RecvJSON(&request); err != nil {
				_ = call.End(3, err.Error())
				return
			}
			if request.PlayerID != mediaURLPlayerID {
				_ = call.End(5, "unknown player")
				return
			}
			accepted := false
			detail := "unsupported action"
			if entry.method == "Seek" {
				position, err := parsePositionMS(request.PositionMS)
				if err != nil {
					_ = call.End(3, err.Error())
					return
				}
				accepted, detail = b.urlSeek(position)
			} else if entry.action != "" {
				accepted = b.urlControl(entry.action)
				if accepted {
					detail = ""
				} else {
					detail = "action unavailable"
				}
			}
			if err := call.SendJSON(mediaPlayerCommandResult{Accepted: accepted, Detail: detail}); err != nil {
				_ = call.End(13, err.Error())
				return
			}
			_ = call.End(0, "")
		})
	}
}

func parsePositionMS(raw json.RawMessage) (uint64, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return 0, errors.New("missing seek position")
	}
	if strings.HasPrefix(text, `"`) {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return 0, errors.New("invalid seek position")
		}
		text = value
	}
	position, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, errors.New("invalid seek position")
	}
	return position, nil
}
