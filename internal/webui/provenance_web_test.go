package webui

import (
	"testing"
	"time"

	webv1 "capsulad/gen/go/capsulad/web/v1"
	"capsulad/internal/uichanges"
)

// TestApplicationWatcherReservesRevisionBeforeRead forces an invalidation
// rebuild to block inside its read while a newer snapshot completes. The
// watcher's event must carry the revision reserved before its read, so a
// stale full view cannot overwrite the newer snapshot in the browser.
func TestApplicationWatcherReservesRevisionBeforeRead(t *testing.T) {
	env := newTestEnv(t)
	conn, _, _ := connectSession(t, env)
	conn.send(&webv1.ClientFrame{RequestId: 70, Body: &webv1.ClientFrame_Subscribe{
		Subscribe: &webv1.Subscribe{Topic: webv1.Topic_TOPIC_APPLICATION, AppId: "org.example.idle"},
	}})
	if snap := conn.waitSnapshot(t, 70); snap.GetApplication() == nil {
		t.Fatalf("initial snapshot = %+v", snap)
	}

	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	env.back.mu.Lock()
	env.back.appsGate = gate
	env.back.appsEntered = entered
	env.back.mu.Unlock()
	env.srv.Changes.Publish(uichanges.Apps)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher rebuild never started")
	}

	// The rebuild is holding its reserved revision and blocked in the read.
	// A snapshot requested now reserves a newer revision and completes.
	conn.send(&webv1.ClientFrame{RequestId: 71, Body: &webv1.ClientFrame_SnapshotRequest{
		SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_APPLICATION, AppId: "org.example.idle"},
	}})
	newer := conn.waitSnapshot(t, 71)
	close(gate)

	deadline := time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("stale rebuild event was never delivered")
		}
		frame := conn.read()
		event := frame.GetEvent()
		if event == nil || event.GetTopic() != webv1.Topic_TOPIC_APPLICATION || event.GetApplication() == nil {
			continue
		}
		if event.GetRevision() >= newer.GetRevision() {
			t.Fatalf("stale rebuild revision %d is not older than snapshot revision %d",
				event.GetRevision(), newer.GetRevision())
		}
		return
	}
}
