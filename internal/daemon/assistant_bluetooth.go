package daemon

import (
	"context"
	"errors"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/bluetooth"
	"capsulad/internal/settings"
	"capsulad/internal/uichanges"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Serialize voice actions with admin writes and boot-time policy application.
// A voice pairing window is an overlay, never a persisted discoverable bit.
func (d *Daemon) controlBluetooth(ctx context.Context, id string, action frameworkv1.SpeakerBluetooth) error {
	d.btApplyMu.Lock()
	defer d.btApplyMu.Unlock()
	snap := d.user.Get()
	if err := d.authorizeSpeaker(ctx, id, snap.Values, true); err != nil {
		return err
	}
	if d.bt == nil {
		return status.Error(codes.Unavailable, "Bluetooth unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	defer d.publishUI(uichanges.Bluetooth)
	pair := action == frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_PAIR
	on := action != frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_OFF
	switch action {
	case frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_DISCONNECT:
		return d.disconnectBluetoothSource(ctx, false)
	case frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_ON, frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_PAIR:
		if err := d.ensureBluetoothAdvertisement(); err != nil {
			return status.Error(codes.FailedPrecondition, "Bluetooth audio profile unavailable")
		}
	case frameworkv1.SpeakerBluetooth_SPEAKER_BLUETOOTH_OFF:
	default:
		return status.Error(codes.InvalidArgument, "unknown Bluetooth action")
	}
	// Profile registration can block. Recheck ownership before touching policy.
	snap = d.user.Get()
	if err := d.authorizeSpeaker(ctx, id, snap.Values, true); err != nil {
		return err
	}
	if err := d.bt.SetIncomingConnections(ctx, on); err != nil {
		return status.Error(codes.FailedPrecondition, "Bluetooth speaker mode unavailable")
	}
	if snap.Values.BluetoothIncomingConnections != on {
		updated, err := d.user.Update(snap.Revision, settings.UserSettings{BluetoothIncomingConnections: on}, []string{"bluetooth_incoming_connections"})
		if err != nil {
			d.btMu.Lock()
			d.btInit = false
			d.btMu.Unlock()
			d.applyBluetoothSettings(d.user.Get().Values)
			return status.Error(codes.Aborted, "Bluetooth policy could not be saved")
		}
		snap = updated
	}
	// A queued boot or settings apply must not undo the command. Record
	// the persistent policy, not the temporary pairing window.
	d.btMu.Lock()
	d.btApplyGen++
	d.btIncoming, d.btDiscoverable = on, snap.Values.BluetoothDiscoverable
	d.btMu.Unlock()
	if !on {
		d.stopPairTimerLocked()
		return d.disconnectBluetoothSource(ctx, true)
	}
	if pair {
		if err := d.bt.SetDiscoverable(ctx, true); err != nil {
			if !snap.Values.BluetoothDiscoverable {
				d.hideVoicePairingLocked()
			}
			return status.Error(codes.FailedPrecondition, "Bluetooth pairing unavailable")
		}
		d.stopPairTimerLocked()
		if !snap.Values.BluetoothDiscoverable {
			var timer *time.Timer
			timer = time.AfterFunc(2*time.Minute, func() {
				d.btApplyMu.Lock()
				defer d.btApplyMu.Unlock()
				d.expireVoicePairingLocked(timer)
			})
			d.btPairTimer = timer
		}
		select {
		case d.btPairNotice <- struct{}{}:
		default:
		}
	}
	return nil
}

func (d *Daemon) disconnectBluetoothSource(ctx context.Context, allowAbsent bool) error {
	err := d.bt.DisconnectSource(ctx)
	if err == nil || allowAbsent && errors.Is(err, bluetooth.ErrNoSource) {
		return nil
	}
	// D-Bus errors may include a private peer address.
	return status.Error(codes.FailedPrecondition, "cannot disconnect Bluetooth source")
}

func (d *Daemon) expireVoicePairingLocked(timer *time.Timer) {
	if d.btPairTimer == timer {
		d.hideVoicePairingLocked()
	}
}

func (d *Daemon) stopPairTimerLocked() {
	if d.btPairTimer != nil {
		d.btPairTimer.Stop()
		d.btPairTimer = nil
	}
}

func (d *Daemon) hideVoicePairingLocked() {
	d.stopPairTimerLocked()
	if !d.user.Get().Values.BluetoothDiscoverable {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.bt.SetDiscoverable(ctx, false); err != nil {
			d.logs.Warnf("bluetooth", "", "ending voice pairing: %v", err)
		}
		d.publishUI(uichanges.Bluetooth)
	}
}
