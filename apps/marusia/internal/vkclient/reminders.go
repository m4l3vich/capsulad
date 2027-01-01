package vkclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
)

// Reminder describes one unread, unfinished stock reminder. Timestamp is a
// Unix timestamp in seconds; recurring reminders also carry weekdays (Sunday
// is zero) and a regular time in seconds after local midnight.
type Reminder struct {
	ID          string
	Timestamp   int64
	Weekdays    []int
	RegularTime *int64
}

// Reminders retrieves account reminders through the authenticated SDK client.
func (c *Client) Reminders(ctx context.Context) ([]Reminder, error) {
	session := c.Session()
	endpoint := *c.base
	endpoint.Path = "/account/settings/v1/reminders"
	query := url.Values{"device_id": {c.cfg.DeviceID}}
	if c.cfg.ClientVersion != "" {
		query.Set("device_ver", c.cfg.ClientVersion)
	}
	if session.SessionID != "" {
		query.Set("session_id", session.SessionID)
	}
	endpoint.RawQuery = query.Encode()
	response, err := c.transport.Do(ctx, HTTPRequest{
		Method: "GET", URL: endpoint.String(), NoRedirects: true,
		Header: map[string]string{"Accept": "application/json", "Content-Type": "application/json", "Authorization": bearer(session.SessionSecret)},
	}, phraseResultTimeout)
	if err != nil {
		return nil, errors.New("vkclient: reminders request failed")
	}
	if response.StatusCode == 401 {
		return nil, &StatusError{Op: "reminders", Code: CodeUnauthenticated}
	}
	if response.StatusCode == 403 {
		return nil, &StatusError{Op: "reminders", Code: CodePermissionDenied}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("vkclient: reminders request returned HTTP %d", response.StatusCode)
	}
	if len(response.Body) > phraseResultMaxBody {
		return nil, errors.New("vkclient: reminders response is too large")
	}
	var envelope struct {
		Result []struct {
			ID          string   `json:"id"`
			Timestamp   *float64 `json:"timestamp"`
			IsDone      bool     `json:"is_done"`
			IsRead      bool     `json:"is_read"`
			Weekdays    []int    `json:"weekdays"`
			RegularTime *int64   `json:"regular_time"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body, &envelope); err != nil || envelope.Result == nil {
		return nil, errors.New("vkclient: invalid reminders response")
	}
	reminders := make([]Reminder, 0, len(envelope.Result))
	for _, item := range envelope.Result {
		if item.IsDone || item.IsRead {
			continue
		}
		weekdays := make([]int, 0, len(item.Weekdays))
		for _, day := range item.Weekdays {
			if day >= 0 && day <= 6 {
				weekdays = append(weekdays, day)
			}
		}
		if len(weekdays) != 0 && item.RegularTime == nil {
			continue
		}
		if item.Timestamp == nil && len(weekdays) == 0 {
			continue
		}
		var timestamp int64
		if item.Timestamp != nil {
			timestamp = int64(*item.Timestamp)
		}
		reminders = append(reminders, Reminder{ID: item.ID, Timestamp: timestamp, Weekdays: weekdays, RegularTime: item.RegularTime})
	}
	return reminders, nil
}
