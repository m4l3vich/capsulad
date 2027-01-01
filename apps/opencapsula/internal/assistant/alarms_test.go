package assistant

import (
	"encoding/binary"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
)

func TestManagedAlarmSnapshotIdentity(t *testing.T) {
	now := time.Now()
	rings := []protocol.AlarmRing{{AlarmID: "repeat", InMS: 60000, Music: "song", Volume: 25}, {AlarmID: "repeat", InMS: 3600000}}
	alarms := managedAlarmSnapshot(now, rings)
	first, second := alarms[0].(map[string]any), alarms[1].(map[string]any)
	if first["alarmId"] != "repeat" || second["alarmId"] != "repeat" || first["triggerUnixMs"] == second["triggerUnixMs"] || first["gain"] != 0.25 || second["gain"] != float64(0) {
		t.Fatal("snapshot did not preserve alarm identity, occurrences and gain")
	}
}

func TestManagedAlarmGain(t *testing.T) {
	for _, tc := range []struct {
		gain float64
		want int16
	}{{0, 10000}, {0.25, 2500}, {1, 10000}} {
		pcm := []byte{0x10, 0x27}
		attenuateManagedPCM(pcm, tc.gain)
		if got := int16(binary.LittleEndian.Uint16(pcm)); got != tc.want {
			t.Errorf("gain %v: got %d want %d", tc.gain, got, tc.want)
		}
	}
}
