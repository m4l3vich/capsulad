package assistant

import (
	"context"
	"fmt"
	"io"
	"log"
	"testing"

	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/websocket"
)

// A touch press owns its release even when the release arrives before the
// queued turn starts. Other releases and repeated edges cannot dismiss it.
func TestHoldReleaseFollowsActivation(t *testing.T) {
	a := New(context.Background(), capsulad.Env{}, nil, log.New(io.Discard, "", 0))
	a.onActivation(&capsulad.Activation{ID: "one", Origin: capsulad.ActivationOriginTouch, HoldToTalk: true})
	item := <-a.activations
	if item.release == nil {
		t.Fatal("missing release channel")
	}
	a.onTouchRelease(&capsulad.InputReleased{ActivationID: "other"})
	select {
	case <-item.release:
		t.Fatal("unrelated release closed turn")
	default:
	}
	a.onTouchRelease(&capsulad.InputReleased{ActivationID: "one"})
	a.onTouchRelease(&capsulad.InputReleased{ActivationID: "one"})
	select {
	case <-item.release:
	default:
		t.Fatal("matching release lost")
	}

	// Non-hold summon does not allocate or wait on a release channel.
	a.onActivation(&capsulad.Activation{ID: "two", Origin: capsulad.ActivationOriginTouch})
	if summon := <-a.activations; summon.release != nil {
		t.Fatal("summon incorrectly holds input")
	}
}

func TestRejectedRemoteHeaderClosesLinkWithoutMixingAudio(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		active := &turn{ctx: context.Background(), audio: make(chan []byte, 1)}
		active.setState(turnStateThinking)
		s := &session{ctx: ctx, cancel: cancel, active: active, seenRemote: map[string]struct{}{}}
		if duplicate {
			s.seenRemote["remote"] = struct{}{}
		}
		s.acceptRemote(&protocol.Message{Type: protocol.TypeRemoteTurn, TurnID: "remote"})
		if ctx.Err() != nil {
			t.Fatalf("duplicate=%v closed before audio conflict", duplicate)
		}
		if !duplicate {
			s.dispatch(inboundFrame{op: websocket.OpText, payload: []byte(`{"type":"turn_complete","turn_id":"remote"}`)})
			if ctx.Err() != nil || s.wireAmbiguous {
				t.Fatal("completed overlapping remote turn left link ambiguous")
			}
			s.acceptRemote(&protocol.Message{Type: protocol.TypeRemoteTurn, TurnID: "next"})
		}
		s.dispatch(inboundFrame{op: websocket.OpBinary, payload: []byte{1, 2}})
		if ctx.Err() == nil || !s.wireAmbiguous {
			t.Fatalf("duplicate=%v did not close the unsafe boundary", duplicate)
		}
		select {
		case <-active.audio:
			t.Fatalf("duplicate=%v mixed untagged audio", duplicate)
		default:
		}
	}
}

func TestRemoteHistoryEvictsOldest(t *testing.T) {
	s := &session{seenRemote: make(map[string]struct{})}
	for i := range 4097 {
		if !s.rememberRemote(fmt.Sprint(i)) {
			t.Fatal("new ID rejected")
		}
	}
	if s.rememberRemote("1") {
		t.Fatal("recent duplicate accepted")
	}
	if !s.rememberRemote("0") {
		t.Fatal("oldest ID was not evicted")
	}
	if len(s.seenRemote) != 4096 {
		t.Fatalf("history size %d", len(s.seenRemote))
	}
}

func TestDismissInvalidatesClaimedPendingActivation(t *testing.T) {
	a := New(context.Background(), capsulad.Env{}, nil, log.New(io.Discard, "", 0))
	s := &session{a: a, ctx: context.Background(), turns: make(chan activationItem, 1), remoteTurns: make(chan *turn, 1)}
	s.pending = &activationItem{activation: &capsulad.Activation{ID: "pending"}}
	item, _, ok := s.nextTurn()
	if !ok {
		t.Fatal("pending activation was not claimed")
	}
	s.onDismiss(actionItem{})
	if item.dismissEpoch == s.dismissEpoch {
		t.Fatal("dismiss did not invalidate claimed activation")
	}
	s.onActivation(activationItem{activation: &capsulad.Activation{ID: "new"}})
	item, _, ok = s.nextTurn()
	if !ok || item.dismissEpoch != s.dismissEpoch {
		t.Fatal("new activation after dismiss was invalidated")
	}
}
