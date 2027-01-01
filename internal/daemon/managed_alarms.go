package daemon

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	clockv1 "capsulad/gen/go/capsulad/contracts/clock/v1"
	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/uichanges"
)

const managedGraceMS = 120_000

// A server snapshot contains occurrences, not cron expressions. Two owners
// may use the same ID, and a recurring ID can occur several times in one list.
type managedAlarm struct {
	Owner   string  `json:"owner"`
	ID      string  `json:"id"`
	At      int64   `json:"at"`
	Label   string  `json:"label"`
	Music   string  `json:"music,omitempty"`
	Gain    float32 `json:"gain,omitempty"`
	Silent  bool    `json:"silent,omitempty"`
	Fired   bool    `json:"fired,omitempty"`
	Days    uint32  `json:"days,omitempty"`
	Seconds uint32  `json:"seconds,omitempty"`
	First   bool    `json:"first,omitempty"`
	Zone    string  `json:"zone,omitempty"`
}

func (m *managedAlarm) scheduleAfter(now time.Time) {
	m.First = false
	m.Zone = now.Location().String()
	for day := 0; ; day++ {
		date := now.AddDate(0, 0, day)
		if m.Days&(1<<date.Weekday()) == 0 {
			continue
		}
		s := int(m.Seconds)
		next := time.Date(date.Year(), date.Month(), date.Day(), s/3600, s/60%60, s%60, 0, now.Location())
		// A local time skipped by a daylight-saving transition is not a match.
		if next.After(now) && next.Hour()*3600+next.Minute()*60+next.Second() == s {
			m.At = next.UnixMilli()
			return
		}
	}
}

func sortManaged(alarms []managedAlarm) {
	slices.SortStableFunc(alarms, func(a, b managedAlarm) int { return cmp.Compare(a.At, b.At) })
}

// Caller holds managedMu and mu. Recompute from the persisted zone on reload
// as well, so switching zones does not require writing storage under mu.
func (c *builtinClock) rezoneManagedLocked(now time.Time) {
	changed := false
	for i := range c.managed {
		m := &c.managed[i]
		if m.Days != 0 && !m.First && m.Zone != now.Location().String() {
			m.scheduleAfter(now)
			changed = true
		}
	}
	if changed {
		sortManaged(c.managed)
		c.managedRevision++
	}
}

func (m managedAlarm) source() string {
	return fmt.Sprintf("managed:%s:%d:%s", m.Owner, m.At, m.ID)
}

func (m *managedAlarm) info(loc *time.Location, ringing *clockAlert) *clockv1.Alarm {
	out := &clockv1.Alarm{AlarmId: m.source(), ManagedAlarmId: m.ID, OwnerAppId: m.Owner,
		Label: m.Label, Gain: m.Gain, OneShot: m.Days == 0, EffectiveTimezone: loc.String()}
	if ringing == nil {
		out.Enabled = true
		out.NextTriggerUnixMs = uint64(m.At)
		out.NextTriggerRfc3339 = time.UnixMilli(m.At).In(loc).Format(time.RFC3339)
	} else {
		out.Ringing, out.AlertId, out.LastTriggeredUnixMs = true, ringing.id, ringing.startedMS
	}
	return out
}

func (c *builtinClock) loadManaged(gen uint64) {
	c.managedMu.Lock()
	defer c.managedMu.Unlock()
	data, err := c.d.appCfg.LoadManagedAlarms()
	var snapshot []managedAlarm
	if err == nil && len(data) != 0 {
		err = json.Unmarshal(data, &snapshot)
	}
	if err != nil {
		c.d.logs.Warnf(clockAppID, "", "cannot load server alarms: %v", err)
		return
	}
	c.mu.Lock()
	if c.running && gen == c.runGen {
		c.managed = snapshot
		c.rezoneManagedLocked(c.now().In(c.alarmLocationLocked()))
		c.managedRevision++
	}
	c.mu.Unlock()
}

func (c *builtinClock) saveManaged(snapshot []managedAlarm) error {
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	return c.d.appCfg.SaveManagedAlarms(data)
}

func (c *builtinClock) replaceManaged(ctx context.Context, owner, prefix string, rings []*clockv1.ManagedAlarm) error {
	if len(rings) > 256 {
		return status.Error(codes.InvalidArgument, "at most 256 occurrences per app")
	}
	c.managedMu.Lock()
	err := c.commitManaged(ctx, owner, prefix, rings)
	c.managedMu.Unlock()
	if err == nil {
		c.broadcastState()
		c.d.publishUI(uichanges.AppSettings)
	}
	return err
}

func (c *builtinClock) commitManaged(ctx context.Context, owner, prefix string, rings []*clockv1.ManagedAlarm) error {
	c.mu.Lock()
	local := c.now().In(c.alarmLocationLocked())
	now, previous, gen := local.UnixMilli(), c.managed, c.runGen
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	next := make([]managedAlarm, 0, len(previous)+len(rings))
	seen := make(map[string][]int64, len(rings))
	for _, m := range previous {
		if m.At <= now-managedGraceMS && m.Days == 0 {
			continue
		}
		if m.Owner != owner || !strings.HasPrefix(m.ID, prefix) || m.Fired {
			next = append(next, m)
			if m.Owner == owner {
				seen[m.ID] = append(seen[m.ID], m.At)
			}
		}
	}
	for _, r := range rings {
		if r == nil || r.AlarmId == "" || !strings.HasPrefix(r.AlarmId, prefix) || len(r.AlarmId) > 320 || len(r.Label) > 1024 || len(r.MusicQuery) > 1024 ||
			r.WeekdayMask > 127 || r.LocalTimeSeconds >= 86400 || (r.WeekdayMask == 0 && (r.TriggerUnixMs == 0 || r.LocalTimeSeconds != 0)) ||
			r.TriggerUnixMs > uint64(now)+maxTimerMS || math.IsNaN(float64(r.Gain)) || r.Gain < 0 || r.Gain > 1 {
			return status.Error(codes.InvalidArgument, "invalid managed alarm occurrence")
		}
		m := managedAlarm{Owner: owner, ID: r.AlarmId, At: int64(r.TriggerUnixMs), Label: r.Label, Music: r.MusicQuery, Gain: r.Gain, Silent: r.Silent, Days: r.WeekdayMask, Seconds: r.LocalTimeSeconds}
		if m.Days != 0 {
			if m.At <= now {
				m.scheduleAfter(local)
			} else {
				m.First = true
			}
		}
		at := m.At
		// Relative offsets in a reconnect snapshot acquire small clock jitter.
		if at <= now-managedGraceMS || slices.ContainsFunc(seen[r.AlarmId], func(old int64) bool { return at > old-managedGraceMS && at < old+managedGraceMS }) {
			continue
		}
		seen[r.AlarmId] = append(seen[r.AlarmId], at)
		if m.Label == "" {
			m.Label = "Alarm"
		}
		next = append(next, m)
	}
	if len(next) > 1024 {
		return status.Error(codes.ResourceExhausted, "managed alarm capacity exceeded")
	}
	pending := 0
	for _, m := range next {
		if m.Owner == owner && !m.Fired {
			pending++
		}
	}
	if pending > 256 {
		return status.Error(codes.ResourceExhausted, "managed alarm capacity exceeded for app")
	}
	sortManaged(next)
	if slices.Equal(previous, next) {
		return nil
	}
	if err := c.saveManaged(next); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.running || c.runGen != gen {
		return status.Error(codes.Unavailable, "clock restarted")
	}
	c.managed = next
	c.managedRevision++
	return nil
}

// Persist the fired marker before presenting a new alert. A crash or a repeat
// snapshot must not re-arm a dismissed occurrence. A disk error is reported
// but must not silence an alarm that is already due.
func (c *builtinClock) advanceManaged() {
	c.managedMu.Lock()
	defer c.managedMu.Unlock()
	c.mu.Lock()
	if !c.running || len(c.managed) == 0 {
		c.mu.Unlock()
		return
	}
	now, gen := c.now(), c.runGen
	var next []managedAlarm
	var due []managedAlarm
	for i, m := range c.managed {
		if m.At > now.UnixMilli() {
			break
		}
		if m.Fired {
			continue
		}
		if next == nil {
			next = slices.Clone(c.managed)
		}
		if m.Days != 0 {
			next[i].scheduleAfter(now.In(c.alarmLocationLocked()))
		} else {
			next[i].Fired = true
		}
		if now.UnixMilli()-m.At < managedGraceMS {
			due = append(due, m)
		}
	}
	c.mu.Unlock()
	if next == nil {
		return
	}
	sortManaged(next)
	if err := c.saveManaged(next); err != nil {
		c.d.logs.Warnf(clockAppID, "", "marking alarm occurrences fired: %v", err)
	}
	c.mu.Lock()
	if c.running && c.runGen == gen {
		c.managed = next
		c.managedRevision++
		for i := range due {
			m := &due[i]
			id := c.addAlertLocked(alertAlarm, m.source(), m.Label, now)
			c.alerts[id].managed = m
		}
	}
	c.mu.Unlock()
	c.d.publishUI(uichanges.AppSettings)
}

func (m *managedAlarm) attenuate(pcm []byte) []byte {
	if m.Gain == 0 || m.Gain == 1 {
		return pcm
	}
	out := make([]byte, len(pcm))
	for i := 0; i < len(pcm); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
		binary.LittleEndian.PutUint16(out[i:], uint16(int16(float32(sample)*m.Gain)))
	}
	return out
}

// A lease keeps music tied to this exact app run and alert. It also bounds
// playback if the clock exits before StopManagedAlarm can be delivered.
func (c *builtinAppClient) managedPlayback(ctx context.Context, alertID string, m *managedAlarm) {
	const service = "capsulad.contracts.clock.v1.ManagedAlarmPlayer"
	run, ready := c.d.bus.ReadyApp(m.Owner)
	if !ready || ctx.Err() != nil {
		return
	}
	call := func(parent context.Context, rpc string, req proto.Message, response proto.Message) bool {
		payload, err := proto.Marshal(req)
		if err != nil {
			return false
		}
		callCtx, cancel := context.WithTimeout(c.context(parent), 2500*time.Millisecond)
		defer cancel()
		raw, end, err := routedUnaryCall(callCtx, c.conn, &frameworkv1.RoutedCallStart{TargetAppId: m.Owner, TargetRunId: run, GrpcService: service, RpcName: rpc, TimeoutMs: 2500}, payload)
		return err == nil && end != nil && end.GrpcStatusCode == 0 && proto.Unmarshal(raw, response) == nil
	}
	defer call(context.WithoutCancel(ctx), "StopManagedAlarm", &clockv1.StopManagedAlarmRequest{AlertId: alertID}, &clockv1.StopManagedAlarmResponse{})
	req := &clockv1.ManagedAlarmPlaybackRequest{AlertId: alertID, AlarmId: m.ID, MusicQuery: m.Music, Gain: m.Gain, LeaseMs: 6000}
	for ctx.Err() == nil {
		var reply clockv1.ManagedAlarmPlaybackResponse
		if !call(ctx, "StartManagedAlarm", req, &reply) || !reply.Started || m.Music == "" {
			return
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
