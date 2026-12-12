package turn

import (
	"io"
	"log"
	"testing"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
)

// Terminal events (StreamEnd and link-down) must wait for room in a full
// controller queue instead of being dropped with playback and ducking open.
func TestTerminalEventsWaitForQueueRoom(t *testing.T) {
	cases := []struct {
		name   string
		send   func(*Controller)
		verify func(linkEvent) bool
	}{
		{
			name: "stream-end",
			send: func(c *Controller) {
				c.Message(1, &cadencev2.Envelope{Body: &cadencev2.Envelope_StreamEnd{
					StreamEnd: &cadencev2.StreamEnd{StreamId: "an1"},
				}})
			},
			verify: func(ev linkEvent) bool { return ev.env.GetStreamEnd() != nil },
		},
		{
			name:   "link-down",
			send:   func(c *Controller) { c.LinkChanged(false, 1) },
			verify: func(ev linkEvent) bool { return ev.env == nil && !ev.up && ev.gen == 1 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New(Deps{Log: log.New(io.Discard, "", 0)})
			for i := 0; i < cap(c.events); i++ {
				c.events <- linkEvent{}
			}
			done := make(chan struct{})
			go func() {
				tc.send(c)
				close(done)
			}()
			select {
			case <-done:
				t.Fatal("terminal event was accepted into a full queue")
			case <-time.After(50 * time.Millisecond):
			}
			<-c.events
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("terminal event did not enter after room appeared")
			}
			found := false
			for {
				select {
				case ev := <-c.events:
					if tc.verify(ev) {
						found = true
					}
					continue
				default:
				}
				break
			}
			if !found {
				t.Fatal("terminal event was not enqueued")
			}
		})
	}
}
