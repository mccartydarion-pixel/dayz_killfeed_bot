//go:build integration

package repository

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/livesync"
	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

// Phase 2.3 section 4A: the live sync watcher against real PostgreSQL. A fake provider serves the
// files; the store is the real repository, wrapped only to count what the watcher sends it.

const (
	p23Dir     = "/games/svc_p23/noftp/dayzps/config"
	p23Root    = "/games/svc_p23/ftproot"
	p23ADM     = p23Dir + "/DayZServer_PS4_x64_2026-12-27_04-15-07.ADM"
	p23RPTPath = p23Dir + "/DayZServer_PS4_x64_2026-12-27_04-15-07.RPT"
	p23RPTFile = "dayzps/config/DayZServer_PS4_x64_2026-12-27_04-15-07.RPT"
	p23Restart = p23Root + "/restart.log"
)

// p23RPT(n) has n clocked lines after three header records (exe timestamp, start time, version).

// p23Remote is a provider that serves in-memory files. serveShort makes the next n reads of a
// path answer with only its first k bytes, as a lagging copy of the same file would.
type p23Remote struct {
	mu    sync.Mutex
	files map[string][]byte
	short map[string][2]int // path -> {reads left, bytes served}
	reads map[string]int
}

func newP23Remote() *p23Remote {
	return &p23Remote{files: map[string][]byte{}, short: map[string][2]int{}, reads: map[string]int{}}
}

func (f *p23Remote) set(p string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = append([]byte(nil), content...)
}

func (f *p23Remote) appendTo(p string, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = append(append([]byte(nil), f.files[p]...), content...)
}

func (f *p23Remote) size(p string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.files[p]))
}

func (f *p23Remote) serveShort(p string, reads, bytes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.short[p] = [2]int{reads, bytes}
}

func (f *p23Remote) shortLeft(p string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.short[p][0]
}

func (f *p23Remote) ListLogs(context.Context, string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []nitrado.LogFile
	for p, c := range f.files {
		if strings.HasSuffix(p, ".ADM") {
			out = append(out, nitrado.LogFile{Name: path.Base(p), Path: p, Directory: path.Dir(p), Size: int64(len(c))})
		}
	}
	return out, nil
}

func (f *p23Remote) ListDir(_ context.Context, _ string, dir string) ([]nitrado.LogFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []nitrado.LogFile
	for p, c := range f.files {
		if path.Dir(p) == dir {
			out = append(out, nitrado.LogFile{Name: path.Base(p), Path: p, Directory: dir, Size: int64(len(c))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *p23Remote) ReadLog(_ context.Context, _ string, p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.files[p]
	if !ok {
		return nil, errors.New("not found")
	}
	f.reads[p]++
	if s := f.short[p]; s[0] > 0 && s[1] <= len(c) {
		f.short[p] = [2]int{s[0] - 1, s[1]}
		c = c[:s[1]]
	}
	return append([]byte(nil), c...), nil
}

// p23Store counts what a watcher hands to the real repository. loseReply makes the next n commits
// succeed in the database but report an error, as a commit whose answer never arrived would.
type p23Store struct {
	*LiveSyncRepository
	mu        sync.Mutex
	commits   int
	rowsSent  int
	inserted  int
	loseReply int
}

func (s *p23Store) CommitSource(ctx context.Context, guildID, serverID int64, src livesync.SourceState, recs []livesync.StoredRecord) (int, error) {
	n, err := s.LiveSyncRepository.CommitSource(ctx, guildID, serverID, src, recs)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits++
	s.rowsSent += len(recs)
	if err == nil {
		s.inserted += n
		if s.loseReply > 0 {
			s.loseReply--
			return 0, errors.New("commit reply lost")
		}
	}
	return n, err
}

func (s *p23Store) counts() (commits, rowsSent, inserted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commits, s.rowsSent, s.inserted
}

func p23Config(w *locationWorld, families ...string) livesync.Config {
	cfg := livesync.Config{GuildID: w.guildID, ServerID: w.serverID, ServiceID: "svc_p23",
		ListEvery: 10 * time.Millisecond, Tick: 5 * time.Millisecond, OpTimeout: 5 * time.Second,
		MaxBackoff: 60 * time.Millisecond, HealthLogEvery: time.Hour}
	for _, f := range families {
		cfg.Policies = append(cfg.Policies, livesync.FamilyPolicy{Family: f, ProbeEvery: 25 * time.Millisecond})
	}
	return cfg
}

func p23Start(sup *livesync.Supervisor) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); sup.Run(ctx) }()
	return func() { cancel(); <-done }
}

func p23Wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func p23Health(sup *livesync.Supervisor, family string) livesync.SourceHealth {
	for _, h := range sup.Snapshot().Sources {
		if h.Family == family {
			return h
		}
	}
	return livesync.SourceHealth{}
}

// p23Stored is the durable state of one source: its checkpoint, its record counter and the rows
// really there.
func p23Stored(t *testing.T, w *locationWorld, family, file string) (checkpoint, counter int64, rows, distinct int) {
	t.Helper()
	ctx := context.Background()
	_ = w.db.Pool.QueryRow(ctx, `SELECT checkpoint_offset, records FROM live_sync_sources WHERE server_id=$1 AND family=$2 AND source_file=$3`,
		w.serverID, family, file).Scan(&checkpoint, &counter)
	if err := w.db.Pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(DISTINCT source_offset::text || '|' || category) FROM live_sync_records WHERE server_id=$1 AND family=$2 AND source_file=$3`,
		w.serverID, family, file).Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	return
}

// A probe that finds no new bytes has nothing durable to add. It must not open a transaction and
// rewrite the checkpoint row on every read.
func TestP23WatcherIdleReadsDoNotWriteEveryProbe(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := p23RPT(40)
	remote.set(p23RPTPath, content)
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, store, nil)
	stop := p23Start(sup)
	p23Wait(t, "the first read", func() bool { return p23Health(sup, livesync.FamilyRPT).Reads >= 1 })
	first, _, _ := store.counts()
	p23Wait(t, "30 further reads", func() bool { return p23Health(sup, livesync.FamilyRPT).Reads >= 31 })
	stop()
	commits, rowsSent, inserted := store.counts()
	reads := p23Health(sup, livesync.FamilyRPT).Reads
	t.Logf("reads=%d commits=%d (first read: %d) rows sent=%d inserted=%d", reads, commits, first, rowsSent, inserted)
	if rowsSent != 43 || inserted != 43 {
		t.Fatalf("the file's 43 records are sent once: sent=%d inserted=%d", rowsSent, inserted)
	}
	if extra := commits - first; extra > 1 {
		t.Fatalf("%d reads with nothing new wrote the checkpoint %d times", reads-1, extra)
	}
	cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
	if cp != int64(len(content)) || counter != 43 || rows != 43 || distinct != 43 {
		t.Fatalf("durable state: checkpoint=%d (file %d) counter=%d rows=%d distinct=%d", cp, len(content), counter, rows, distinct)
	}
	h := p23Health(sup, livesync.FamilyRPT)
	if h.LastReadAt == nil || time.Since(*h.LastReadAt) > 5*time.Second || h.Checkpoint != int64(len(content)) {
		t.Fatalf("the health view still follows every read: %+v", h)
	}
}

// The provider answers once with an older, shorter copy of the same file. That is not a replaced
// file: nothing is sent again, the checkpoint stays, and the next line is stored once.
func TestP23WatcherShorterCopyOfTheSameFileSendsNothingAgain(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := p23RPT(600)
	remote.set(p23RPTPath, content)
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, store, nil)
	stop := p23Start(sup)
	defer stop()
	p23Wait(t, "the first read", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == int64(len(content))
	})
	_, sentBefore, _ := store.counts()
	shortAt := strings.LastIndex(string(content[:len(content)/2]), "\n") + 1
	remote.serveShort(p23RPTPath, 3, shortAt)
	p23Wait(t, "the three short answers", func() bool { return remote.shortLeft(p23RPTPath) == 0 })
	readsThen := p23Health(sup, livesync.FamilyRPT).Reads
	p23Wait(t, "two complete reads after them", func() bool { return p23Health(sup, livesync.FamilyRPT).Reads >= readsThen+2 })
	_, sentAfter, _ := store.counts()
	t.Logf("rows sent before the short answers=%d, sent again because of them=%d", sentBefore, sentAfter-sentBefore)
	if sentAfter != sentBefore {
		t.Fatalf("a shorter copy of the same file made the watcher send %d rows again", sentAfter-sentBefore)
	}
	if cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile); cp != int64(len(content)) || counter != 603 || rows != 603 || distinct != 603 {
		t.Fatalf("durable state: checkpoint=%d (file %d) counter=%d rows=%d distinct=%d", cp, len(content), counter, rows, distinct)
	}
	remote.appendTo(p23RPTPath, " 5:21:14.888 [Server] :: termination in: 5\n")
	p23Wait(t, "the line written afterwards", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == remote.size(p23RPTPath)
	})
	if _, sent, _ := store.counts(); sent != sentBefore+1 {
		t.Fatalf("exactly the one new line is sent: %d", sent-sentBefore)
	}
	if _, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile); counter != 604 || rows != 604 || distinct != 604 {
		t.Fatalf("after the new line: counter=%d rows=%d distinct=%d", counter, rows, distinct)
	}
}

// A file replaced by different content (restart.log is one unstamped file) still restarts from
// byte 0, and the stored checkpoint follows it down.
func TestP23WatcherReplacedFileStillRestartsFromZero(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	old := "Sun, 27 Dec 2026 04:13:32 -0500 Server restart requested (WINDOWS)\nSun, 27 Dec 2026 04:14:31 -0500 [dayzps] [DayZTypesLimiter] No changes to types.xml required\n"
	remote.set(p23Restart, []byte(old))
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRestart), remote, store, nil)
	stop := p23Start(sup)
	defer stop()
	p23Wait(t, "the old file", func() bool {
		cp, _, rows, _ := p23Stored(t, w, livesync.FamilyRestart, "restart.log")
		return cp == int64(len(old)) && rows == 2
	})
	replaced := "Sun, 27 Dec 2026 05:22:27 -0500 Server stop requested (Webinterface)\n"
	remote.set(p23Restart, []byte(replaced))
	p23Wait(t, "the replacement read from byte 0", func() bool {
		cp, _, rows, _ := p23Stored(t, w, livesync.FamilyRestart, "restart.log")
		return cp == int64(len(replaced)) && rows == 3
	})
	recs, err := store.RecentRecords(context.Background(), w.guildID, w.serverID, livesync.FamilyRestart, 10)
	if err != nil || len(recs) != 3 || recs[0].Category != livesync.CategoryStopRequested {
		t.Fatalf("the replacement's line is stored: %+v %v", recs, err)
	}
}

// A line carrying bytes PostgreSQL text cannot hold (a NUL, an invalid UTF-8 sequence) must not
// stop its source: it is stored with those bytes made harmless and the lines after it follow.
func TestP23WatcherMalformedLineDoesNotStopItsSource(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := string(p23RPT(6)) +
		" 4:20:00.000 Warning Message: Cannot open object dz\\fix\x00ture\\bad\xff\xfe.p3d\n" +
		" 4:20:01.000 Server: Player info removed - name Fix\x00ture\xffName, id x\n" +
		" 4:20:02.000 [Server] :: termination in: 5\n"
	remote.set(p23RPTPath, []byte(content))
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, store, nil)
	stop := p23Start(sup)
	defer stop()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile); cp == int64(len(content)) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
	h := p23Health(sup, livesync.FamilyRPT)
	t.Logf("checkpoint=%d of %d, rows=%d, consecutive failures=%d, last error=%q", cp, len(content), rows, h.ConsecutiveFailures, h.LastError)
	if cp != int64(len(content)) || rows != 12 || counter != 12 || distinct != 12 {
		t.Fatalf("a malformed line stopped the source: checkpoint=%d of %d rows=%d counter=%d", cp, len(content), rows, counter)
	}
	recs, err := store.RecentRecords(context.Background(), w.guildID, w.serverID, livesync.FamilyRPT, 3)
	if err != nil || len(recs) != 3 {
		t.Fatalf("records: %d %v", len(recs), err)
	}
	if recs[0].Category != livesync.CategoryShutdownCountdown || recs[1].Category != livesync.CategoryNetworkPlayerLeft || recs[2].Category != livesync.CategoryMissingModel {
		t.Fatalf("order and categories kept: %s %s %s", recs[0].Category, recs[1].Category, recs[2].Category)
	}
	for _, r := range recs[1:] {
		if strings.ContainsRune(r.Evidence, 0) || r.Evidence == "" {
			t.Fatalf("evidence is stored without the NUL: %q", r.Evidence)
		}
	}
	if got := recs[1].Payload["gamertag"]; !strings.HasPrefix(got, "Fix") || !strings.HasSuffix(got, "Name") || strings.ContainsRune(got, 0) {
		t.Fatalf("payload value: %q", got)
	}
}

// The database commits but the answer is lost. The watcher must end with every record stored
// once, the counter equal to the rows, the checkpoint at the end of the file, and later lines
// stored once.
func TestP23WatcherLostCommitReplyStoresEverythingOnce(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	store.loseReply = 1
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := p23RPT(300)
	remote.set(p23RPTPath, content)
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, store, nil)
	stop := p23Start(sup)
	defer stop()
	p23Wait(t, "a successful read after the lost reply", func() bool {
		h := p23Health(sup, livesync.FamilyRPT)
		return h.Reads >= 2 && h.Checkpoint == int64(len(content))
	})
	remote.appendTo(p23RPTPath, " 5:21:14.888 [Server] :: termination in: 5\n")
	p23Wait(t, "the later line", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == remote.size(p23RPTPath)
	})
	cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
	_, sent, inserted := store.counts()
	t.Logf("rows sent=%d inserted=%d stored=%d counter=%d", sent, inserted, rows, counter)
	if rows != 304 || distinct != 304 || counter != 304 || inserted != 304 || cp != remote.size(p23RPTPath) {
		t.Fatalf("after a lost commit reply: checkpoint=%d (file %d) counter=%d rows=%d distinct=%d inserted=%d", cp, remote.size(p23RPTPath), counter, rows, distinct, inserted)
	}
}

// A restarted watcher resumes from the stored checkpoint and sends only what was written since.
func TestP23WatcherRestartSendsOnlyNewLines(t *testing.T) {
	w := newLocationWorld(t)
	remote := newP23Remote()
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := p23RPT(300)
	remote.set(p23RPTPath, content)
	first := &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	stop := p23Start(livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, first, nil))
	p23Wait(t, "the first run", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == int64(len(content))
	})
	stop()
	remote.appendTo(p23RPTPath, " 5:21:14.888 [Server] :: termination in: 5\n 5:21:20.713 ENGINE       : Destroying game\n")
	second := &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	sup := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, second, nil)
	stop = p23Start(sup)
	p23Wait(t, "the second run", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == remote.size(p23RPTPath) && p23Health(sup, livesync.FamilyRPT).Reads >= 5
	})
	stop()
	_, sent, inserted := second.counts()
	if sent != 2 || inserted != 2 {
		t.Fatalf("the restarted watcher sends only the two new lines: sent=%d inserted=%d", sent, inserted)
	}
	if _, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile); counter != 305 || rows != 305 || distinct != 305 {
		t.Fatalf("after the restart: counter=%d rows=%d distinct=%d", counter, rows, distinct)
	}
}

// Two workers on the same server (a replacement started before the old one stopped). Every line
// is stored once, the counter equals the rows and the checkpoint ends at the end of the file.
func TestP23WatcherTwoWorkersOnOneSource(t *testing.T) {
	w := newLocationWorld(t)
	remote := newP23Remote()
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	remote.set(p23RPTPath, p23RPT(200))
	a := &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	b := &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	supA := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, a, nil)
	supB := livesync.NewSupervisor(p23Config(w, livesync.FamilyRPT), remote, b, nil)
	stopA, stopB := p23Start(supA), p23Start(supB)
	for i := 0; i < 40; i++ {
		remote.appendTo(p23RPTPath, " 5:21:14.888 [Server] :: termination in: "+string(rune('0'+i%10))+"\n")
		time.Sleep(7 * time.Millisecond)
	}
	p23Wait(t, "both workers at the end of the file", func() bool {
		cp, _, rows, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == remote.size(p23RPTPath) && rows == 243 &&
			p23Health(supA, livesync.FamilyRPT).Checkpoint == cp && p23Health(supB, livesync.FamilyRPT).Checkpoint == cp
	})
	stopA()
	stopB()
	cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
	_, sentA, insA := a.counts()
	_, sentB, insB := b.counts()
	t.Logf("worker A sent=%d inserted=%d; worker B sent=%d inserted=%d; stored=%d counter=%d", sentA, insA, sentB, insB, rows, counter)
	if rows != 243 || distinct != 243 || counter != 243 || cp != remote.size(p23RPTPath) {
		t.Fatalf("two workers: checkpoint=%d (file %d) counter=%d rows=%d distinct=%d", cp, remote.size(p23RPTPath), counter, rows, distinct)
	}
}

// The start of a file changed although it is now longer than the checkpoint: it is another file, not
// growth. It is read from byte 0, so none of its lines is skipped.
func TestP23WatcherFileReplacedByALongerOneIsReadFromTheStart(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	remote.set(p23Restart, []byte("Sun, 27 Dec 2026 04:13:32 -0500 Server restart requested (WINDOWS)\n"))
	stop := p23Start(livesync.NewSupervisor(p23Config(w, livesync.FamilyRestart), remote, store, nil))
	defer stop()
	p23Wait(t, "the old file", func() bool {
		_, _, rows, _ := p23Stored(t, w, livesync.FamilyRestart, "restart.log")
		return rows == 1
	})
	longer := "Sun, 27 Dec 2026 05:22:27 -0500 Server stop requested (Webinterface)\n" +
		"Sun, 27 Dec 2026 05:23:32 -0500 Server restart requested (WINDOWS)\n" +
		"Sun, 27 Dec 2026 05:24:31 -0500 [dayzps] [DayZTypesLimiter] No changes to types.xml required\n"
	remote.set(p23Restart, []byte(longer))
	p23Wait(t, "the replacement", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRestart, "restart.log")
		return cp == int64(len(longer))
	})
	recs, err := store.RecentRecords(context.Background(), w.guildID, w.serverID, livesync.FamilyRestart, 10)
	stops := 0
	for _, r := range recs {
		if r.Category == livesync.CategoryStopRequested {
			stops++
		}
	}
	if err != nil || stops != 1 {
		t.Fatalf("the replacement's first line must be stored once: %d of %d records, %v", stops, len(recs), err)
	}
}

// A shorter copy that never goes away is accepted as a truncated file after the grace period, and
// what is written to it from then on is stored.
func TestP23WatcherLastingShorterFileIsAcceptedAfterTheGrace(t *testing.T) {
	w := newLocationWorld(t)
	remote, store := newP23Remote(), &p23Store{LiveSyncRepository: NewLiveSyncRepository(w.db.Pool)}
	remote.set(p23ADM, []byte("AdminLog started on 2026-12-27 at 04:15:07\n"))
	content := p23RPT(60)
	remote.set(p23RPTPath, content)
	cfg := p23Config(w, livesync.FamilyRPT)
	cfg.ShortCopyGrace = 200 * time.Millisecond
	stop := p23Start(livesync.NewSupervisor(cfg, remote, store, nil))
	defer stop()
	p23Wait(t, "the whole file", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == int64(len(content))
	})
	short := p23RPT(20)
	remote.set(p23RPTPath, short)
	p23Wait(t, "the shorter file accepted", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == int64(len(short))
	})
	remote.appendTo(p23RPTPath, " 5:21:14.888 [Server] :: termination in: 5\n")
	p23Wait(t, "the next line", func() bool {
		cp, _, _, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		return cp == remote.size(p23RPTPath)
	})
	if _, counter, rows, _ := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile); rows != 64 || counter != 64 {
		t.Fatalf("63 records and the new one: rows=%d counter=%d", rows, counter)
	}
}

// The store's own rules, without a watcher.
func TestP23CommitSourceCheckpointRules(t *testing.T) {
	w := newLocationWorld(t)
	repo := NewLiveSyncRepository(w.db.Pool)
	ctx := context.Background()
	now := time.Now().UTC()
	content := p23RPT(1200) // more than two insert chunks
	recs := p23Parse(w.serverID, p23RPTFile, content, now)
	write := func(prior, checkpoint int64, rs []livesync.StoredRecord) (int, error) {
		src := p23Source(p23RPTFile, checkpoint, now)
		src.Prior = &prior
		return repo.CommitSource(ctx, w.guildID, w.serverID, src, rs)
	}
	check := func(what string, wantCheckpoint int64, wantRows int) {
		t.Helper()
		cp, counter, rows, distinct := p23Stored(t, w, livesync.FamilyRPT, p23RPTFile)
		if cp != wantCheckpoint || rows != wantRows || distinct != wantRows || counter != int64(wantRows) {
			t.Fatalf("%s: checkpoint=%d (want %d) rows=%d distinct=%d counter=%d (want %d)", what, cp, wantCheckpoint, rows, distinct, counter, wantRows)
		}
	}
	at := func(n int) int64 { return recs[n-1].Offset }

	if n, err := write(0, at(600), recs[:600]); err != nil || n != 600 {
		t.Fatalf("first write: %d %v", n, err)
	}
	check("first write", at(600), 600)
	// The same record twice in one call, and records already stored, are counted once.
	mixed := append(append([]livesync.StoredRecord{}, recs[590:610]...), recs[605:610]...)
	if n, err := write(at(600), at(610), mixed); err != nil || n != 10 {
		t.Fatalf("overlapping write inserted %d (want 10) %v", n, err)
	}
	check("overlapping write", at(610), 610)
	// A writer that still believes in the first checkpoint writes nothing, forward or backward.
	for _, cp := range []int64{at(300), at(700)} {
		if n, err := write(at(600), cp, recs[600:700]); !errors.Is(err, livesync.ErrCheckpointMoved) || n != 0 {
			t.Fatalf("stale writer: %d %v", n, err)
		}
		check("stale writer", at(610), 610)
	}
	// A constraint failure in the last chunk undoes the chunks before it.
	bad := append([]livesync.StoredRecord{}, recs[610:]...)
	bad[len(bad)-1].Status = "BOGUS"
	if _, err := write(at(610), at(len(recs)), bad); err == nil {
		t.Fatal("an invalid record must fail the commit")
	}
	check("failure after insert", at(610), 610)
	// The records are fine but the checkpoint write fails.
	if _, err := write(at(610), -1, recs[610:]); err == nil {
		t.Fatal("a negative checkpoint must be refused")
	}
	check("checkpoint failure", at(610), 610)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	src := p23Source(p23RPTFile, at(len(recs)), now)
	if _, err := repo.CommitSource(cancelled, w.guildID, w.serverID, src, recs[610:]); err == nil {
		t.Fatal("a cancelled context must fail the commit")
	}
	check("cancelled", at(610), 610)
	if n, err := write(at(610), at(len(recs)), recs[610:]); err != nil || n != len(recs)-610 {
		t.Fatalf("the retry: %d %v", n, err)
	}
	check("retry", at(len(recs)), len(recs))
	// The up-to-date writer may restart the source from byte 0 (a replaced file).
	if n, err := write(at(len(recs)), at(5), recs[:5]); err != nil || n != 0 {
		t.Fatalf("deliberate reset: %d %v", n, err)
	}
	check("deliberate reset", at(5), len(recs))
	// Ids follow line order across chunks.
	var disorder int
	if err := w.db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT source_offset, LAG(source_offset) OVER (ORDER BY id) AS prev FROM live_sync_records WHERE server_id=$1) x WHERE prev > source_offset`, w.serverID).Scan(&disorder); err != nil || disorder != 0 {
		t.Fatalf("%d records out of line order (%v)", disorder, err)
	}
}

// Every column of a record survives the array form of the insert, with and without its optional
// times.
func TestP23CommitSourceStoresEveryColumn(t *testing.T) {
	w := newLocationWorld(t)
	repo := NewLiveSyncRepository(w.db.Pool)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	local, utc, seen := time.Date(2026, 12, 27, 4, 20, 1, 5000000, time.UTC), now.Add(-time.Minute), now.Add(-30*time.Second)
	full := livesync.StoredRecord{Delivery: livesync.DeliveryLive, VisibleAfter: &seen, Envelope: livesync.Envelope{EventID: "p23-full", Family: livesync.FamilyRestart,
		SourceID: "restart.log", BootID: "2026-12-27T04:15:07", SourceLocalTime: &local, SourceUTC: &utc, ObservedAt: now, Offset: 10,
		Category: livesync.CategoryHostReboot, Payload: map[string]string{"q": `a "b", {c} \ NULL`, "": "x"}, Parser: livesync.ParserVersion, Evidence: `{"a,b"} \ 'c' NULL`, Status: livesync.StatusParsed}}
	bare := livesync.StoredRecord{Delivery: livesync.DeliveryBackfill, Envelope: livesync.Envelope{EventID: "p23-bare", Family: livesync.FamilyRestart,
		SourceID: "restart.log", ObservedAt: now, Offset: 20, Category: livesync.CategoryUnknown, Parser: livesync.ParserVersion, Status: livesync.StatusUnknown}}
	src := livesync.SourceState{Family: livesync.FamilyRestart, SourceFile: "restart.log", RemotePath: p23Restart, Checkpoint: 20, Active: true}
	if n, err := repo.CommitSource(ctx, w.guildID, w.serverID, src, []livesync.StoredRecord{full, bare}); err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	got, err := repo.RecentRecords(ctx, w.guildID, w.serverID, "", 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("%d %v", len(got), err)
	}
	f, b := got[1], got[0]
	if f.EventID != full.EventID || f.Family != full.Family || f.SourceFile != full.SourceID || f.SourceOffset != 10 || f.Category != full.Category ||
		f.Status != full.Status || f.Delivery != full.Delivery || f.BootID != full.BootID || !f.SourceLocalTime.Equal(local) || !f.SourceUTC.Equal(utc) ||
		!f.VisibleAfter.Equal(seen) || !f.DetectedAt.Equal(now) || f.Evidence != full.Evidence || len(f.Payload) != 2 || f.Payload["q"] != full.Payload["q"] || f.Payload[""] != "x" {
		t.Fatalf("full record changed: %+v", f)
	}
	if b.EventID != bare.EventID || b.SourceLocalTime != nil || b.SourceUTC != nil || b.VisibleAfter != nil || b.BootID != "" || b.Evidence != "" || len(b.Payload) != 0 {
		t.Fatalf("bare record changed: %+v", b)
	}
}
