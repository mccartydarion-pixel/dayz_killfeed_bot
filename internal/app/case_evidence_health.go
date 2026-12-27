package app

import (
	"fmt"
	"time"

	"github.com/yourname/dayz-killfeed/internal/health"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
)

// evidenceQueueStaleAfter: evidence normally reaches the database seconds after its download.
const evidenceQueueStaleAfter = time.Minute

// evidenceQueueHealth is never critical: the killfeed does not depend on evidence. Lost evidence
// keeps it degraded until the worker restarts, so it is seen.
func evidenceQueueHealth(serverID int64, h killfeed.EvidenceQueueHealth) health.Component {
	name := evidenceQueueComponent(serverID)
	state := health.EvaluateQueue(health.QueueHealth{Name: name, Depth: h.Lines, Capacity: h.Capacity}).State
	if h.DroppedBatches > 0 || h.OldestAge > evidenceQueueStaleAfter {
		state = health.Degraded
	}
	return health.Component{Name: name, State: state, Message: fmt.Sprintf(
		"lines %d/%d high-water %d oldest %s stored %d rejected %d dropped %d lines in %d batches retries %d holes %d",
		h.Lines, h.Capacity, h.HighWater, h.OldestAge.Round(time.Second), h.Stored, h.Rejected, h.DroppedLines, h.DroppedBatches, h.Retries, h.Holes)}
}
