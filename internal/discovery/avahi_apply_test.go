package discovery

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAvahi models the public Avahi Server methods an apply uses. stateSeq
// drives the bounded REGISTERING wait; raceTo models a different writer
// reaching the requested name between the pre-read and SetHostName.
type fakeAvahi struct {
	mu       sync.Mutex
	state    int32
	stateSeq []int32
	hostname string
	fqdn     string
	stateErr error
	fqdnErr  error
	setErr   error
	raceTo   string
	// postSetStates models the REGISTERING/probing states a successful
	// SetHostName can produce before the name is advertised.
	postSetStates []int32
	setCalls      []string
	stateReads    int
}

func newFakeAvahi(state int32, hostname, fqdn string) *fakeAvahi {
	return &fakeAvahi{state: state, hostname: hostname, fqdn: fqdn}
}

func (f *fakeAvahi) getState(context.Context) (int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateReads++
	if f.stateErr != nil {
		return 0, f.stateErr
	}
	if len(f.stateSeq) > 0 {
		state := f.stateSeq[0]
		if len(f.stateSeq) > 1 {
			f.stateSeq = f.stateSeq[1:]
		}
		return state, nil
	}
	return f.state, nil
}

func (f *fakeAvahi) getHostName(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostname, nil
}

func (f *fakeAvahi) getHostNameFqdn(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fqdn, f.fqdnErr
}

func (f *fakeAvahi) setHostName(_ context.Context, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCalls = append(f.setCalls, label)
	if f.setErr != nil {
		if f.raceTo != "" {
			f.hostname = f.raceTo
			f.fqdn = f.raceTo + ".local"
		}
		return f.setErr
	}
	f.hostname = label
	f.fqdn = label + ".local"
	if len(f.postSetStates) > 0 {
		f.stateSeq = append([]int32(nil), f.postSetStates...)
	}
	return nil
}

func (f *fakeAvahi) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.setCalls...)
}

func (f *fakeAvahi) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateReads
}

func (f *fakeAvahi) resetHostname(hostname string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostname = hostname
	f.fqdn = hostname + ".local"
}

func (f *fakeAvahi) setCurrent(hostname string, state int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostname = hostname
	f.fqdn = hostname + ".local"
	f.state = state
}

// avahiRedundantReply is Avahi's answer to SetHostName for the name it already
// owns. The message is the one observed on the device; the name is wrapped so
// classification uses the D-Bus name, never the message text.
func avahiRedundantReply() error {
	return avahiDMSError{
		name: "org.freedesktop.Avahi.InvalidOperationError",
		err:  errors.New("The requested operation is invalid because redundant."),
	}
}

// Opening Settings reads discovery.Status. Startup applies the persisted label
// first; when Avahi already owns that label the apply must succeed without a
// SetHostName write, so the page shows the live advertisement and no warning.
// At boot the system bus may activate Avahi while it is still REGISTERING.
//
// A concurrent writer can make our SetHostName redundant: the responder then
// reports the requested label as current, which is the advertised state.
func TestApplyHostNameSuccess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*fakeAvahi)
		label     string
		wantFQDN  string
		wantWrite []string
		minReads  int
	}{
		{
			name:  "concurrent writer wins before SetHostName",
			setup: func(s *fakeAvahi) { s.setErr = avahiRedundantReply(); s.raceTo = "capsula" },
			label: "capsula", wantFQDN: "capsula.local", wantWrite: []string{"capsula"},
		},
		{
			name: "waits for RUNNING before skipping write",
			setup: func(s *fakeAvahi) {
				s.state = avahiServerRegistering
				s.hostname, s.fqdn = "capsula", "capsula.local"
				s.stateSeq = []int32{avahiServerRegistering, stateRunning}
			},
			label: "capsula", wantFQDN: "capsula.local", minReads: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeAvahi(stateRunning, "capsula-old", "capsula-old.local")
			tc.setup(srv)
			got, err := applyHostName(context.Background(), srv, tc.label)
			if err != nil {
				t.Fatalf("applyHostName: %v", err)
			}
			if got != tc.wantFQDN {
				t.Fatalf("advertised name = %q, want %q", got, tc.wantFQDN)
			}
			if writes := srv.writes(); len(writes) != len(tc.wantWrite) || (len(writes) == 1 && writes[0] != tc.wantWrite[0]) {
				t.Fatalf("writes = %v, want %v", writes, tc.wantWrite)
			}
			if tc.minReads > 0 && srv.reads() < tc.minReads {
				t.Fatalf("state reads = %d, want >= %d", srv.reads(), tc.minReads)
			}
		})
	}
}

func TestApplyHostNameErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		shortWait  bool
		setup      func(*fakeAvahi)
		label      string
		wantIs     error
		wantSubstr []string
		noSubstr   string
		wantWrites int
	}{
		{
			name:       "redundant reply with stale name",
			setup:      func(s *fakeAvahi) { s.setErr = avahiRedundantReply() },
			label:      "capsula",
			wantSubstr: []string{"redundant", "capsula-old.local"},
			wantWrites: 1,
		},
		{
			name: "collision",
			setup: func(s *fakeAvahi) {
				s.hostname, s.fqdn = "capsula-2", "capsula-2.local"
				s.setErr = avahiDMSError{name: "org.freedesktop.Avahi.HostNameCollisionError", err: errors.New("Host name collision")}
			},
			label:      "capsula",
			wantSubstr: []string{"already in use", "capsula-2.local"},
			wantWrites: 1,
		},
		{
			name: "invalid label",
			setup: func(s *fakeAvahi) {
				s.hostname, s.fqdn = "capsula", "capsula.local"
				s.setErr = avahiDMSError{name: "org.freedesktop.Avahi.InvalidHostNameError", err: errors.New("Invalid host name")}
			},
			label:      "bad_name",
			wantSubstr: []string{"not accepted"},
			wantWrites: 1,
		},
		{
			name:   "missing responder is unsupported",
			setup:  func(s *fakeAvahi) { s.hostname, s.fqdn = "", ""; s.stateErr = errors.New("system bus unavailable") },
			label:  "capsula",
			wantIs: ErrUnsupported,
		},
		{
			name:       "still registering when boot wait expires",
			shortWait:  true,
			setup:      func(s *fakeAvahi) { s.state = avahiServerRegistering; s.hostname, s.fqdn = "capsula", "capsula.local" },
			label:      "capsula",
			wantSubstr: []string{"registering", "not advertised"},
		},
		{
			name:       "collision state before write",
			setup:      func(s *fakeAvahi) { s.state = 3; s.hostname, s.fqdn = "capsula", "capsula.local" },
			label:      "capsula",
			wantSubstr: []string{"in collision"},
		},
		{
			name:       "failure state before write",
			setup:      func(s *fakeAvahi) { s.state = 4; s.hostname, s.fqdn = "capsula", "capsula.local" },
			label:      "capsula",
			wantSubstr: []string{"in failure"},
		},
		{
			name: "setter error readback requires RUNNING",
			setup: func(s *fakeAvahi) {
				s.setErr = avahiRedundantReply()
				s.raceTo = "capsula"
				s.stateSeq = []int32{stateRunning, 3}
			},
			label:      "capsula",
			wantSubstr: []string{"in collision"},
			wantWrites: 1,
		},
		{
			name:       "post-setter probing timeout keeps claim honest",
			shortWait:  true,
			setup:      func(s *fakeAvahi) { s.postSetStates = []int32{avahiServerRegistering} },
			label:      "capsula",
			wantSubstr: []string{"registering"},
			wantWrites: 1,
		},
		{
			name:       "unconfirmed FQDN is not fabricated",
			setup:      func(s *fakeAvahi) { s.fqdnErr = errors.New("D-Bus read failed") },
			label:      "capsula",
			wantSubstr: []string{"unconfirmed", "D-Bus read failed"},
			noSubstr:   ".local",
			wantWrites: 1,
		},
		{
			name:       "empty FQDN is unconfirmed",
			setup:      func(s *fakeAvahi) { s.hostname, s.fqdn = "capsula", "" },
			label:      "capsula",
			wantSubstr: []string{"unconfirmed", "no advertised name"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.shortWait {
				shortRegisteringWait(t)
			}
			srv := newFakeAvahi(stateRunning, "capsula-old", "capsula-old.local")
			tc.setup(srv)
			got, err := applyHostName(context.Background(), srv, tc.label)
			if err == nil {
				t.Fatalf("expected error, got %q", got)
			}
			if got != "" {
				t.Fatalf("advertised name = %q, want none", got)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("err = %v, want errors.Is(..., %v)", err, tc.wantIs)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("err = %v, want substring %q", err, sub)
				}
			}
			if tc.noSubstr != "" && strings.Contains(err.Error(), tc.noSubstr) {
				t.Fatalf("err = %v unexpectedly contains %q", err, tc.noSubstr)
			}
			if writes := srv.writes(); len(writes) != tc.wantWrites {
				t.Fatalf("writes = %v, want %d", writes, tc.wantWrites)
			}
		})
	}
}

// avahiApplyBackend routes the manager's responder writes through the same
// apply ordering the Avahi adapter uses. probes lets a test synchronize with
// the state monitor without polling the manager.
type avahiApplyBackend struct {
	srv     *fakeAvahi
	states  chan int32
	probes  chan struct{}
	initial int32
}

func newAvahiApplyBackend(srv *fakeAvahi, initial int32) *avahiApplyBackend {
	return &avahiApplyBackend{
		srv:     srv,
		states:  make(chan int32, 8),
		probes:  make(chan struct{}, 8),
		initial: initial,
	}
}

func (b *avahiApplyBackend) setHostname(ctx context.Context, label string) (string, error) {
	fqdn, err := applyHostName(ctx, b.srv, label)
	b.probes <- struct{}{}
	return fqdn, err
}

func (b *avahiApplyBackend) watch(context.Context) (<-chan int32, int32, func(), error) {
	return b.states, b.initial, func() {}, nil
}

func (b *avahiApplyBackend) waitProbe(t *testing.T) {
	t.Helper()
	select {
	case <-b.probes:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the responder apply")
	}
}

// A responder restart transitions through REGISTERING and back to RUNNING.
// Replaying the already active label on startup or restart must not produce a
// redundant write or a stored warning that a later Settings GET would display.
func TestRunningReapplyOfActiveLabelKeepsStatusClean(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newFakeAvahi(stateRunning, "capsula", "capsula.local")
	be := newAvahiApplyBackend(srv, stateRunning)
	m := newAdvertiser(nil, be, Status{Supported: true, Detail: "mDNS host name has not been applied yet"})
	if err := m.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Close()
	if err := m.Apply(ctx, "capsula"); err != nil {
		t.Fatalf("apply: %v", err)
	}
	be.waitProbe(t) // the initial apply
	if status := m.Status(); !status.Supported || status.Hostname != "capsula" || status.Advertised != "capsula.local" || status.Detail != "" {
		t.Fatalf("startup status = %+v", status)
	}

	be.states <- stateRunning // duplicate snapshot: not a transition
	be.states <- avahiServerRegistering
	be.states <- stateRunning
	be.waitProbe(t) // the restart replay

	status := m.Status()
	if status.Hostname != "capsula" || status.Advertised != "capsula.local" || status.Detail != "" {
		t.Fatalf("status after replay = %+v", status)
	}
	if writes := srv.writes(); len(writes) != 0 {
		t.Fatalf("restart replay wrote the active label: %v", writes)
	}
}

// A responder restart loses the runtime rename. The monitor must still restore
// the persisted label: functional reapplication is not traded for idempotence.
func TestResponderRestartReappliesChangedLabel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newFakeAvahi(stateRunning, "capsula", "capsula.local")
	be := newAvahiApplyBackend(srv, stateRunning)
	m := newAdvertiser(nil, be, Status{Supported: true})
	if err := m.Apply(ctx, "kitchen"); err != nil {
		t.Fatalf("apply kitchen: %v", err)
	}
	be.waitProbe(t)
	srv.resetHostname("capsula") // Avahi restarted and reloaded its own config

	if err := m.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer m.Close()
	be.waitProbe(t)

	status := m.Status()
	if status.Hostname != "kitchen" || status.Advertised != "kitchen.local" || status.Detail != "" {
		t.Fatalf("status after restart = %+v", status)
	}
	writes := srv.writes()
	if len(writes) != 2 || writes[0] != "kitchen" || writes[1] != "kitchen" {
		t.Fatalf("responder writes = %v, want the initial apply and the restart reapply", writes)
	}
}

// A failed write whose current state does not match the request stays a real
// failure at the consumer boundary: no advertised claim, and the reason is
// stored for the next Settings GET.
func TestUnverifiedRedundantWriteRemainsVisibleFailure(t *testing.T) {
	srv := newFakeAvahi(stateRunning, "capsula-old", "capsula-old.local")
	srv.setErr = avahiRedundantReply()
	be := newAvahiApplyBackend(srv, avahiServerRegistering)
	m := newAdvertiser(nil, be, Status{Supported: true})
	if err := m.Apply(context.Background(), "capsula"); err == nil {
		t.Fatal("unverified redundant write was reported as success")
	}
	status := m.Status()
	if !status.Supported || status.Hostname != "capsula" || status.Advertised != "" {
		t.Fatalf("failed apply kept an advertisement claim: %+v", status)
	}
	if !strings.Contains(status.Detail, "redundant") {
		t.Fatalf("failure detail = %q", status.Detail)
	}
}

// shortRegisteringWait keeps the boot-wait ordering testable without sleeping
// through the production timeout.
func shortRegisteringWait(t *testing.T) {
	t.Helper()
	previous := avahiRegisteringWait
	avahiRegisteringWait = 20 * time.Millisecond
	t.Cleanup(func() { avahiRegisteringWait = previous })
}

// The consumer-visible status for an unready responder has no advertisement
// claim and carries the authoritative state, with no responder write.
func TestUnreadyApplyKeepsStatusHonest(t *testing.T) {
	srv := newFakeAvahi(3, "capsula", "capsula.local")
	be := newAvahiApplyBackend(srv, avahiServerRegistering)
	m := newAdvertiser(nil, be, Status{Supported: true})
	if err := m.Apply(context.Background(), "capsula"); err == nil {
		t.Fatal("collision-state responder was reported as advertised")
	}
	status := m.Status()
	if !status.Supported || status.Hostname != "capsula" || status.Advertised != "" || !strings.Contains(status.Detail, "in collision") {
		t.Fatalf("unready status = %+v", status)
	}
	if writes := srv.writes(); len(writes) != 0 {
		t.Fatalf("unready responder received writes: %v", writes)
	}
}

// An unconfirmed advertised name stays visibly unconfirmed at the consumer
// boundary instead of claiming the conventional FQDN.
func TestUnconfirmedApplyKeepsStatusHonest(t *testing.T) {
	srv := newFakeAvahi(stateRunning, "capsula", "capsula.local")
	srv.fqdnErr = errors.New("D-Bus read failed")
	be := newAvahiApplyBackend(srv, avahiServerRegistering)
	m := newAdvertiser(nil, be, Status{Supported: true})
	if err := m.Apply(context.Background(), "capsula"); err == nil {
		t.Fatal("unconfirmed advertised name was reported as success")
	}
	status := m.Status()
	if !status.Supported || status.Hostname != "capsula" || status.Advertised != "" || !strings.Contains(status.Detail, "unconfirmed") {
		t.Fatalf("unconfirmed status = %+v", status)
	}
}

// The consumer-visible result of a legitimate post-setter probe is a clean
// advertisement, not a temporary "saved but advertising failed" warning.
func TestPostSetterProbingApplyKeepsStatusClean(t *testing.T) {
	srv := newFakeAvahi(stateRunning, "capsula-old", "capsula-old.local")
	srv.postSetStates = []int32{avahiServerRegistering, stateRunning}
	be := newAvahiApplyBackend(srv, avahiServerRegistering)
	m := newAdvertiser(nil, be, Status{Supported: true})
	if err := m.Apply(context.Background(), "capsula"); err != nil {
		t.Fatalf("post-setter probing apply: %v", err)
	}
	status := m.Status()
	if !status.Supported || status.Hostname != "capsula" || status.Advertised != "capsula.local" || status.Detail != "" {
		t.Fatalf("post-setter probing status = %+v", status)
	}
	if writes := srv.writes(); len(writes) != 1 {
		t.Fatalf("setter calls = %v, want exactly one", writes)
	}
}

// TestAvahiResponderLostStateIsTerminalOnly pins the classification a browse
// stream depends on: the RUNNING → REGISTERING → RUNNING cycle Avahi produces
// while re-probing a changed host name must not read as the responder going
// away, and the terminal states must.
func TestAvahiResponderLostStateIsTerminalOnly(t *testing.T) {
	cases := []struct {
		state int32
		lost  bool
	}{
		{stateRunning, false},
		{avahiServerRegistering, false},
		{avahiServerInvalid, true},
		{avahiServerCollision, true},
		{avahiServerFailure, true},
		{7, false}, // unknown state: not proof of loss
	}
	for _, tc := range cases {
		if got := avahiResponderLostState(tc.state); got != tc.lost {
			t.Errorf("avahiResponderLostState(%d) = %v, want %v", tc.state, got, tc.lost)
		}
	}
	if avahiResponderLostState(avahiServerRegistering) {
		t.Error("REGISTERING was treated as a lost responder; a rename would kill every browse stream")
	}
}
