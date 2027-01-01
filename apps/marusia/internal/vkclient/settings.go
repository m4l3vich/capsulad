package vkclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// DeviceSettings reads one device-owned collection, never following redirects
// with credentials. A missing result is not an authoritative empty collection.
func (c *Client) DeviceSettings(ctx context.Context, group string) ([]json.RawMessage, error) {
	switch group {
	case "general", "night_mode", "alarms", "alarm_music", "night_light":
	default:
		return nil, errors.New("unsupported settings group")
	}
	s := c.Session()
	id := c.cfg.DeviceID
	if !s.Present() || s.SessionID == "" || id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return nil, errors.New("missing or invalid device session")
	}
	u := *c.base
	u.Path = "/device/settings/v1/" + id + "/" + group
	u.RawQuery = url.Values{"session_id": {s.SessionID}, "device_id": {id}, "device_ver": {c.cfg.ClientVersion}}.Encode()
	r, err := c.transport.Do(ctx, HTTPRequest{Method: "GET", URL: u.String(), NoRedirects: true, Header: map[string]string{"Accept": "application/json", "Authorization": bearer(s.SessionSecret)}}, phraseResultTimeout)
	if err != nil {
		return nil, errors.New("device settings request failed")
	}
	switch r.StatusCode {
	case 401:
		return nil, &StatusError{Op: "settings", Code: CodeUnauthenticated}
	case 403:
		return nil, &StatusError{Op: "settings", Code: CodePermissionDenied}
	case 200:
	default:
		return nil, fmt.Errorf("device settings HTTP %d", r.StatusCode)
	}
	var envelope struct {
		Result []json.RawMessage `json:"result"`
		Error  json.RawMessage   `json:"error"`
	}
	if len(r.Body) > phraseResultMaxBody || json.Unmarshal(r.Body, &envelope) != nil || envelope.Result == nil || len(envelope.Result) > 256 || len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return nil, errors.New("invalid device settings response")
	}
	for _, row := range envelope.Result {
		if len(row) == 0 || row[0] != '{' {
			return nil, errors.New("invalid device settings entry")
		}
	}
	return envelope.Result, nil
}
