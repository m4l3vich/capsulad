package vkclient

import (
	"context"
	"net/url"
	"testing"
)

func TestRemindersStockResponse(t *testing.T) {
	transport := &controlTestTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte(`{"result":[{"id":"one","timestamp":1700000000,"is_done":false,"is_read":false},{"id":"repeat","timestamp":1700000020,"weekdays":[0,3,6],"regular_time":3600},{"id":"read","timestamp":1700000030,"is_read":true},{"id":"done","timestamp":1700000040,"is_done":true},{"id":"invalid-repeat","weekdays":[1]}]}`)}}
	client, err := New(Config{BaseURL: "https://example.test", DeviceID: "device", Session: Session{SessionID: "session", SessionSecret: "secret"}, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	reminders, err := client.Reminders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(reminders) != 2 || reminders[0].ID != "one" || reminders[0].Timestamp != 1700000000 || reminders[1].ID != "repeat" || len(reminders[1].Weekdays) != 3 || reminders[1].RegularTime == nil || *reminders[1].RegularTime != 3600 {
		t.Fatalf("unexpected reminders: %+v", reminders)
	}
	req := transport.request
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if req.Method != "GET" || !req.NoRedirects || u.Path != "/account/settings/v1/reminders" || q.Get("device_id") != "device" || q.Get("session_id") != "session" || q.Get("device_ver") != defaultClientVersion || req.Header["Authorization"] != "Bearer secret" {
		t.Fatal("incorrect request")
	}
}

func TestRemindersRejectsMalformedResponse(t *testing.T) {
	transport := &controlTestTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte(`{"result":{}}`)}}
	client, err := New(Config{BaseURL: "https://example.test", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Reminders(context.Background()); err == nil {
		t.Fatal("accepted malformed reminders")
	}
}
