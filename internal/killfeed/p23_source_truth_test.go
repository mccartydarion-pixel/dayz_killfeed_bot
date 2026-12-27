package killfeed

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Phase 2.3 section 4B: what counts as the log advancing, and what a shorter answer of the
// provider does to the read position.

// shortReads serves the first n bytes of a file for the next reads, as a mount that is behind does.
type shortReads struct {
	*scenarioSource
	reads, bytes int
}

func (s *shortReads) ReadLog(ctx context.Context, svc, p string) ([]byte, error) {
	c, err := s.scenarioSource.ReadLog(ctx, svc, p)
	if err == nil && s.reads > 0 && s.bytes <= len(c) {
		s.reads--
		return c[:s.bytes], nil
	}
	return c, err
}

// stall makes the log look unchanged for d, with the next direct probe due.
func (s *scenario) stall(d time.Duration) {
	s.e.lastLogChange = time.Now().Add(-d)
	s.e.lastStaleProbeAt = time.Time{}
}

func (s *scenario) stateWithPlayers() string {
	h := s.e.SourceHealth()
	h.OnlinePlayers = 3
	st, _ := ClassifyADMSourceHealth(h, time.Now())
	return st
}

// The log ends in the middle of a line, as it does when the game flushes a buffer. A direct probe
// that finds the same half line again has found nothing: the source is still not advancing.
func TestP23ProbeOfTheSameHalfLineIsNotARecovery(t *testing.T) {
	s := newScenario(t)
	line := scenarioKill("12:20:01", "split")
	s.write(line[:len(line)/2])
	s.poll()
	s.stall(6 * time.Minute)
	changed := s.e.lastLogChange
	reads := s.src.readCount(s.path)
	s.poll()
	if s.src.readCount(s.path) != reads+1 {
		t.Fatal("the probe reads the log directly")
	}
	if !s.e.lastLogChange.Equal(changed) {
		t.Fatalf("no byte was added, yet the last change moved from %s ago to %s ago", time.Since(changed).Round(time.Second), time.Since(s.e.lastLogChange).Round(time.Second))
	}
	if st := s.stateWithPlayers(); st != ADMSourceLagging {
		t.Fatalf("players online and nothing new: %s", st)
	}

	// More of the line, still incomplete and still not in the listing: that is new bytes.
	s.src.smu.Lock()
	s.src.listedSize[s.path] = int64(len(s.content))
	s.src.smu.Unlock()
	mod := s.mod
	s.content += line[len(line)/2 : len(line)-5]
	s.src.put(s.path, s.content, mod)
	s.e.lastStaleProbeAt = time.Time{}
	s.poll()
	if st := s.stateWithPlayers(); st != ADMHealthy {
		t.Fatalf("the log grew: %s", st)
	}
	s.wantKills("half a line")
	s.write(line[len(line)-5:])
	s.poll()
	s.wantKills("the whole line", "split")
}

// A newer modified time over the same bytes is not the log advancing either.
func TestP23TouchedLogWithTheSameBytesIsNotARecovery(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "one"))
	s.poll()
	s.stall(6 * time.Minute)
	s.e.lastStaleProbeAt = time.Now()
	s.mod = s.mod.Add(time.Minute)
	s.src.put(s.path, s.content, s.mod)
	s.poll()
	if st := s.stateWithPlayers(); st != ADMSourceLagging {
		t.Fatalf("the same bytes under a newer modified time: %s", st)
	}
	s.write(scenarioKill("12:21:01", "two"))
	s.poll()
	if st := s.stateWithPlayers(); st != ADMHealthy {
		t.Fatalf("a new line: %s", st)
	}
	s.wantKills("both lines", "one", "two")
}

// The provider answers one download with an older, shorter copy of the same boot's log. The read
// position stays, nothing is delivered again and the lines that follow are delivered once.
func TestP23ShorterCopyKeepsTheReadPosition(t *testing.T) {
	s := newScenario(t)
	src := &shortReads{scenarioSource: s.src}
	s.e.client = src
	header := len(s.content)
	s.write(scenarioKill("12:20:01", "one") + scenarioKill("12:20:05", "two"))
	s.poll()
	s.wantKills("first read", "one", "two")
	at := s.e.tracker.LastByteOffset

	src.reads, src.bytes = 1, header+len(scenarioKill("12:20:01", "one"))
	s.write(scenarioKill("12:21:01", "three"))
	s.poll()
	if got := s.e.tracker.LastByteOffset; got != at {
		t.Fatalf("an older copy moved the read position from %d to %d", at, got)
	}
	reads := s.src.readCount(s.path)
	s.poll()
	if got := s.src.readCount(s.path); got != reads {
		t.Fatalf("a copy that was behind a moment ago is not downloaded again on every poll: %d reads", got-reads)
	}
	s.e.shortCopy.retryAt = time.Time{}
	for i := 0; i < 3; i++ {
		s.poll()
	}
	s.wantKills("after the short answer", "one", "two", "three")
	if got := s.e.tracker.LastByteOffset; got != int64(len(s.content)) {
		t.Fatalf("the read position is at the end of the log: %d of %d", got, len(s.content))
	}
}

// The listing reports less than was already read, and no probe ran before. The file is not
// truncated, so its lines are not processed again.
func TestP23ListingBehindTheReadPositionDoesNotReplayTheLog(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "one") + scenarioKill("12:20:05", "two"))
	s.poll()
	s.wantKills("first read", "one", "two")
	s.src.smu.Lock()
	s.src.listedSize[s.path] = int64(len(s.content) - 40)
	s.src.smu.Unlock()
	lines := s.e.linesDiscovered
	s.poll()
	s.poll()
	if got := s.e.linesDiscovered - lines; got != 0 {
		t.Fatalf("%d lines were processed again because the listing was behind", got)
	}
	s.src.smu.Lock()
	delete(s.src.listedSize, s.path)
	s.src.smu.Unlock()
	s.write(scenarioKill("12:21:01", "three"))
	s.poll()
	s.poll()
	s.wantKills("after the listing caught up", "one", "two", "three")
}

// nextBoot lists a newer boot's log and makes the boot scan due.
func (s *scenario) nextBoot() string {
	next := noftpCfg + "/" + bootBName
	s.src.put(next, quietADM("2026-09-24", "09:17:09")+scenarioKill("09:18:00", "newboot"), s.mod.Add(time.Hour))
	forceScan(s.e, false)
	return next
}

func (s *scenario) onBootB() bool { return s.e.selected != nil && s.e.selected.Name == bootBName }

// The last lines of a boot are often not in the listing yet when the next boot's log appears. They
// are read from the file itself before the switch.
func TestP23LastLinesOfABootAreReadDespiteAStaleListing(t *testing.T) {
	s := newScenario(t)
	s.src.smu.Lock()
	s.src.listedSize[s.path] = int64(len(s.content))
	s.src.smu.Unlock()
	mod := s.mod
	s.content += scenarioKill("09:15:01", "lastline")
	s.src.put(s.path, s.content, mod)
	s.nextBoot()
	for i := 0; i < 4; i++ {
		s.poll()
	}
	if !s.onBootB() {
		t.Fatalf("the newer boot is selected: %+v", s.e.selected)
	}
	s.wantKills("across the restart", "lastline", "newboot")
}

// One failed download at the moment of the switch does not lose the old boot's last lines: the
// switch waits for the next scan. A read that keeps failing cannot hold the new boot for good.
func TestP23SwitchWaitsForTheOldBootsLastLines(t *testing.T) {
	s := newScenario(t)
	s.content += scenarioKill("09:15:01", "lastline")
	s.src.put(s.path, s.content, s.mod)
	next := s.nextBoot()
	if ok, reason := s.e.verifyBootHeader(context.Background(), nitradoFile(next), mustBootStamp(t, next)); !ok {
		t.Fatal(reason)
	}
	s.src.failing(errOverloaded, 1)
	s.poll()
	if s.onBootB() {
		t.Fatal("the switch happened although the old boot's end could not be read")
	}
	for i := 0; i < 4; i++ {
		forceScan(s.e, false)
		s.poll()
	}
	if !s.onBootB() {
		t.Fatalf("the newer boot is selected: %+v", s.e.selected)
	}
	s.wantKills("across the restart", "lastline", "newboot")
}

func TestP23AnUnreadableOldBootHoldsTheSwitchOnlyForAWhile(t *testing.T) {
	s := newScenario(t)
	next := s.nextBoot()
	if ok, reason := s.e.verifyBootHeader(context.Background(), nitradoFile(next), mustBootStamp(t, next)); !ok {
		t.Fatal(reason)
	}
	s.src.failing(errOverloaded, -1)
	s.poll()
	if s.onBootB() {
		t.Fatal("held at first")
	}
	s.e.drainFailingSince = time.Now().Add(-rotationDrainGrace - time.Second)
	forceScan(s.e, false)
	out := captureLogs(t)
	s.poll()
	if !s.onBootB() || len(warnLines(out.String(), "rotation_tail_incomplete")) != 1 {
		t.Fatalf("after the grace the switch happens and says so: %+v\n%s", s.e.selected, out.String())
	}
	s.src.failing(nil, 0)
	s.poll()
	s.poll()
	s.wantKills("the new boot", "newboot")
}

func nitradoFile(p string) nitrado.LogFile {
	return nitrado.LogFile{Name: path.Base(p), Path: p, Directory: path.Dir(p)}
}

func mustBootStamp(t *testing.T, p string) time.Time {
	t.Helper()
	at, ok := admBootStamp(p)
	if !ok {
		t.Fatal(p)
	}
	return at
}

// A log replaced by another one while the listing already shows a larger size: its content says it
// is another file, so it is read from the start instead of from the old position.
func TestP23OtherContentUnderTheSameNameIsReadFromItsStart(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "old1"))
	s.poll()
	s.content = quietADM("2026-09-24", "12:30:00") + scenarioKill("12:30:10", "new1") + scenarioKill("12:30:20", "new2") + scenarioKill("12:30:30", "new3")
	s.mod = s.mod.Add(time.Minute)
	s.src.put(s.path, s.content, s.mod)
	s.poll()
	s.poll()
	s.wantKills("the replacement", "old1", "new1", "new2", "new3")
}

// Right after a process restart nothing is known about the log's start. A body that ends before the
// read position while the listing shows the full size is still an older copy.
func TestP23ShorterCopyRightAfterARestartKeepsTheReadPosition(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "one") + scenarioKill("12:20:05", "two"))
	s.poll()
	at := s.e.tracker.LastByteOffset
	s.e.head = logHead{}
	s.e.client = &shortReads{scenarioSource: s.src, reads: 1, bytes: 200}
	s.write(scenarioKill("12:21:01", "three"))
	s.poll()
	if got := s.e.tracker.LastByteOffset; got != at {
		t.Fatalf("the read position moved from %d to %d", at, got)
	}
	s.e.shortCopy.retryAt = time.Time{}
	s.poll()
	s.wantKills("after it", "one", "two", "three")
}

// A shorter answer that lasts is accepted: reading resumes at its end instead of never again.
func TestP23LastingShorterLogIsAcceptedAfterTheGrace(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "one") + scenarioKill("12:20:05", "two"))
	s.poll()
	s.content = s.content[:len(s.content)-len(scenarioKill("12:20:05", "two"))]
	s.write("")
	s.poll()
	s.e.shortCopy.since = time.Now().Add(-shortCopyGrace)
	s.e.shortCopy.retryAt = time.Time{}
	s.poll()
	if got := s.e.tracker.LastByteOffset; got != int64(len(s.content)) {
		t.Fatalf("reading resumes at %d, want %d", got, len(s.content))
	}
	s.write(scenarioKill("12:22:01", "three"))
	s.poll()
	s.wantKills("after the cut", "one", "two", "three")
}
