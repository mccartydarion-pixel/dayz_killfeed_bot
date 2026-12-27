package killfeed

import (
	"bytes"
	"log/slog"
	"time"
)

// What a full read of the selected log says about the file itself (Phase 2.3). Nitrado's listing
// and the two mounts of one file lag independently, so neither a listed size below the read
// position nor a download that ends before it proves a truncated file. The content does: the log is
// append-only and starts with "AdminLog started on ... at ...", so the same first bytes are the same
// log, and other first bytes are another one.

const (
	// admHeadBytes is how much of the log's start is remembered.
	admHeadBytes = 1024
	// shortCopyGrace is how long downloads that end before the read position are taken for an older
	// copy of the same log. After it the file counts as cut off and reading resumes at its end.
	shortCopyGrace = 10 * time.Minute
	// shortCopyRetry is the least time between two downloads while the provider serves an older copy.
	shortCopyRetry = 10 * time.Second
	// rotationDrainGrace is how long a newer boot waits for the old boot's log to become readable.
	rotationDrainGrace = 2 * time.Minute
	// rotationStoreGrace is the same for lines that were read but not stored. It is bounded so that one
	// line that can never be stored does not keep the server on a finished boot.
	rotationStoreGrace = 10 * time.Minute
)

// logHead is the start of a log as last read in full, by canonical identity.
type logHead struct {
	file string
	data []byte
}

type shortCopyState struct {
	since   time.Time // zero = the provider is not behind the read position
	retryAt time.Time
}

func (e *Engine) rememberHead(path string, content []byte) {
	e.head = logHead{file: canonicalADMID(path), data: append([]byte(nil), content[:min(len(content), admHeadBytes)]...)}
}

// Content verdicts.
const (
	contentSameLog  = iota // the log read before, at least up to the read position
	contentOlder           // the same log, but a copy that ends before the read position
	contentOtherLog        // another log under the same name
	contentUnknown         // ends before the read position and nothing is known about the log's start
)

// judgeContent compares a full download with what was read before. offset is the read position.
func (e *Engine) judgeContent(path string, content []byte, offset int64) int {
	known := e.head.file == canonicalADMID(path) && len(e.head.data) > 0
	if known && offset > 0 && len(content) > 0 {
		n := min(len(content), len(e.head.data))
		if !bytes.Equal(content[:n], e.head.data[:n]) {
			return contentOtherLog
		}
	}
	switch {
	case offset <= int64(len(content)):
		return contentSameLog
	case known:
		return contentOlder
	}
	return contentUnknown
}

// holdSwitch notes that the old boot's end is not processed yet and reports whether a switch waits.
func (e *Engine) holdSwitch(file, class string, grace time.Duration) bool {
	now := time.Now()
	if e.drainFailingSince.IsZero() {
		e.drainFailingSince = now
	}
	waited := now.Sub(e.drainFailingSince)
	if waited < grace {
		slog.Info("component=adm", "event", "rotation_tail_waiting", "server_id", e.serverID, "file", file, "error_class", class)
		return true
	}
	slog.Warn("component=adm", "event", "rotation_tail_incomplete", "server_id", e.serverID, "file", file, "error_class", class,
		"waited_ms", waited.Milliseconds(), "checkpoint", e.tracker.LastByteOffset)
	e.drainFailingSince = time.Time{}
	return false
}

// holdForOlderCopy notes a download that ended before the read position. It returns false once that
// has lasted shortCopyGrace.
func (e *Engine) holdForOlderCopy(file string, size, offset int64) bool {
	now := time.Now()
	if e.shortCopy.since.IsZero() {
		e.shortCopy.since = now
		slog.Info("component=adm", "event", "older_copy_served", "server_id", e.serverID, "file", file, "size", size, "checkpoint", offset)
	}
	e.shortCopy.retryAt = now.Add(shortCopyRetry)
	return now.Sub(e.shortCopy.since) < shortCopyGrace
}
