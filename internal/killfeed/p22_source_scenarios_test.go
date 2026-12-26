package killfeed

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Phase 2.2 section 6, source health: what the engine does with a quiet log, a stalled one,
// failing reads, repeated bytes, partial lines, truncation, rotation and a restart. In every
// scenario each kill is delivered exactly once and in order.

// scenarioSource is bootFake with reads that can be made to fail and a listing that can report
// a size other than the file's.
type scenarioSource struct {
	*bootFake
	smu        sync.Mutex
	readErr    error
	failReads  int // reads still to fail; -1 fails every read
	listedSize map[string]int64
}

func (s *scenarioSource) failing(err error, n int) {
	s.smu.Lock()
	s.readErr, s.failReads = err, n
	s.smu.Unlock()
}

func (s *scenarioSource) ReadLog(ctx context.Context, svc, p string) ([]byte, error) {
	s.smu.Lock()
	if s.failReads != 0 {
		if s.failReads > 0 {
			s.failReads--
		}
		err := s.readErr
		s.smu.Unlock()
		return nil, err
	}
	s.smu.Unlock()
	return s.bootFake.ReadLog(ctx, svc, p)
}

func (s *scenarioSource) StatFile(ctx context.Context, svc, p string) (*nitrado.LogFile, error) {
	lf, err := s.bootFake.StatFile(ctx, svc, p)
	if err != nil {
		return nil, err
	}
	s.smu.Lock()
	if size, ok := s.listedSize[p]; ok {
		lf.Size = size
	}
	s.smu.Unlock()
	return lf, nil
}

type recordingKillPublisher struct {
	mu      sync.Mutex
	victims []string
}

func (r *recordingKillPublisher) PublishKill(ev *Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := "?"
	if ev != nil && ev.Victim != nil {
		name = ev.Victim.Name
	}
	r.victims = append(r.victims, name)
	return nil
}

func (r *recordingKillPublisher) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.victims...)
}

func scenarioKill(clock, victim string) string {
	return clock + ` | Player "` + victim + `" (DEAD) (id=` + victim + `-id pos=<1.0, 2.0, 3.0>) killed by Player "hunter" (id=hunter-id pos=<4.0, 5.0, 6.0>) with M4-A1 from 62.1978 meters` + "\n"
}

var errOverloaded = &nitrado.RequestError{Op: "read", Kind: nitrado.KindTemporary, StatusCode: http.StatusServiceUnavailable}

// scenario is one server's log, the engine reading it and the kills it delivered.
type scenario struct {
	t       *testing.T
	src     *scenarioSource
	e       *Engine
	pub     *recordingKillPublisher
	path    string
	content string
	mod     time.Time
}

func newScenario(t *testing.T) *scenario {
	t.Helper()
	s := &scenario{t: t, src: &scenarioSource{bootFake: newBootFake(), listedSize: map[string]int64{}}, pub: &recordingKillPublisher{},
		path: noftpCfg + "/" + bootAName, content: quietADM("2026-09-24", "08:08:14"), mod: time.Date(2026, 9, 24, 12, 8, 14, 0, time.UTC)}
	s.src.put(s.path, s.content, s.mod)
	s.e = s.engine()
	for i := 0; i < 3 && (s.e.selected == nil || s.e.tracker.LastByteOffset == 0); i++ {
		s.poll()
	}
	if s.e.selected == nil || s.e.tracker.LastByteOffset != int64(len(s.content)) {
		t.Fatalf("setup: the log is selected and read to its end: %+v", s.e.selected)
	}
	return s
}

func (s *scenario) engine() *Engine {
	e := NewEngine(s.src, "svc", NewADMParser())
	e.SetKillPublisher(s.pub)
	return e
}

// write appends to the log; the listing shows the new size one second later.
func (s *scenario) write(text string) {
	s.content += text
	s.mod = s.mod.Add(time.Second)
	s.src.put(s.path, s.content, s.mod)
}

// poll runs one cycle the way Start does.
func (s *scenario) poll() {
	s.t.Helper()
	err := s.e.PollOnce(context.Background())
	s.e.notePollResult(err)
	s.e.firePollCycle(err)
}

func (s *scenario) wantKills(what string, want ...string) {
	s.t.Helper()
	got := s.pub.got()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		s.t.Fatalf("%s: kills delivered %v, want %v", what, got, want)
	}
}

func (s *scenario) state() string {
	st, _ := ClassifyADMSourceHealth(s.e.SourceHealth(), time.Now())
	return st
}

func TestQuietPeriodIsQuietAndTheNextKillIsDeliveredOnce(t *testing.T) {
	s := newScenario(t)
	reads := s.src.readCount(s.path)
	for i := 0; i < 20; i++ {
		s.poll()
	}
	if got := s.src.readCount(s.path); got != reads {
		t.Fatalf("an unchanged log is not downloaded again: %d reads, want %d", got, reads)
	}
	// Ten minutes without a write, nobody online: quiet, and neither a fault nor a dead worker.
	s.e.lastLogChange = time.Now().Add(-10 * time.Minute)
	s.e.lastStaleProbeAt = time.Now() // the probe has just run; it is exercised in its own tests
	s.poll()
	if st := s.state(); st != ADMQuiet {
		t.Fatalf("a quiet server is QUIET: %s", st)
	}
	s.wantKills("quiet period")
	s.write(scenarioKill("12:20:01", "afterquiet"))
	s.poll()
	s.poll()
	s.wantKills("first kill after the quiet period", "afterquiet")
	if st := s.state(); st != ADMHealthy {
		t.Fatalf("the log advanced: %s", st)
	}
}

func TestStalledSourceWithPlayersOnlineIsLaggingAndRecoversWithoutRepeats(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "before"))
	s.poll()
	s.wantKills("before the stall", "before")

	// Players are online and the provider's file stops advancing for six minutes.
	s.e.lastLogChange = time.Now().Add(-6 * time.Minute)
	s.e.lastStaleProbeAt = time.Now()
	s.poll()
	h := s.e.SourceHealth()
	h.OnlinePlayers = 3
	if st, reason := ClassifyADMSourceHealth(h, time.Now()); st != ADMSourceLagging || !strings.Contains(reason, "players online") {
		t.Fatalf("players online and no new bytes is a lagging source: %s %s", st, reason)
	}
	// The same silence with nobody online is a quiet server, not a fault.
	h.OnlinePlayers = 0
	if st, _ := ClassifyADMSourceHealth(h, time.Now()); st != ADMQuiet {
		t.Fatalf("nobody online: %s", st)
	}

	// The provider catches up with everything written meanwhile.
	s.write(scenarioKill("12:21:01", "during1") + scenarioKill("12:22:01", "during2"))
	for i := 0; i < 3; i++ {
		s.poll()
	}
	s.wantKills("after the stall", "before", "during1", "during2")
}

func TestReadFailureWithAWorkingListingIsATransportFaultNotQuiet(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "held"))
	s.src.failing(errOverloaded, -1)
	for i := 0; i < 4; i++ {
		s.poll()
	}
	h := s.e.SourceHealth()
	if st, reason := ClassifyADMSourceHealth(h, time.Now()); st != ADMTransportError || !strings.Contains(reason, "temporary") {
		t.Fatalf("every download fails while the listing answers: state %s (%s), streak %d; this is a transport fault", st, reason, h.TransportStreak)
	}
	// The same failures on a log that had been silent for ten minutes are still a fault.
	h.LastChangeAt = time.Now().Add(-10 * time.Minute)
	if st, _ := ClassifyADMSourceHealth(h, time.Now()); st != ADMTransportError {
		t.Fatalf("a failing source is never reported as quiet: %s", st)
	}
	s.wantKills("while reads fail")

	s.src.failing(nil, 0)
	s.poll()
	s.wantKills("first working read", "held")
	if h := s.e.SourceHealth(); h.TransportStreak != 0 || len(h.Incidents) != 0 {
		t.Fatalf("a working read ends the fault: %+v", h)
	}
	for i := 0; i < 3; i++ {
		s.poll()
	}
	s.wantKills("after recovery", "held")
}

func TestReadFailureBackoffGrowsAndEndsWithTheFirstWorkingRead(t *testing.T) {
	s := newScenario(t)
	s.e.pollInterval = 2 * time.Second
	s.write(scenarioKill("12:20:01", "held"))
	s.src.failing(errOverloaded, -1)
	var waits []time.Duration
	for i := 0; i < 8; i++ {
		s.poll()
		waits = append(waits, s.e.failureBackoff())
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute, time.Minute}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("a download that keeps failing with 503 is retried with a growing, capped wait: %v, want %v", waits, want)
	}
	s.src.failing(nil, 0)
	s.poll()
	if got := s.e.failureBackoff(); got != 0 {
		t.Fatalf("the first working read ends the backoff: %s", got)
	}
	s.wantKills("after recovery", "held")
}

func TestIntermittentReadFailuresNeitherSkipNorRepeatAKill(t *testing.T) {
	s := newScenario(t)
	var want []string
	for i := 0; i < 12; i++ {
		victim := fmt.Sprintf("v%02d", i)
		want = append(want, victim)
		s.write(scenarioKill(fmt.Sprintf("12:%02d:01", 20+i), victim))
		if i%3 != 2 {
			// Two rounds in three, the next one or two reads fail before one works.
			s.src.failing(fmt.Errorf("seek failed"), 1+i%2)
		}
		for j := 0; j < 4; j++ {
			s.poll()
		}
	}
	s.wantKills("intermittent read failures", want...)
	if s.e.tracker.LastByteOffset != int64(len(s.content)) {
		t.Fatalf("the checkpoint is at the end of the log: %d of %d", s.e.tracker.LastByteOffset, len(s.content))
	}
}

func TestPartialLineIsHeldUntilCompleteAndDeliveredOnce(t *testing.T) {
	s := newScenario(t)
	line := scenarioKill("12:20:01", "split")
	cut := len(line) / 2
	s.write(line[:cut])
	s.poll()
	s.poll()
	s.wantKills("half a line")
	if got := s.e.tracker.LastByteOffset; got != int64(len(s.content)-cut) {
		t.Fatalf("the checkpoint stays at the last complete line: %d, want %d", got, len(s.content)-cut)
	}
	s.write(line[cut:] + scenarioKill("12:20:05", "whole"))
	s.poll()
	s.poll()
	s.wantKills("the rest of the line", "split", "whole")
}

func TestRepeatedBytesAreNotProcessedTwice(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "one") + scenarioKill("12:20:05", "two"))
	s.poll()
	s.wantKills("first read", "one", "two")

	// The provider touches the file without writing: same bytes, a newer modified time.
	s.mod = s.mod.Add(30 * time.Second)
	s.src.put(s.path, s.content, s.mod)
	s.poll()
	s.poll()
	s.wantKills("same bytes, newer modified time", "one", "two")

	// The listing falls behind the bytes already read, then catches up again.
	s.src.smu.Lock()
	s.src.listedSize[s.path] = int64(len(s.content) - 40)
	s.src.smu.Unlock()
	s.e.directSizeHint = directSizeHint{Path: s.path, Size: int64(len(s.content))} // a direct read has seen the full size
	s.mod = s.mod.Add(time.Second)
	s.src.put(s.path, s.content, s.mod)
	s.poll()
	s.poll()
	s.src.smu.Lock()
	delete(s.src.listedSize, s.path)
	s.src.smu.Unlock()
	s.write(scenarioKill("12:21:01", "three"))
	s.poll()
	s.poll()
	s.wantKills("a listing that lagged behind the read position", "one", "two", "three")
}

func TestTruncatedLogIsReadFromItsStartOnce(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "old1") + scenarioKill("12:20:05", "old2"))
	s.poll()
	s.wantKills("before truncation", "old1", "old2")

	// The file is replaced by a shorter one (same name): its lines are new.
	s.content = quietADM("2026-09-24", "12:30:00") + scenarioKill("12:30:10", "new1")
	s.mod = s.mod.Add(time.Minute)
	s.src.put(s.path, s.content, s.mod)
	for i := 0; i < 3; i++ {
		s.poll()
	}
	s.wantKills("after truncation", "old1", "old2", "new1")
}

func TestNewBootIsReadOnceAndTheOldBootIsNotRepeated(t *testing.T) {
	s := newScenario(t)
	s.write(scenarioKill("12:20:01", "old1"))
	s.poll()
	s.wantKills("old boot", "old1")

	next := noftpCfg + "/" + bootBName
	s.src.put(next, quietADM("2026-09-24", "09:17:09")+scenarioKill("09:18:00", "new1"), s.mod.Add(time.Hour))
	forceScan(s.e, false)
	for i := 0; i < 4; i++ {
		s.poll()
	}
	if s.e.selected == nil || s.e.selected.Name != bootBName {
		t.Fatalf("the newer boot is selected: %+v", s.e.selected)
	}
	s.wantKills("after the restart of the game server", "old1", "new1")
	for i := 0; i < 3; i++ {
		forceScan(s.e, false)
		s.poll()
	}
	s.wantKills("later scans", "old1", "new1")
}

func TestRestartResumesAtTheCheckpointWithoutSkippingOrRepeating(t *testing.T) {
	s := newScenario(t)
	store := &sharedCheckpoints{}
	s.e.SetDurableCheckpoint(store, 7, 9)
	s.write(scenarioKill("12:20:01", "seen"))
	s.poll()
	s.wantKills("first process", "seen")

	// The process stops. A kill is written while nothing is reading.
	s.write(scenarioKill("12:25:01", "whiledown"))
	s.e = s.engine()
	s.e.SetDurableCheckpoint(store, 7, 9)
	for i := 0; i < 4; i++ {
		s.poll()
	}
	s.wantKills("second process", "seen", "whiledown")
	s.write(scenarioKill("12:26:01", "live"))
	s.poll()
	s.poll()
	s.wantKills("second process, live", "seen", "whiledown", "live")
}

// captureLevel records the default logger's output from the given level up.
func captureLevel(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func warnLines(out, event string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "event="+event+" ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestALastingReadFaultIsOneWarningNotOnePerPoll(t *testing.T) {
	s := newScenario(t)
	buf := captureLevel(t, slog.LevelInfo)
	s.write(scenarioKill("12:20:01", "held"))
	s.src.failing(errOverloaded, -1)
	for i := 0; i < 12; i++ {
		s.poll()
	}
	if got := warnLines(buf.String(), "download_failed"); len(got) != 1 {
		t.Fatalf("twelve failed downloads of one fault are one warning, got %d:\n%s", len(got), strings.Join(got, "\n"))
	}
	if strings.Contains(buf.String(), "/games/") {
		t.Fatalf("no provider path in the log:\n%s", buf.String())
	}
}
