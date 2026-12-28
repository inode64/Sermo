package checks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

const logTestMatch = "OpenTelemetry: [error] Export failure: cURL error 28: Connection timed out after 10002 milliseconds\n"

// logFixture is a log file under a temp dir plus a movable clock, so a test
// drives cycles without sleeping.
type logFixture struct {
	t     *testing.T
	dir   string
	path  string
	now   time.Time
	check logCheck
}

func newLogFixture(t *testing.T, pattern string, op string, value float64, window time.Duration) *logFixture {
	t.Helper()
	f := &logFixture{t: t, dir: t.TempDir(), now: time.Unix(1_700_000_000, 0)}
	f.path = filepath.Join(f.dir, "worker_err.log")
	f.write("boot line\n")
	f.check = logCheck{
		name:      "l",
		condition: true,
		path:      pattern,
		regex:     regexp.MustCompile(`cURL error 28`),
		op:        op,
		value:     value,
		window:    window,
		clock:     func() time.Time { return f.now },
		state:     newLogState(),
	}
	if pattern == "" {
		f.check.path = f.path
	}
	return f
}

func (f *logFixture) write(s string) {
	f.t.Helper()
	if err := os.WriteFile(f.path, []byte(s), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *logFixture) append(s string) {
	f.t.Helper()
	fh, err := os.OpenFile(f.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer fh.Close()
	if _, err := fh.WriteString(s); err != nil {
		f.t.Fatal(err)
	}
}

func (f *logFixture) run() Result {
	f.t.Helper()
	return f.check.Run(context.Background())
}

func (f *logFixture) count(res Result) int {
	f.t.Helper()
	n, ok := res.Data[DataKeyCount].(int)
	if !ok {
		f.t.Fatalf("result %+v has no integer count", res)
	}
	return n
}

func TestLogFirstRunBaselinesAtEOF(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.append(logTestMatch + logTestMatch)
	res := f.run()
	if res.OK || f.count(res) != 0 {
		t.Fatalf("first run = %+v, want 0 matches (existing lines are history, not news) so the condition does not hold", res)
	}
}

func TestLogCountsAppendedMatchesWithinWindow(t *testing.T) {
	f := newLogFixture(t, "", ">", 2, 5*time.Minute)
	f.run()
	f.now = f.now.Add(30 * time.Second)
	f.append(logTestMatch + "plain line\n" + logTestMatch + "another plain line\n" + logTestMatch)
	res := f.run()
	if !res.OK || f.count(res) != 3 {
		t.Fatalf("after 3 matching lines = %+v, want 3 matches and the condition (> 2) to hold", res)
	}
	if !strings.Contains(res.Message, "3 line(s) matching") {
		t.Fatalf("message %q should state the match count", res.Message)
	}
	f.now = f.now.Add(6 * time.Minute)
	res = f.run()
	if res.OK || f.count(res) != 0 {
		t.Fatalf("after the window elapsed = %+v, want 0 matches and the condition released", res)
	}
}

func TestLogNamesWhatNamedGroupsCaptured(t *testing.T) {
	// The kernel line systemd-coredump logs for every crash on a host it does
	// not manage: the named groups say which process fell and how.
	const crash = "Nov 13 21:34:44 kvm kernel: systemd-coredump[3090600]: Process 3090597 (%s) of user 8 terminated abnormally with signal %s, processing...\n"
	f := newLogFixture(t, "", ">", 0, time.Hour)
	f.check.regex = regexp.MustCompile(`systemd-coredump\[[0-9]+\]: Process [0-9]+ \((?P<process>[^)]*)\) of user [0-9]+ terminated abnormally with signal (?P<signal>[^,]+)`)
	f.run()
	f.now = f.now.Add(30 * time.Second)
	f.append(fmt.Sprintf(crash, "imap", "6/ABRT") + "plain line\n" + fmt.Sprintf(crash, "imap", "6/ABRT"))
	f.run()
	f.now = f.now.Add(30 * time.Second)
	f.append(fmt.Sprintf(crash, "guacd", "11/SEGV"))
	res := f.run()
	const want = "; process=imap signal=6/ABRT (2), process=guacd signal=11/SEGV (1)"
	if !res.OK || f.count(res) != 3 || !strings.HasSuffix(res.Message, want) {
		t.Fatalf("crashes = %+v, want 3 matches and a message ending %q", res, want)
	}
	// What the window still counts it still names; once it expires, nothing.
	f.now = f.now.Add(30 * time.Minute)
	if res = f.run(); !strings.HasSuffix(res.Message, want) {
		t.Fatalf("within the window, message = %q, want it to keep naming the crashes", res.Message)
	}
	f.now = f.now.Add(2 * time.Hour)
	if res = f.run(); res.OK || strings.Contains(res.Message, "process=") {
		t.Fatalf("after the window = %+v, want no match and no name", res)
	}

	// A burst lists the first labels and counts the rest.
	for i := range maxLogCaptureLabels + 2 {
		f.append(fmt.Sprintf(crash, fmt.Sprintf("worker%d", i), "6/ABRT"))
	}
	f.now = f.now.Add(30 * time.Second)
	if res = f.run(); !strings.HasSuffix(res.Message, "process=worker4 signal=6/ABRT (1), +2 more") {
		t.Fatalf("burst message = %q, want five labels and the rest counted", res.Message)
	}
}

func TestLogWithoutNamedGroupsKeepsItsMessage(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.check.regex = regexp.MustCompile(`cURL error (28)`)
	f.run()
	f.now = f.now.Add(30 * time.Second)
	f.append(logTestMatch)
	res := f.run()
	if !res.OK || strings.Contains(res.Message, ";") {
		t.Fatalf("unnamed group = %+v, want the bare count message", res)
	}
}

func TestLogPartialLineIsCountedNextCycle(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.run()
	f.append("OpenTelemetry: [error] cURL error")
	if res := f.run(); f.count(res) != 0 {
		t.Fatalf("half a line = %+v, want 0 (no newline yet)", res)
	}
	f.append(" 28: Connection timed out\n")
	if res := f.run(); f.count(res) != 1 {
		t.Fatalf("completed line = %+v, want 1", res)
	}
}

func TestLogConsumesOnlyCompleteLinesInAMixedRead(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.run()
	const partial = "cURL error 28"
	const chunk = "\n" + logTestMatch + partial
	f.append(chunk)
	if res := f.run(); f.count(res) != 1 || res.Data[DataKeyBytesRead] != int64(len(chunk)) {
		t.Fatalf("mixed read = %+v, want one match and the full read charged", res)
	}
	f.append("\n")
	if res := f.run(); f.count(res) != 2 || res.Data[DataKeyBytesRead] != int64(len(partial)+1) {
		t.Fatalf("next read = %+v, want only the completed tail read again", res)
	}
}

func TestLogRotationByRenameReadsNewFileFromStart(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.append(logTestMatch)
	f.run()
	if err := os.Rename(f.path, f.path+"-1"); err != nil {
		t.Fatal(err)
	}
	f.write(logTestMatch + logTestMatch)
	res := f.run()
	if f.count(res) != 2 {
		t.Fatalf("after rename rotation = %+v, want the 2 lines of the new file", res)
	}
}

func TestLogRotationKeepsUnreadLines(t *testing.T) {
	for _, pattern := range []string{"worker_err.log", "worker_err.log*"} {
		t.Run(pattern, func(t *testing.T) {
			f := newLogFixture(t, "", ">", 0, time.Minute)
			f.check.path = filepath.Join(f.dir, pattern)
			f.append(logTestMatch)
			f.run()
			f.append(logTestMatch)
			if err := os.Rename(f.path, f.path+".1"); err != nil {
				t.Fatal(err)
			}
			f.write(logTestMatch)
			for range 2 {
				if got := f.count(f.run()); got != 2 {
					t.Fatalf("count = %d, want one unread line from each inode", got)
				}
			}
		})
	}
}

// logrotate's compress frees the inode of the rotated log, and the next file
// created in that directory may get it: its lines are not the log's.
func TestLogRotationIgnoresAFileThatReusedTheInode(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.append(strings.Repeat("old line\n", 50))
	f.run()
	other := filepath.Join(f.dir, "other.log")
	if err := os.Rename(f.path, other); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(logTestMatch), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("boot line\n")
	if res := f.run(); f.count(res) != 0 || res.Data[DataKeyTruncated] != true {
		t.Fatalf("count = %d truncated = %v, want 0 from the other file and the gap reported", f.count(res), res.Data[DataKeyTruncated])
	}
}

func TestLogTruncationReadsFromZero(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.append(logTestMatch + logTestMatch + logTestMatch)
	f.run()
	f.write(logTestMatch)
	res := f.run()
	if f.count(res) != 1 {
		t.Fatalf("after truncation = %+v, want the 1 line written since", res)
	}
}

func TestLogReadBudgetTruncates(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.run()
	f.check.budget = int64(len(logTestMatch)*2 + 5)
	f.append(strings.Repeat(logTestMatch, 10))
	res := f.run()
	if f.count(res) != 2 {
		t.Fatalf("budgeted read = %+v, want the 2 whole lines that fit", res)
	}
	if truncated, _ := res.Data[DataKeyTruncated].(bool); !truncated {
		t.Fatalf("budgeted read = %+v, want truncated=true", res)
	}
	if res = f.run(); f.count(res) != 2 {
		t.Fatalf("next cycle = %+v, want the skipped remainder not re-read (count stays at 2 in window)", res)
	}
}

func TestLogWindowRemainsIncompleteUntilGapExpires(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.check.budget = 4
	f.run()
	f.append("ok!\n" + logTestMatch)
	f.run()
	f.now = f.now.Add(time.Minute)
	if res := f.run(); f.count(res) != 0 || res.Data[DataKeyTruncated] != true || !strings.Contains(res.Message, "lower bound") {
		t.Fatalf("skipped match still falls in the window: %+v", res)
	}
	f.now = f.now.Add(time.Nanosecond)
	if res := f.run(); res.Data[DataKeyTruncated] != false || strings.Contains(res.Message, "lower bound") {
		t.Fatalf("expired gap still marks a clean window incomplete: %+v", res)
	}
}

func TestLogGlobSumsAcrossFilesAndDropsVanished(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.check.path = filepath.Join(f.dir, "*_err.log")
	other := filepath.Join(f.dir, "second_err.log")
	if err := os.WriteFile(other, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.append(logTestMatch)
	appendTo(t, other, logTestMatch+logTestMatch)
	res := f.run()
	if f.count(res) != 3 {
		t.Fatalf("two files = %+v, want 3 matches summed", res)
	}
	if files, _ := res.Data[DataKeyFiles].(int); files != 2 {
		t.Fatalf("two files = %+v, want files=2", res)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(6 * time.Minute)
	res = f.run()
	if files, _ := res.Data[DataKeyFiles].(int); files != 1 || f.count(res) != 0 {
		t.Fatalf("after one file vanished = %+v, want files=1 and 0 matches", res)
	}
	if err := os.WriteFile(other, []byte(logTestMatch), 0o600); err != nil {
		t.Fatal(err)
	}
	if res = f.run(); f.count(res) != 1 {
		t.Fatalf("a file that appears later = %+v, want its lines read from the start", res)
	}
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if _, err := fh.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestLogMissingFileUnavailable(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, 5*time.Minute)
	f.check.path = filepath.Join(f.dir, "absent.log")
	res := f.run()
	if res.OK || !res.Unavailable {
		t.Fatalf("missing file = %+v, want unavailable", res)
	}
}

func TestLogCreatedAfterTheFirstCycleIsReadFromItsStart(t *testing.T) {
	for _, pattern := range []string{"worker_err.log", "*_err.log"} {
		t.Run(pattern, func(t *testing.T) {
			f := newLogFixture(t, "", ">", 0, time.Hour)
			f.check.path = filepath.Join(f.dir, pattern)
			if err := os.Remove(f.path); err != nil {
				t.Fatal(err)
			}
			if res := f.run(); !res.Unavailable {
				t.Fatalf("absent log = %+v, want unavailable", res)
			}
			f.write(logTestMatch + logTestMatch)
			if res := f.run(); f.count(res) != 2 {
				t.Fatalf("log created since = %+v, want its 2 lines", res)
			}
		})
	}
}

// A missing directory may be a filesystem that is not mounted yet, so what the
// log holds when it appears is history.
func TestLogInADirectoryThatAppearsBaselinesAtEOF(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Hour)
	dir := filepath.Join(f.dir, "volume")
	f.path = filepath.Join(dir, "worker_err.log")
	f.check.path = f.path
	if res := f.run(); !res.Unavailable {
		t.Fatalf("absent directory = %+v, want unavailable", res)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.write(logTestMatch)
	if res := f.run(); f.count(res) != 0 {
		t.Fatalf("log of a directory that appeared = %+v, want its lines taken as history", res)
	}
}

// Silence is a finding only once the whole window was followed: the line a
// heartbeat expects may have been written just before the daemon started.
func TestLogSilenceNeedsTheWholeWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		condition bool
		op        string
	}{
		{"condition", true, "<"},
		{"health", false, ">="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLogFixture(t, "", tc.op, 1, time.Hour)
			f.check.condition = tc.condition
			for range 2 {
				if res := f.run(); !res.Skipped || res.OK || f.count(res) != 0 {
					t.Fatalf("silence before the window was followed = %+v, want no verdict", res)
				}
				f.now = f.now.Add(30 * time.Minute)
			}
			if res := f.run(); res.Observation() != ObservationFailing {
				t.Fatalf("silence through the whole window = %+v, want a finding", res)
			}
			f.append(logTestMatch)
			if res := f.run(); res.Observation() != ObservationHealthy {
				t.Fatalf("the expected line = %+v, want no finding", res)
			}
		})
	}
	t.Run("silence that is healthy", func(t *testing.T) {
		f := newLogFixture(t, "", "==", 0, time.Hour)
		f.check.condition = false
		if res := f.run(); !res.OK || res.Skipped {
			t.Fatalf("first cycle = %+v, want healthy at once", res)
		}
	})
}

func TestBuildLogCheck(t *testing.T) {
	dir := t.TempDir()
	good := map[string]any{
		"type": "log", "path": filepath.Join(dir, "*_err.log"), "regex": "cURL error 28",
		"count": map[string]any{"op": ">", "value": 3}, "within": "5m",
	}
	built, warns := Build(map[string]any{"l": good}, Deps{DefaultTimeout: time.Second})
	if len(warns) > 0 || len(built) != 1 {
		t.Fatalf("build = %d checks, warns %v", len(built), warns)
	}
	lc, ok := unguarded(built[0].Check).(logCheck)
	if !ok {
		t.Fatalf("built %T, want logCheck", built[0].Check)
	}
	if lc.op != ">" || lc.value != 3 || lc.window != 5*time.Minute || lc.state == nil {
		t.Fatalf("built check = %+v", lc)
	}

	rejects := map[string]map[string]any{
		"relative path":  {"path": "logs/x.log", "regex": "a", "count": map[string]any{"op": ">", "value": 1}, "within": "1m"},
		"missing regex":  {"path": "/var/log/x.log", "count": map[string]any{"op": ">", "value": 1}, "within": "1m"},
		"invalid regex":  {"path": "/var/log/x.log", "regex": "(", "count": map[string]any{"op": ">", "value": 1}, "within": "1m"},
		"missing count":  {"path": "/var/log/x.log", "regex": "a", "within": "1m"},
		"bad op":         {"path": "/var/log/x.log", "regex": "a", "count": map[string]any{"op": "~", "value": 1}, "within": "1m"},
		"missing within": {"path": "/var/log/x.log", "regex": "a", "count": map[string]any{"op": ">", "value": 1}},
	}
	for name, entry := range rejects {
		t.Run(name, func(t *testing.T) {
			entry["type"] = "log"
			_, warns := Build(map[string]any{"l": entry}, Deps{DefaultTimeout: time.Second})
			if len(warns) == 0 {
				t.Fatal("expected a build warning")
			}
		})
	}
}

func TestLogCountsNewMatchesAfterWindowGap(t *testing.T) {
	for _, gap := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute} {
		t.Run(gap.String(), func(t *testing.T) {
			f := newLogFixture(t, "", ">", 0, time.Minute)
			f.run()
			f.now = f.now.Add(gap)
			f.append(logTestMatch)
			if result := f.run(); f.count(result) != 1 || !result.OK {
				t.Fatalf("new batch after %s: %+v", gap, result)
			}
			f.now = f.now.Add(time.Minute - time.Second)
			if result := f.run(); f.count(result) != 1 {
				t.Fatalf("batch expired before its window: %+v", result)
			}
			f.now = f.now.Add(2 * time.Second)
			if result := f.run(); f.count(result) != 0 {
				t.Fatalf("batch did not expire: %+v", result)
			}
		})
	}
}

func TestLogWindowExpiresBatchesIndependently(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.run()
	f.now = f.now.Add(30 * time.Second)
	f.append(logTestMatch)
	f.run()
	f.now = f.now.Add(31 * time.Second)
	f.append(logTestMatch)
	if result := f.run(); f.count(result) != 2 {
		t.Fatalf("both batches are in window: %+v", result)
	}
	f.now = f.now.Add(30 * time.Second)
	if result := f.run(); f.count(result) != 1 {
		t.Fatalf("only the oldest batch should expire: %+v", result)
	}
}

func TestLogPartialLineConsumesReadBudgetAcrossFiles(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.check.path = filepath.Join(f.dir, "*.log")
	other := filepath.Join(f.dir, "z.log")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.check.budget = 8
	f.append("abcdefgh")
	appendTo(t, other, logTestMatch)
	result := f.run()
	if f.count(result) != 0 || result.Data[DataKeyBytesRead] != int64(8) || result.Data[DataKeyTruncated] != true {
		t.Fatalf("partial line must exhaust the budget before reading z.log: %+v", result)
	}
}

func TestLogRejectsNonRegularFilesWithoutWaiting(t *testing.T) {
	for _, kind := range []string{"fifo", "symlink to fifo", "directory"} {
		t.Run(kind, func(t *testing.T) {
			f := newLogFixture(t, "", ">", 0, time.Minute)
			path := filepath.Join(f.dir, "pipe")
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink to fifo":
				link := filepath.Join(f.dir, "link")
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				f.check.path = link
			case "directory":
				f.check.path = f.dir
			default:
				f.check.path = path
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			done := make(chan Result, 1)
			go func() { done <- f.check.Run(ctx) }()
			select {
			case result := <-done:
				if !result.Unavailable || !strings.Contains(result.Message, "not a regular file") {
					t.Fatalf("non-regular log: %+v", result)
				}
			case <-time.After(time.Second):
				// Release a regressed blocking open before failing; never leave a reader.
				release, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer release.Close()
				<-done
				t.Fatal("log check waited for a FIFO writer despite its timeout")
			}
		})
	}
}

func TestLogCancelledCycleKeepsUnreadMatches(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.run()
	f.append(logTestMatch)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if result := f.check.Run(ctx); !result.Unavailable {
		t.Fatalf("cancelled cycle: %+v", result)
	}
	if result := f.run(); f.count(result) != 1 {
		t.Fatalf("cancelled cycle consumed new matches: %+v", result)
	}
}

func TestLogPreservesMatchesWhenLaterFileIsUnavailable(t *testing.T) {
	f := newLogFixture(t, "", ">", 0, time.Minute)
	f.check.path = filepath.Join(f.dir, "*.log")
	other := filepath.Join(f.dir, "z.log")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.run()
	f.append(logTestMatch)
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.dir, "absent"), other); err != nil {
		t.Fatal(err)
	}
	if result := f.run(); !result.Unavailable {
		t.Fatalf("broken symlink should be unavailable: %+v", result)
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if result := f.run(); f.count(result) != 1 {
		t.Fatalf("earlier file's matches were lost: %+v", result)
	}
}
