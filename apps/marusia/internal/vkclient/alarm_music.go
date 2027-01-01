package vkclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
)

func (c *Client) ResolveAlarmMusic(ctx context.Context, id string, capabilities []byte) (string, error) {
	if id == "" {
		return "", errors.New("vkclient: empty alarm ringtone id")
	}
	session := c.Session()
	if !session.Present() {
		return "", errors.New("vkclient: no alarm session")
	}
	endpoint := *c.base
	endpoint.Path = "/phrase/create/event"
	query := url.Values{"event": {"get_alarm_media_url"}, "safe_mode": {"0"}, "device_id": {c.cfg.DeviceID}, "capabilities_hex": {CapabilitiesHex(capabilities)}}
	if session.SessionID != "" {
		query.Set("session_id", session.SessionID)
	}
	if c.cfg.ClientVersion != "" {
		query.Set("device_ver", c.cfg.ClientVersion)
	}
	if c.cfg.Latitude != "" && c.cfg.Longitude != "" {
		query.Set("lat", c.cfg.Latitude)
		query.Set("lon", c.cfg.Longitude)
	}
	endpoint.RawQuery = query.Encode()
	body, err := json.Marshal(map[string]any{"client_data": map[string]string{"id": id}})
	if err != nil {
		return "", errors.New("vkclient: cannot encode alarm request")
	}
	response, err := c.transport.Do(ctx, HTTPRequest{Method: "POST", URL: endpoint.String(), Body: body, NoRedirects: true, Header: map[string]string{"Accept": "application/json", "Content-Type": "application/json", "Authorization": bearer(session.SessionSecret)}}, phraseResultTimeout)
	if err != nil {
		return "", errors.New("vkclient: alarm request failed")
	}
	if response.StatusCode == 401 {
		return "", &StatusError{Op: "alarm", Code: CodeUnauthenticated}
	}
	if response.StatusCode == 403 {
		return "", &StatusError{Op: "alarm", Code: CodePermissionDenied}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("vkclient: alarm request returned HTTP %d", response.StatusCode)
	}
	if len(response.Body) > phraseResultMaxBody {
		return "", errors.New("vkclient: alarm response is too large")
	}
	var decoded struct {
		Result struct {
			PhraseResult struct {
				Commands []struct {
					Type string `json:"type"`
					URL  string `json:"url"`
				} `json:"commands"`
			} `json:"phrase_result"`
		} `json:"result"`
	}
	if json.Unmarshal(response.Body, &decoded) != nil {
		return "", errors.New("vkclient: invalid alarm response")
	}
	for _, command := range decoded.Result.PhraseResult.Commands {
		if command.Type == "alarm_media_url" && command.URL != "" {
			return command.URL, nil
		}
	}
	return "", errors.New("vkclient: alarm response has no media URL")
}
