package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"capsulad/internal/discovery"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

func testLogs(t *testing.T) *logbus.Bus {
	t.Helper()
	logs, err := logbus.New(ids.NewClock(), 100, "")
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

func logContains(logs *logbus.Bus, substr string) bool {
	for _, entry := range logs.Snapshot("") {
		if strings.Contains(entry.Message, substr) {
			return true
		}
	}
	return false
}

func failSettingDirSync(t *testing.T) func() {
	t.Helper()
	orig := syncSettingDir
	syncSettingDir = func(string) error {
		return errors.New("injected directory sync failure")
	}
	restore := func() { syncSettingDir = orig }
	t.Cleanup(restore)
	return restore
}

func failSettingRename(t *testing.T) {
	t.Helper()
	orig := renameSettingFile
	renameSettingFile = func(string, string) error {
		return errors.New("injected rename failure")
	}
	t.Cleanup(func() { renameSettingFile = orig })
}

func TestUserSettingsCASAndValidation(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenUser(filepath.Join(dir, "settings.json"), testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Get()
	patch := snap.Values
	patch.MasterVolume = 0.42
	next, err := store.Update(snap.Revision, patch, []string{"master_volume"})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if next.Values.MasterVolume != 0.42 || next.Revision != snap.Revision+1 {
		t.Fatalf("unexpected snapshot: %+v", next)
	}
	if _, err := store.Update(snap.Revision, patch, []string{"master_volume"}); err == nil {
		t.Fatal("stale compare-and-swap was accepted")
	}
	patch.MasterVolume = 2
	if _, err := store.Update(0, patch, []string{"master_volume"}); err == nil {
		t.Fatal("out-of-range volume was accepted")
	}
	if err := store.FlushMasterVolume(); err != nil {
		t.Fatal(err)
	}
	// Reload from disk.
	reopened, err := OpenUser(filepath.Join(dir, "settings.json"), testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get(); got.Values.MasterVolume != 0.42 || got.Revision != next.Revision {
		t.Fatalf("persistence failed: %+v", got)
	}
}

func TestUserSettingsRenameFailureKeepsOldRevisionAndFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	base := store.Get()
	patch := base.Values
	patch.Hostname = "durable-name"
	current, err := store.Update(base.Revision, patch, []string{"hostname"})
	if err != nil {
		t.Fatalf("seed update: %v", err)
	}

	failSettingRename(t)
	patch = current.Values
	patch.Hostname = "must-not-land"
	if _, err := store.Update(current.Revision, patch, []string{"hostname"}); err == nil {
		t.Fatal("pre-rename failure was reported as success")
	}
	got := store.Get()
	if got.Revision != current.Revision || got.Values.Hostname != "durable-name" {
		t.Fatalf("pre-rename failure changed memory: %+v", got)
	}
	if store.durableRev != current.Revision {
		t.Fatalf("durableRev = %d, want %d", store.durableRev, current.Revision)
	}
	disk, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := disk.Get(); got.Revision != current.Revision || got.Values.Hostname != "durable-name" {
		t.Fatalf("pre-rename failure changed the file: %+v", got)
	}
}

// Trigger: the atomic rename replaced the file but the directory fsync failed.
// Feedback: the update returns success and watchers advance while a warning
// names the residual power-loss risk. Ownership: the store commits the
// in-memory revision and keeps durableRev at the last confirmed-durable one so
// an orderly flush can retry. Endpoint state: read-back already has the new
// revision; only crash durability is uncertain.
func TestUserSettingsDirectorySyncFailureKeepsCommittedRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	logs := testLogs(t)
	store, err := OpenUser(path, logs, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := store.Get()
	initial, changes, cancel := store.Watch()
	defer cancel()
	if initial.Revision != base.Revision {
		t.Fatalf("initial watch = %+v", initial)
	}
	<-changes // consume the initial snapshot
	restoreSync := failSettingDirSync(t)

	patch := base.Values
	patch.Hostname = "committed-despite-sync"
	next, err := store.Update(base.Revision, patch, []string{"hostname"})
	if err != nil {
		t.Fatalf("post-rename sync failure rolled back the update: %v", err)
	}
	if next.Revision != base.Revision+1 || next.Values.Hostname != "committed-despite-sync" {
		t.Fatalf("published snapshot = %+v", next)
	}
	select {
	case got := <-changes:
		if got.Revision != next.Revision || got.Values.Hostname != "committed-despite-sync" {
			t.Fatalf("watcher snapshot = %+v", got)
		}
	default:
		t.Fatal("watcher did not receive the committed revision")
	}
	if got := store.Get(); got.Revision != next.Revision || got.Values.Hostname != "committed-despite-sync" {
		t.Fatalf("store did not keep the committed revision: %+v", got)
	}
	if store.durableRev != base.Revision {
		t.Fatalf("durableRev = %d, want the pre-commit revision %d", store.durableRev, base.Revision)
	}
	if !logContains(logs, "directory sync failed") {
		t.Fatal("durability problem was not logged")
	}

	disk, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := disk.Get(); got.Revision != next.Revision || got.Values.Hostname != "committed-despite-sync" {
		t.Fatalf("replaced file did not read back the new revision: %+v", got)
	}

	if err := store.FlushMasterVolume(); err == nil {
		t.Fatal("orderly flush claimed success while the directory sync still failed")
	}
	if store.durableRev != base.Revision {
		t.Fatalf("failed flush changed durableRev to %d", store.durableRev)
	}
	restoreSync()
	if err := store.FlushMasterVolume(); err != nil {
		t.Fatalf("retry flush after sync recovery: %v", err)
	}
	if store.durableRev != next.Revision {
		t.Fatalf("durableRev = %d after flush, want %d", store.durableRev, next.Revision)
	}
}

func TestUserSnapshotsDoNotExposeBrightnessMode(t *testing.T) {
	store, err := OpenUser(filepath.Join(t.TempDir(), "settings.json"), testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := store.Get()
	snapshot.Values.BrightnessMode["light.ring.main"] = BrightnessAuto
	if mode := store.Get().Values.BrightnessMode["light.ring.main"]; mode != "" {
		t.Fatalf("mutating a caller snapshot changed live brightness mode to %q", mode)
	}
}

func TestAppSettingsMaskedRedactionAndClear(t *testing.T) {
	dir := t.TempDir()
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "org.example.weather" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "city", Type: "text", DefaultJSON: `"Kazan"`},
			{Key: "api_key", Type: "text_masked"},
			{Key: "refresh", Type: "integer", DefaultJSON: "15"},
		}}, true
	}
	store, err := OpenApps(filepath.Join(dir, "apps"), testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	snap, rev, private, err := store.Update("org.example.weather", 0, []Change{
		{Key: "api_key", Value: "sekrit"},
		{Key: "refresh", Value: json.Number("30")},
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	var masked *AppSettingView
	for i := range snap.Values {
		if snap.Values[i].Key == "api_key" {
			masked = &snap.Values[i]
		}
	}
	if masked == nil || masked.Value != "" || !masked.HasValue {
		t.Fatalf("masked setting was not redacted: %+v", masked)
	}
	if string(private["api_key"]) != `"sekrit"` {
		t.Fatalf("private value missing: %s", private["api_key"])
	}
	if rev == 0 {
		t.Fatal("revision not advanced")
	}
	// Reuse the stale revision.
	if _, _, _, err := store.Update("org.example.weather", 1, []Change{{Key: "city", Value: "Moscow"}}); err == nil {
		t.Fatal("stale update accepted")
	}
	if _, _, _, err := store.Update("org.example.weather", rev, []Change{{Key: "api_key", Value: ""}}); err == nil {
		t.Fatal("empty masked value cleared the secret without an explicit clear")
	}
	if _, _, _, err := store.Update("org.example.weather", rev, []Change{{Key: "api_key", Clear: true}}); err != nil {
		t.Fatalf("explicit clear failed: %v", err)
	}
	snap, _, _, _ = store.Update("org.example.weather", rev+1, []Change{{Key: "city", Value: "Moscow"}})
	for _, v := range snap.Values {
		if v.Key == "api_key" && v.HasValue {
			t.Fatalf("cleared secret still reported as set: %+v", v)
		}
	}
	// Reopen from disk: the secret must stay cleared and city persisted.
	reopened, err := OpenApps(filepath.Join(dir, "apps"), testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = reopened.Snapshot("org.example.weather")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range snap.Values {
		if v.Key == "api_key" && v.HasValue {
			t.Fatal("secret reappeared after reopen")
		}
		if v.Key == "city" && v.Value != `"Moscow"` {
			t.Fatalf("city not persisted: %s", v.Value)
		}
	}
}

func TestAppSettingsRenameFailureKeepsOldRevisionAndFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "apps")
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "test.rename" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "city", Type: "text", DefaultJSON: `"Kazan"`},
		}}, true
	}
	store, err := OpenApps(root, testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	if _, rev, _, err := store.Update("test.rename", 1, []Change{{Key: "city", Value: "Moscow"}}); err != nil || rev != 2 {
		t.Fatalf("seed update = rev %d, err %v", rev, err)
	}

	failSettingRename(t)
	if _, _, _, err := store.Update("test.rename", 2, []Change{{Key: "city", Value: "Omsk"}}); err == nil {
		t.Fatal("pre-rename failure was reported as success")
	}
	snap, err := store.Snapshot("test.rename")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 2 || snap.Values[0].Value != `"Moscow"` {
		t.Fatalf("pre-rename failure changed memory: %+v", snap)
	}
	reopened, err := OpenApps(root, testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = reopened.Snapshot("test.rename")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 2 || snap.Values[0].Value != `"Moscow"` {
		t.Fatalf("pre-rename failure changed the file: %+v", snap)
	}
}

// Trigger: the app settings rename succeeded but its directory fsync failed.
// Feedback: Update returns the new revision/private values and WatchApp
// advances; the residual power-loss risk is logged. Ownership: AppStore owns
// the committed revision. Endpoint state: read-back and snapshots carry the
// new revision, so a retry with the old expected revision is correctly stale.
func TestAppSettingsDirectorySyncFailureKeepsCommittedRevision(t *testing.T) {
	root := filepath.Join(t.TempDir(), "apps")
	logs := testLogs(t)
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "test.sync" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "city", Type: "text", DefaultJSON: `"Kazan"`},
		}}, true
	}
	store, err := OpenApps(root, logs, lookup)
	if err != nil {
		t.Fatal(err)
	}
	initial, changes, cancel, err := store.WatchApp("test.sync")
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if initial.Revision != 1 {
		t.Fatalf("initial watch = %+v", initial)
	}
	<-changes // consume the initial snapshot
	failSettingDirSync(t)

	snap, rev, private, err := store.Update("test.sync", 1, []Change{{Key: "city", Value: "Moscow"}})
	if err != nil {
		t.Fatalf("post-rename sync failure rolled back the update: %v", err)
	}
	if rev != 2 || snap.Revision != 2 {
		t.Fatalf("published revision = %d/%d, want 2", rev, snap.Revision)
	}
	select {
	case got := <-changes:
		if got.Revision != 2 || len(got.Values) != 1 || got.Values[0].Value != `"Moscow"` {
			t.Fatalf("watcher snapshot = %+v", got)
		}
	default:
		t.Fatal("watcher did not receive the committed revision")
	}
	if len(snap.Values) != 1 || snap.Values[0].Value != `"Moscow"` {
		t.Fatalf("published snapshot = %+v", snap)
	}
	if string(private["city"]) != `"Moscow"` {
		t.Fatalf("private values = %s", private["city"])
	}
	if !logContains(logs, "app settings saved but directory sync failed") {
		t.Fatal("durability problem was not logged")
	}
	reopened, err := OpenApps(root, testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	snap, err = reopened.Snapshot("test.sync")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 2 || snap.Values[0].Value != `"Moscow"` {
		t.Fatalf("replaced file did not read back the new revision: %+v", snap)
	}
}

func TestAppWatchSnapshotIsAtomicAndConvergesOnNewest(t *testing.T) {
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "test.watch" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "value", Type: "text", DefaultJSON: `"0"`},
		}}, true
	}
	store, err := OpenApps(filepath.Join(t.TempDir(), "apps"), testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	initial, ch, cancel, err := store.WatchApp("test.watch")
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if initial.Revision != 1 || len(initial.Values) != 1 || initial.Values[0].Value != `"0"` {
		t.Fatalf("initial snapshot = %+v", initial)
	}
	// More updates than the watcher buffer without reading: the subscription
	// must converge on the newest revision instead of dropping it.
	for i := 1; i <= 8; i++ {
		if _, _, _, err := store.Update("test.watch", 0, []Change{{
			Key: "value", Value: fmt.Sprintf("%d", i),
		}}); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}
	var last AppSnapshot
	for {
		select {
		case snap := <-ch:
			last = snap
			continue
		default:
		}
		break
	}
	if last.Revision != 9 || last.Values[0].Value != `"8"` {
		t.Fatalf("coalesced last snapshot = %+v, want revision 9 value 8", last)
	}
}

func TestUserSettingsTimezoneValidation(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenUser(filepath.Join(dir, "settings.json"), testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Get()
	patch := snap.Values
	patch.Timezone = "Asia/Shanghai"
	next, err := store.Update(snap.Revision, patch, []string{"timezone"})
	if err != nil {
		t.Fatalf("valid IANA zone rejected: %v", err)
	}
	if next.Values.Timezone != "Asia/Shanghai" {
		t.Fatalf("timezone not stored: %+v", next.Values)
	}
	patch.Timezone = "Not/AZone"
	if _, err := store.Update(next.Revision, patch, []string{"timezone"}); err == nil {
		t.Fatal("invalid zone name accepted")
	}
	// An empty value means "follow the firmware /etc/localtime".
	patch.Timezone = ""
	if _, err := store.Update(next.Revision, patch, []string{"timezone"}); err != nil {
		t.Fatalf("empty timezone rejected: %v", err)
	}
}

// A host name must be one valid DNS label. Rejected values must not replace
// the stored name, and a successful value must survive a daemon restart.
func TestUserSettingsHostnameValidationAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Get()
	if snap.Values.Hostname != DefaultHostname {
		t.Fatalf("default hostname = %q", snap.Values.Hostname)
	}
	if err := discovery.ValidateHostname(DefaultHostname); err != nil {
		t.Fatalf("default hostname invalid: %v", err)
	}
	patch := snap.Values
	patch.Hostname = "  Living-Room  "
	next, err := store.Update(snap.Revision, patch, []string{"hostname"})
	if err != nil {
		t.Fatalf("valid hostname rejected: %v", err)
	}
	if next.Values.Hostname != "living-room" {
		t.Fatalf("hostname not canonicalized: %q", next.Values.Hostname)
	}
	// A stale revision must not replace the host name.
	patch.Hostname = "stale"
	if _, err := store.Update(snap.Revision, patch, []string{"hostname"}); err == nil {
		t.Fatal("stale hostname update was accepted")
	}
	if got := store.Get(); got.Values.Hostname != "living-room" {
		t.Fatalf("stale update changed hostname: %q", got.Values.Hostname)
	}

	invalid := []string{"", "capsula.local", "-capsula", "capsula-", "capsula_2", "two words", strings.Repeat("a", 64)}
	for _, bad := range invalid {
		patch.Hostname = bad
		if _, err := store.Update(next.Revision, patch, []string{"hostname"}); err == nil {
			t.Fatalf("invalid hostname %q was accepted", bad)
		}
		got := store.Get()
		if got.Values.Hostname != "living-room" || got.Revision != next.Revision {
			t.Fatalf("rejected hostname %q changed stored state: %+v", bad, got)
		}
	}

	reopened, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get(); got.Values.Hostname != "living-room" || got.Revision != next.Revision {
		t.Fatalf("hostname persistence failed: %+v", got)
	}
}

// A settings document may omit fields: each absent field takes its documented
// default while stored values survive unchanged.
func TestMissingSettingsFieldsTakeDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"revision":7,"values":{"master_volume":0.5}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Get()
	if snap.Revision != 7 || snap.Values.MasterVolume != 0.5 {
		t.Fatalf("stored values changed: %+v", snap)
	}
	if snap.Values.Hostname != DefaultHostname {
		t.Fatalf("missing hostname = %q, want %q", snap.Values.Hostname, DefaultHostname)
	}
	if !snap.Values.BluetoothIncomingConnections || snap.Values.BluetoothDiscoverable {
		t.Fatalf("missing Bluetooth fields = %+v, want documented defaults", snap.Values)
	}
	// The muted indication must not disappear on its own by default: it is the
	// only visible proof that the microphone is gated.
	if snap.Values.MutedIndicator != MutedUntilUnmute {
		t.Fatalf("default muted indicator = %v, want MutedUntilUnmute", snap.Values.MutedIndicator)
	}
}

func TestBluetoothDependentSettingsStayCoherent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap := store.Get()
	if !snap.Values.BluetoothIncomingConnections || snap.Values.BluetoothDiscoverable {
		t.Fatalf("new-store Bluetooth defaults = %+v", snap.Values)
	}

	snap, err = store.Update(snap.Revision, snap.Values, []string{"bluetooth_discoverable"})
	if err != nil {
		t.Fatal(err)
	}
	snap.Values.BluetoothDiscoverable = true
	snap, err = store.Update(snap.Revision, snap.Values, []string{"bluetooth_discoverable"})
	if err != nil {
		t.Fatalf("enable discoverability: %v", err)
	}
	if !snap.Values.BluetoothIncomingConnections || !snap.Values.BluetoothDiscoverable {
		t.Fatalf("discoverability did not imply incoming: %+v", snap.Values)
	}

	snap.Values.BluetoothIncomingConnections = false
	snap, err = store.Update(snap.Revision, snap.Values, []string{"bluetooth_incoming_connections"})
	if err != nil {
		t.Fatalf("disable incoming: %v", err)
	}
	if snap.Values.BluetoothIncomingConnections || snap.Values.BluetoothDiscoverable {
		t.Fatalf("incoming off left discoverability on: %+v", snap.Values)
	}
	reopened, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get().Values; got.BluetoothIncomingConnections || got.BluetoothDiscoverable {
		t.Fatalf("dependent state did not persist: %+v", got)
	}
}

// The semantic validator must reject before any write: the revision and the
// previous value stay exactly as they were, so a rejected Update is visible to
// the caller with no partial state change.
func TestAppSettingsValidatorRejectsBeforeWrite(t *testing.T) {
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "org.example.assistant" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "delay", Type: "text", DefaultJSON: `"1000"`},
		}}, true
	}
	store, err := OpenApps(filepath.Join(t.TempDir(), "apps"), testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}
	store.SetValidator(func(appID string, values map[string]json.RawMessage) error {
		if appID != "org.example.assistant" {
			return nil
		}
		var delay string
		_ = json.Unmarshal(values["delay"], &delay)
		if delay == "bad" {
			return errRejectedDelay
		}
		return nil
	})
	snap, _, _, err := store.Update("org.example.assistant", 0, []Change{{Key: "delay", Value: "100"}})
	if err != nil {
		t.Fatalf("valid update: %v", err)
	}
	if _, _, _, err := store.Update("org.example.assistant", snap.Revision, []Change{{Key: "delay", Value: "bad"}}); err == nil {
		t.Fatal("invalid value was accepted")
	}
	after, err := store.Snapshot("org.example.assistant")
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != snap.Revision {
		t.Fatalf("rejected update advanced revision %d -> %d", snap.Revision, after.Revision)
	}
	for _, v := range after.Values {
		if v.Key == "delay" && v.Value != `"100"` {
			t.Fatalf("rejected update changed the value: %s", v.Value)
		}
	}
}

var errRejectedDelay = errors.New("delay: rejected by validator")

// The daemon maps these error types to gRPC codes; a typo must not look like a
// storage failure and an unknown app must be NOT_FOUND.
func TestAppSettingsErrorClassification(t *testing.T) {
	lookup := func(appID string) (*ManifestSchema, bool) {
		if appID != "org.example.weather" {
			return nil, false
		}
		return &ManifestSchema{AppID: appID, Settings: []SchemaSetting{
			{Key: "city", Type: "text"},
			{Key: "api_key", Type: "text_masked"},
		}}, true
	}
	store, err := OpenApps(filepath.Join(t.TempDir(), "apps"), testLogs(t), lookup)
	if err != nil {
		t.Fatal(err)
	}

	var invalid *InvalidValueError
	if _, _, _, err := store.Update("org.example.weather", 0, []Change{{Key: "nope", Value: "x"}}); !errors.As(err, &invalid) {
		t.Fatalf("undeclared key error = %v, want InvalidValueError", err)
	}
	if _, _, _, err := store.Update("org.example.weather", 0, []Change{{Key: "api_key", Value: ""}}); !errors.As(err, &invalid) {
		t.Fatalf("empty masked value error = %v, want InvalidValueError", err)
	}

	var missing *NotFoundError
	if _, _, _, err := store.Update("org.example.unknown", 0, nil); !errors.As(err, &missing) {
		t.Fatalf("unknown app Update error = %v, want NotFoundError", err)
	}
	if _, err := store.Snapshot("org.example.unknown"); !errors.As(err, &missing) {
		t.Fatalf("unknown app Snapshot error = %v, want NotFoundError", err)
	}
	if _, _, err := store.Private("org.example.unknown"); !errors.As(err, &missing) {
		t.Fatalf("unknown app Private error = %v, want NotFoundError", err)
	}
	if _, _, _, err := store.WatchApp("org.example.unknown"); !errors.As(err, &missing) {
		t.Fatalf("unknown app WatchApp error = %v, want NotFoundError", err)
	}
}

// An explicit empty per-word list is a state of its own, not the legacy state:
// it must survive a clone, a JSON round trip and a reload, otherwise "no word is
// live" silently turns back into "every installed word is live".
func TestExplicitEmptyWakewordsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.Update(0, UserSettings{Wakewords: []WakewordBinding{}}, []string{"wakewords"})
	if err != nil {
		t.Fatalf("update with an explicit empty list: %v", err)
	}
	if snap.Values.Wakewords == nil || len(snap.Values.Wakewords) != 0 {
		t.Fatalf("snapshot collapsed the explicit empty list: %#v", snap.Values.Wakewords)
	}
	// Every read path clones the list; the copy must stay non-nil too.
	if got := store.Get().Values.Wakewords; got == nil || len(got) != 0 {
		t.Fatalf("clone collapsed the explicit empty list: %#v", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"wakewords": []`) {
		t.Fatalf("document does not encode the explicit empty list: %s", raw)
	}
	reopened, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get().Values.Wakewords; got == nil || len(got) != 0 {
		t.Fatalf("reload turned the explicit empty list into %#v", got)
	}
}

// The legacy state stays nil across every path, so an upgrade does not disable
// the word a device is already running.
func TestLegacyWakewordsStayNilAcrossRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(0, UserSettings{MasterVolume: 0.4}, []string{"master_volume"}); err != nil {
		t.Fatal(err)
	}
	if err := store.FlushMasterVolume(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Get().Values.Wakewords; got != nil {
		t.Fatalf("legacy state became %#v", got)
	}
}

// SetMasterVolume's check is the commit gate: it runs only after the store lock
// is held, and a refusal leaves the snapshot untouched. This is what prevents a
// queued daemon request from persisting after its authorization or context
// changed behind an independent settings writer.
func TestSetMasterVolumeCheckRunsAtStoreCommit(t *testing.T) {
	store, err := OpenUser("", testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	before := store.Get()
	denied := errors.New("denied at commit")
	started := make(chan struct{})
	checkRan := make(chan struct{}, 1)
	done := make(chan error, 1)

	store.mu.Lock()
	go func() {
		close(started)
		_, err := store.SetMasterVolume(0.4, func() error {
			checkRan <- struct{}{}
			return denied
		})
		done <- err
	}()
	<-started
	select {
	case <-checkRan:
		store.mu.Unlock()
		t.Fatal("check ran while the store lock was held by another writer")
	case <-time.After(20 * time.Millisecond):
	}
	store.mu.Unlock()
	if err := <-done; !errors.Is(err, denied) {
		t.Fatalf("commit check error = %v, want denied", err)
	}
	got := store.Get()
	if got.Revision != before.Revision || got.Values.MasterVolume != before.Values.MasterVolume {
		t.Fatalf("refused commit changed snapshot: rev %d -> %d, master %v -> %v",
			before.Revision, got.Revision, before.Values.MasterVolume, got.Values.MasterVolume)
	}

	if _, err := store.SetMasterVolume(0.4, nil); err != nil {
		t.Fatal(err)
	}
	if got := store.Get().Values.MasterVolume; got != 0.4 {
		t.Fatalf("committed master = %v, want 0.4", got)
	}
}

func TestMasterVolumeCoalescesAndPublishesLatest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	store, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.FlushMasterVolume(); err != nil {
			t.Error(err)
		}
	})
	base, err := store.Update(0, UserSettings{Timezone: "UTC"}, []string{"timezone"})
	if err != nil {
		t.Fatal(err)
	}
	_, changes, cancel := store.Watch()
	defer cancel()
	// Hold the disk writer to prove the controls cannot wait for an fsync.
	store.diskMu.Lock()
	done := make(chan error, 1)
	go func() {
		for i := 1; i <= 20; i++ {
			if _, err := store.SetMasterVolume(float64(i)/100, nil); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err = <-done:
		store.diskMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		store.diskMu.Unlock()
		<-done
		t.Fatal("live volume waited for the disk writer")
	}
	select {
	case got := <-changes:
		if got.Values.MasterVolume != 0.2 || got.Revision != base.Revision+20 {
			t.Fatalf("slow watcher did not converge: %+v", got)
		}
	default:
		t.Fatal("latest live level not published")
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		disk, err := OpenUser(path, testLogs(t), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := disk.Get()
		if got.Revision == base.Revision+20 {
			if got.Values.MasterVolume != 0.2 || got.Values.Timezone != "UTC" {
				t.Fatalf("deferred flush lost settings: %+v", got)
			}
			break
		}
		if got.Revision != base.Revision || time.Now().After(deadline) {
			t.Fatalf("unexpected persisted revision %d", got.Revision)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// An unrelated synchronous write must carry the last live volume too.
	if _, err := store.SetMasterVolume(0.75, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(0, UserSettings{Timezone: "Europe/Moscow"}, []string{"timezone"}); err != nil {
		t.Fatal(err)
	}
	disk, err := OpenUser(path, testLogs(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := disk.Get().Values; got.MasterVolume != 0.75 || got.Timezone != "Europe/Moscow" {
		t.Fatalf("synchronous settings write lost live volume: %+v", got)
	}
}
