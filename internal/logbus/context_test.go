package logbus

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"capsulad/internal/ids"
)

// contextBus opens an error-only bus with context on a manual clock.
func contextBus(t *testing.T, opts Options) (*Bus, *ids.Clock, string) {
	t.Helper()
	base := t.TempDir()
	clock := ids.NewManualClock()
	opts.Clock = clock
	if opts.MaxEntries == 0 {
		opts.MaxEntries = 6000
	}
	opts.Path = filepath.Join(base, testLogName)
	opts.ArchiveDir = filepath.Join(base, "archives")
	if opts.FileMinLevel == 0 {
		opts.FileMinLevel = Error
	}
	if opts.ErrorContext == 0 {
		opts.ErrorContext = DefaultErrorContext
	}
	b, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	return b, clock, opts.Path
}

func fileLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func TestErrorPersistsExactlyItsPrecedingContextWithoutRepeating(t *testing.T) {
	b, _, path := contextBus(t, Options{})
	for i := range 50 {
		b.Infof("test", "", "MARK %04d info", i)
	}
	b.Errorf("test", "", "MARK %04d error", 50)
	b.Errorf("test", "", "MARK %04d error", 51) // consecutive error: nothing new in between
	b.Infof("test", "", "MARK %04d info", 52)
	b.Infof("test", "", "MARK %04d info", 53)
	b.Errorf("test", "", "MARK %04d error", 54)
	closeBus(t, b)
	lines := fileLines(t, path)
	var want []int
	for i := 30; i <= 54; i++ {
		want = append(want, i)
	}
	if got := fmt.Sprint(markers(strings.Join(lines, "\n"))); got != fmt.Sprint(want) {
		t.Fatalf("file markers = %s, want %v", got, want)
	}
	// The line format is unchanged: context keeps its own severity and
	// timestamp column; only errors say ERROR.
	for i, line := range lines {
		n := 30 + i
		wantSev := " INFO  test "
		if n == 50 || n == 51 || n == 54 {
			wantSev = " ERROR test "
		}
		if !strings.Contains(line, wantSev) {
			t.Fatalf("line %d = %q, want severity column %q", i, line, wantSev)
		}
	}
}

func TestContextOrderEqualsRingOrderAndNeverRewrites(t *testing.T) {
	b, _, path := contextBus(t, Options{ErrorContext: 3})
	for i := range 200 {
		if i%7 == 6 {
			b.Errorf("test", "", "MARK %04d", i)
		} else {
			b.Infof("test", "", "MARK %04d", i)
		}
	}
	closeBus(t, b)
	got := markers(strings.Join(fileLines(t, path), "\n"))
	seen := map[int]bool{}
	for i, n := range got {
		if seen[n] {
			t.Fatalf("record %d written twice", n)
		}
		seen[n] = true
		if i > 0 && n <= got[i-1] {
			t.Fatalf("file order %v differs from ring order", got)
		}
	}
	// Each error carries exactly the three records before it.
	for i := 6; i < 200; i += 7 {
		for _, n := range []int{i - 3, i - 2, i - 1, i} {
			if !seen[n] {
				t.Fatalf("record %d missing around error %d: %v", n, i, got)
			}
		}
		if seen[i-4] {
			t.Fatalf("record %d beyond the context count was written", i-4)
		}
	}
}

func TestAppErrorContextExcludesOtherApps(t *testing.T) {
	b, _, path := contextBus(t, Options{})
	b.Infof("daemon", "", "MARK 0001 framework")
	b.Infof("app.stdout", "org.a", "MARK 0002 own app")
	b.Infof("app.stdout", "org.b", "MARK 0003 other app")
	b.Errorf("daemon", "org.a", "MARK 0004 app error")
	b.Infof("app.stdout", "org.b", "MARK 0005 other app before a framework error")
	b.Errorf("daemon", "", "MARK 0006 framework error")
	closeBus(t, b)
	got := fmt.Sprint(markers(strings.Join(fileLines(t, path), "\n")))
	if want := fmt.Sprint([]int{1, 2, 4, 5, 6}); got != want {
		t.Fatalf("file markers = %s, want %s (org.b only around the framework error)", got, want)
	}
}

func TestContextBudgetOmitsOnceThenRecovers(t *testing.T) {
	b, clock, path := contextBus(t, Options{})
	pad := strings.Repeat("p", 1000)
	burst := func(start, errMark int) {
		for i := range 20 {
			b.Infof("test", "", "MARK %04d %s", start+i, pad)
		}
		b.Errorf("test", "", "MARK %04d error", errMark)
	}
	// Each dump is capped at 4 KiB (three ~1.1 KiB records, 3.2 KiB); the
	// 16 KiB bucket pays for four full dumps, the fifth gets the two records
	// that still fit and the sixth none.
	for e := range 6 {
		burst(e*100, e*100+99)
	}
	// One minute refills 4 KiB: the next error has context again.
	clock.Set(uint64(time.Minute))
	burst(600, 699)
	closeBus(t, b)
	lines := fileLines(t, path)
	text := strings.Join(lines, "\n")
	if c := strings.Count(text, "context omitted: budget exhausted"); c != 1 {
		t.Fatalf("omitted note written %d times, want once:\n%s", c, text)
	}
	got := markers(text)
	count := func(lo, hi int) int {
		n := 0
		for _, m := range got {
			if m >= lo && m < hi {
				n++
			}
		}
		return n
	}
	for e := range 4 {
		if n := count(e*100, e*100+99); n != 3 {
			t.Fatalf("dump %d carried %d context records, want 3 (4 KiB cap)", e, n)
		}
	}
	if n := count(400, 499); n != 2 {
		t.Fatalf("partial dump carried %d records, want the 2 that fit the budget", n)
	}
	if n := count(500, 599); n != 0 {
		t.Fatalf("dump 5 carried %d records with the budget exhausted", n)
	}
	for e := range 7 {
		if count(e*100+99, e*100+100) != 1 {
			t.Fatalf("error %d missing: the budget must never withhold an error", e*100+99)
		}
	}
	if n := count(600, 699); n != 3 {
		t.Fatalf("after a minute the dump carried %d records, want 3", n)
	}
	// The note precedes the first error it applies to.
	for i, line := range lines {
		if strings.Contains(line, "context omitted") {
			if i+1 >= len(lines) || !strings.Contains(lines[i+1], "MARK 0599 error") {
				t.Fatalf("omitted note not attached to error 599: %q", lines[i:])
			}
		}
	}
}

func TestQueueOverflowKeepsTheErrorOverItsContext(t *testing.T) {
	b, _, path := contextBus(t, Options{fileQueue: 4})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	b.file.beforeWrite = func() {
		once.Do(func() {
			entered <- struct{}{}
			<-release
		})
	}
	b.Errorf("test", "", "MARK %04d", 0)
	<-entered
	// The writer is blocked; four slots are free. Twenty context candidates
	// compete with the error: three context records fit beside it.
	for i := 1; i <= 20; i++ {
		b.Infof("test", "", "MARK %04d", i)
	}
	b.Errorf("test", "", "MARK %04d", 21)
	// The queue is now full: the next error has no room for context, and is
	// counted as not written.
	b.Infof("test", "", "MARK %04d", 22)
	b.Errorf("test", "", "MARK %04d", 23)
	close(release)
	closeBus(t, b)
	text := strings.Join(fileLines(t, path), "\n")
	if got := fmt.Sprint(markers(text)); got != fmt.Sprint([]int{0, 18, 19, 20, 21}) {
		t.Fatalf("file markers = %s, want the error with the context that fit", got)
	}
	if !strings.Contains(text, "1 log records were not written") {
		t.Fatalf("dropped error not reported:\n%s", text)
	}
}

func TestMirrorEverythingHasNoContextLogic(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, testLogName)
	b := openTestBus(t, Options{Path: path, ArchiveDir: filepath.Join(base, "a"), ErrorContext: 20})
	if b.ctxN != 0 {
		t.Fatalf("context enabled while mirroring every level")
	}
	for i := range 30 {
		switch i % 4 {
		case 0:
			b.Debugf("test", "", "MARK %04d", i)
		case 1:
			b.Infof("test", "", "MARK %04d", i)
		case 2:
			b.Warnf("test", "", "MARK %04d", i)
		case 3:
			b.Errorf("test", "", "MARK %04d", i)
		}
	}
	closeBus(t, b)
	got := markers(strings.Join(fileLines(t, path), "\n"))
	if len(got) != 30 {
		t.Fatalf("file holds %d records, want each of 30 once: %v", len(got), got)
	}
}

func TestRepeatSummaryDoesNotDumpContextAgain(t *testing.T) {
	b, clock, path := contextBus(t, Options{})
	fire := func() {}
	var mu sync.Mutex
	b.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		mu.Lock()
		fire = f
		mu.Unlock()
		return time.NewTimer(time.Hour)
	}
	for i := range 5 {
		b.Infof("test", "", "MARK %04d", i)
	}
	for i := range 10 {
		clock.Set(uint64(i))
		b.Errorf("test", "", "storm")
	}
	clock.Set(uint64(RepeatWindow) + 1)
	mu.Lock()
	f := fire
	mu.Unlock()
	f()
	closeBus(t, b)
	lines := fileLines(t, path)
	text := strings.Join(lines, "\n")
	if got := fmt.Sprint(markers(text)); got != fmt.Sprint([]int{0, 1, 2, 3, 4}) {
		t.Fatalf("context written %s, want once", got)
	}
	if len(lines) != 7 || !strings.Contains(lines[6], "last message repeated 9 times: storm") {
		t.Fatalf("file = %q", lines)
	}
}

func TestRotationDoesNotSplitAnErrorFromItsContext(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, testLogName)
	archives := filepath.Join(base, "archives")
	b, err := Open(Options{Clock: ids.NewManualClock(), MaxEntries: 100, Path: path, ArchiveDir: archives,
		FileMinLevel: Error, ErrorContext: 5, MaxBytes: 1500, ArchiveMaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for round := range 6 {
		for i := range 5 {
			b.Infof("test", "", "MARK %04d", round*10+i)
		}
		b.Errorf("test", "", "MARK %04d", round*10+9)
	}
	closeBus(t, b)
	files := []string{path}
	for _, f := range readArchives(t, archives) {
		files = append(files, filepath.Join(archives, f.name))
	}
	for _, name := range files {
		ms := markers(strings.Join(fileLines(t, name), "\n"))
		// Every file holds whole groups: five context records then the error.
		if len(ms)%6 != 0 {
			t.Fatalf("%s holds a split group: %v", name, ms)
		}
		for i := 0; i < len(ms); i += 6 {
			if ms[i+5]%10 != 9 || ms[i] != ms[i+5]-9 {
				t.Fatalf("%s group %v is not context+error", name, ms[i:i+6])
			}
		}
	}
}

func TestCriticalfWritesContextAndSyncs(t *testing.T) {
	b, _, path := contextBus(t, Options{})
	synced := make(chan string, 1)
	b.file.afterSync = func() {
		data, _ := os.ReadFile(path)
		synced <- string(data)
	}
	b.Infof("watchdog", "", "MARK 0001")
	b.Criticalf("watchdog", "", "MARK 0002 stopping keepalive")
	select {
	case data := <-synced:
		if got := fmt.Sprint(markers(data)); got != fmt.Sprint([]int{1, 2}) {
			t.Fatalf("fsync ran before the critical record was written: %q", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Criticalf did not fsync")
	}
	closeBus(t, b)
	// After Close the critical path is memory-only: it must not block or
	// touch a closed file.
	b.Criticalf("watchdog", "", "MARK 0003 after close")
	if snap := b.Snapshot(""); len(snap) == 0 || !strings.Contains(snap[len(snap)-1].Message, "MARK 0003") {
		t.Fatalf("post-Close critical record missing from the ring: %v", snap)
	}
}

// A full ordinary queue must not drop or delay the watchdog's last record.
// The writer is held inside the first ordinary record while the queue fills;
// the critical record lands on its own bounded path, and once released the
// writer must write every record accepted before it, then the critical record,
// then fsync.
func TestCriticalfBarrierOnFullOrdinaryQueue(t *testing.T) {
	b, _, path := contextBus(t, Options{fileQueue: 4, ErrorContext: -1})
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	b.file.beforeWrite = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	synced := make(chan string, 1)
	b.file.afterSync = func() {
		data, _ := os.ReadFile(path)
		synced <- string(data)
	}

	b.Errorf("test", "", "MARK 0000 first")
	<-entered
	for i := 1; i <= cap(b.file.queue); i++ {
		b.Errorf("test", "", "MARK %04d waiting", i)
	}
	if got, want := len(b.file.queue), cap(b.file.queue); got != want {
		t.Fatalf("ordinary queue holds %d records, want it full with %d", got, want)
	}
	b.Criticalf("watchdog", "", "MARK 0005 stopping keepalive")
	if got := len(b.file.critical); got != 1 {
		t.Fatalf("critical queue holds %d records, want the watchdog record", got)
	}
	if got := b.file.dropped.Load(); got != 0 {
		t.Fatalf("critical handoff counted %d ordinary drops", got)
	}

	// Release only after the critical record is queued: the writer's priority
	// check must find it before draining the full ordinary queue.
	close(release)
	select {
	case data := <-synced:
		if got := fmt.Sprint(markers(data)); got != fmt.Sprint([]int{0, 1, 2, 3, 4, 5}) {
			t.Fatalf("file at fsync = %s, want the accepted prefix then the critical record", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the critical record was never fsynced")
	}
	closeBus(t, b)
}
