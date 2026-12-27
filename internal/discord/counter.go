package discord

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// VoiceChannelNamer is the subset of Discord ops the counter needs.
type VoiceChannelNamer interface {
	ChannelEdit(channelID string, data *discordgo.ChannelEdit) (*discordgo.Channel, error)
}

type VoiceChannelInspector interface {
	Channel(channelID string) (*discordgo.Channel, error)
}

// VoiceChannelRenamer is an optional fast-fail rename: it returns a
// *discordgo.RateLimitError on 429 instead of sleeping inside the REST client.
// A channel rename has a hidden per-channel limit (2 per 10 minutes) whose
// Retry-After can be minutes long; with discordgo's default retry the caller
// would block for all of it. *SessionAPI implements this.
type VoiceChannelRenamer interface {
	ChannelRename(channelID, name string) (*discordgo.Channel, error)
}

// CounterReading is one value the counter can display. Known=false means the
// current player count could not be established from an authoritative source;
// it is shown as "?" rather than as a manufactured number.
type CounterReading struct {
	Count int
	Slots int // server capacity; 0 when unknown
	Known bool
}

// Name is the voice channel name for this reading.
func (r CounterReading) Name() string {
	if !r.Known {
		return OnlineCounterUnknownName(r.Slots)
	}
	return OnlineCounterName(r.Count, r.Slots)
}

// OnlineCounterName formats the voice channel name for a known online count,
// e.g. "🟢・Online: 2/18" (or "🟢・Online: 2" when capacity is unknown).
func OnlineCounterName(count, slots int) string {
	if slots > 0 {
		return fmt.Sprintf("🟢・Online: %d/%d", count, slots)
	}
	return fmt.Sprintf("🟢・Online: %d", count)
}

// OnlineCounterUnknownName is the channel name while the count is unknown.
func OnlineCounterUnknownName(slots int) string {
	if slots > 0 {
		return fmt.Sprintf("⚪・Online: ?/%d", slots)
	}
	return "⚪・Online: ?"
}

// onlineCounterNameRe matches the current "Online: N/M" format and the legacy
// "Online Players: N" format, so a channel named by an older build is still
// read correctly.
var onlineCounterNameRe = regexp.MustCompile(`Online(?: Players)?:\s*(\d+|\?)(?:\s*/\s*\d+)?\s*$`)

// IsOnlineCounterName reports whether name is a counter channel name in any
// format this or an older build writes (known, unknown or legacy).
func IsOnlineCounterName(name string) bool {
	return onlineCounterNameRe.MatchString(name)
}

// ParseOnlineCounterName extracts the count shown in a counter channel name.
// known is false for an unknown ("?") or unrecognised name.
func ParseOnlineCounterName(name string) (count int, known bool) {
	m := onlineCounterNameRe.FindStringSubmatch(name)
	if m == nil || m[1] == "?" {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// DefaultCounterMinRenameInterval spaces successful renames of the counter
// channel. Discord allows 2 renames per channel per 10 minutes; one every 5
// minutes never trips that limit, so a steady stream of joins/leaves is
// coalesced into the latest value instead of queueing 429s.
const DefaultCounterMinRenameInterval = 5 * time.Minute

// VoiceChannelCounter maintains a display-only voice channel whose name reflects
// the number of players online in DayZ. It renames only when the displayed
// name actually changes, coalesces bursts into the latest value, spaces
// renames to stay inside Discord's per-channel rename limit, and never blocks
// its caller on a rate limit.
//
// The count represents DayZ players, never Discord voice members. The bot
// never joins the voice channel.
type VoiceChannelCounter struct {
	namer     VoiceChannelNamer
	channelID string

	// editMu serialises the decide-edit-record sequence so two renames are
	// never in flight at once. It is taken before mu and never while holding it.
	editMu sync.Mutex

	mu                sync.Mutex
	lastName          string // name known to be on the channel; "" until read or set
	lastPublished     int    // last KNOWN count reflected in the channel name
	pending           CounterReading
	dirty             bool
	timer             *time.Timer
	debounce          time.Duration
	minInterval       time.Duration
	lastEditAt        time.Time // last successful rename (rate-limit spacing)
	blocked           bool      // permanent configuration fault: stop until a different channel is bound
	retryAfter        time.Time // Discord 429: do not retry before this
	updateErrors      int
	lastPublishedAt   time.Time
	lastPublishResult string
	onPublish         func(count int, result string)
	onFault           func(class, channelID string)

	// guildID, when set, is the only guild whose channel this counter may
	// rename (ownership validation on Reconcile).
	guildID string
	// faultClass/faultChannelID/faultAt record a permanent configuration
	// fault for the channel it happened on. It is cleared only by binding a
	// DIFFERENT channel (/setup repair, a route change), never by retrying.
	faultClass     string
	faultChannelID string
	faultAt        time.Time
	// faultReason is what Discord's refusal said, as finely as it allows (ChannelReason*), or
	// the fault class for a channel this counter rejected itself (wrong guild, wrong type).
	faultReason string
	// transientAttempts bounds 5xx/network retries for one pending reading.
	transientAttempts int
	retryBackoff      time.Duration
	lastError         string
	lastAttemptAt     time.Time
	// requestedName/requestedAt are the latest name a caller asked for, whether or not the
	// channel shows it (diagnostics only).
	requestedName string
	requestedAt   time.Time

	// bindRev counts the bindings of this counter: it moves whenever the channel changes
	// (SetChannelID) or the counter is stopped. A Discord call that began under one binding and
	// answers under another is a late response: it is logged and changes nothing.
	bindRev uint64
	// verifiedAt is when Discord last showed or accepted the wanted name on the channel that is
	// bound now. Unlike lastPublishedAt it does not survive a rebind: a rename of the previous
	// channel says nothing about this one.
	verifiedAt time.Time
	// corr is who the counter currently shows (SetCorrelation); pendingCorr is who produced the
	// pending reading. Both are diagnostics and the key that drops a queued rename when the
	// server or its worker generation changes.
	corr, pendingCorr CounterCorrelation
	// A faulted channel is probed, never hammered: at most one attempt per faultProbeInterval,
	// or at once after RetryNow. probeArmed marks the pending flush as that probe.
	faultProbeInterval time.Duration
	lastProbeAt        time.Time
	retryNow           bool
	probeArmed         bool
}

// CounterCorrelation ties a counter edit to what produced it: the guild row and server whose
// count it is, and that server's worker generation (it moves each time the worker registers or
// stops). Zero values mean "not known". It is carried into the counter's logs and health so one
// rename can be traced to one scope, one binding and one worker, and never contains a count.
type CounterCorrelation struct {
	GuildRowID int64
	ServerID   int64
	Generation uint64
}

// DefaultCounterFaultProbeInterval is how often a faulted counter channel is tried again
// without anybody asking: the same cadence as a faulted panel channel.
const DefaultCounterFaultProbeInterval = 10 * time.Minute

// Counter fault classes: configuration problems that retrying cannot fix.
const (
	CounterFaultUnknownChannel     = "UNKNOWN_CHANNEL"     // 404 / 10003: deleted or never existed
	CounterFaultMissingPermissions = "MISSING_PERMISSIONS" // 403 / 50001 / 50013
	CounterFaultNotOwned           = "CHANNEL_NOT_OWNED"   // channel belongs to another guild
	CounterFaultWrongType          = "WRONG_CHANNEL_TYPE"  // not a voice channel
)

// maxCounterTransientRetries bounds 5xx/network retries for one pending
// reading; the next evaluation that still wants a rename starts a new budget.
const maxCounterTransientRetries = 3

// Discord JSON error codes that make a channel permanently unusable.
const (
	discordCodeUnknownChannel    = 10003
	discordCodeMissingAccess     = 50001
	discordCodeMissingPermission = 50013
)

// CounterHealth is the counter's delivery state for diagnostics.
type CounterHealth struct {
	ChannelID      string    `json:"channel_id"`
	State          string    `json:"state"` // UNBOUND | OK | PENDING | RETRYING | RATE_LIMITED | CONFIG_FAULT
	FaultClass     string    `json:"fault_class,omitempty"`
	FaultReason    string    `json:"fault_reason,omitempty"`
	FaultChannelID string    `json:"fault_channel_id,omitempty"`
	FaultAt        time.Time `json:"fault_at,omitempty"`
	LastName       string    `json:"last_name,omitempty"`
	LastPublished  int       `json:"last_published"`
	LastSuccessAt  time.Time `json:"last_success_at,omitempty"`
	LastAttemptAt  time.Time `json:"last_attempt_at,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
	FailedAttempts int       `json:"failed_attempts"`
	// RequestedName is the name most recently asked for, and RequestedAt when; LastName is the
	// name last known to be on the channel (read from Discord or set by a successful edit, at
	// LastSuccessAt). They differ while a rename waits for its spacing or a rate limit, is being
	// retried, or cannot be made at all (CONFIG_FAULT). Absent until something was requested.
	RequestedName string     `json:"requested_name,omitempty"`
	RequestedAt   *time.Time `json:"requested_at,omitempty"`
	// Correlation (Phase 2.2): the guild row, server and worker generation the counter shows,
	// and the revision of its channel binding. All absent/zero on a counter nobody correlated.
	GuildRowID      int64  `json:"guild_row_id,omitempty"`
	ServerID        int64  `json:"server_id,omitempty"`
	Generation      uint64 `json:"generation,omitempty"`
	BindingRevision uint64 `json:"binding_revision,omitempty"`
	// LastProbeAt/NextProbeAt: while CONFIG_FAULT, when the faulted channel was last tried again
	// and when it will be next. The fault ends only when such a try is accepted by Discord for
	// the channel that is bound now.
	LastProbeAt *time.Time `json:"last_probe_at,omitempty"`
	NextProbeAt *time.Time `json:"next_probe_at,omitempty"`
	// VerifiedAt (Phase 2.3): when the channel bound now (ChannelID) last verifiably showed the
	// wanted name. Absent until it did; LastSuccessAt may still be a success on an earlier one.
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
}

// NewVoiceChannelCounter creates a counter bound to a voice channel ID.
func NewVoiceChannelCounter(namer VoiceChannelNamer, channelID string) *VoiceChannelCounter {
	return &VoiceChannelCounter{
		namer:              namer,
		channelID:          channelID,
		debounce:           3 * time.Second,
		minInterval:        DefaultCounterMinRenameInterval,
		faultProbeInterval: DefaultCounterFaultProbeInterval,
	}
}

// SetCorrelation records whose count the counter shows from now on. When the server or its
// worker generation differs from the one that produced a rename still waiting (for its
// debounce, the rename spacing or a rate limit), that rename is dropped: it would write a
// number of a server the counter no longer shows, or of a worker that has since restarted. The
// caller publishes the current reading right after.
func (c *VoiceChannelCounter) SetCorrelation(corr CounterCorrelation) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.corr
	c.corr = corr
	if !c.dirty || c.pendingCorr == corr {
		return
	}
	if c.pendingCorr.ServerID == corr.ServerID && c.pendingCorr.Generation == corr.Generation {
		return
	}
	if c.pendingCorr == (CounterCorrelation{}) {
		return // the pending reading was never correlated (a caller that does not use this)
	}
	c.dirty = false
	c.probeArmed = false
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	slog.Info("component=voice_counter", "event", "pending_rename_dropped", "reason", "the counter's server or worker generation changed",
		"channel_id", c.channelID, "binding_revision", c.bindRev,
		"previous_server_id", previous.ServerID, "previous_generation", previous.Generation, "server_id", corr.ServerID, "generation", corr.Generation)
}

// RetryNow lets the next reading probe a faulted channel at once instead of waiting for the
// probe interval (an owner confirmed a repair). It reports whether there is a fault to retry.
// It clears nothing itself: only Discord accepting the probe ends the fault.
func (c *VoiceChannelCounter) RetryNow() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.blocked || c.faultClass == "" || c.channelID == "" {
		return false
	}
	c.retryNow = true
	return true
}

// probeDueLocked reports whether a faulted channel may be tried again now. Caller holds mu.
func (c *VoiceChannelCounter) probeDueLocked(now time.Time) bool {
	if !c.blocked || c.faultClass == "" || c.channelID == "" {
		return false // not faulted, or stopped: nothing to probe
	}
	if c.retryNow {
		return true
	}
	last := c.lastProbeAt
	if last.IsZero() {
		last = c.faultAt
	}
	return c.faultProbeInterval > 0 && now.Sub(last) >= c.faultProbeInterval
}

// SetMinRenameInterval overrides the rename spacing (tests, or an operator
// who knows the channel is renamed by nothing else).
func (c *VoiceChannelCounter) SetMinRenameInterval(d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.minInterval = d
}

// SetDebounce overrides how long a changed reading waits to coalesce a burst.
func (c *VoiceChannelCounter) SetDebounce(d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.debounce = d
}

// SetGuildID restricts the counter to channels of one Discord guild.
func (c *VoiceChannelCounter) SetGuildID(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.guildID = id
}

// SetChannelID updates the bound voice channel (e.g. after /setup or repair).
// A different channel has an unknown name, its own rate-limit budget, and
// clears any fault recorded against the old one (that is the reconciliation a
// fault waits for). Re-binding the SAME ID is a no-op: a fault on it stays.
func (c *VoiceChannelCounter) SetChannelID(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.channelID == id {
		return
	}
	if c.blocked {
		slog.Info("component=voice_counter", "event", "fault_cleared_by_rebind", "previous_channel_id", c.channelID, "channel_id", id, "fault_class", c.faultClass)
	}
	c.lastName = ""
	c.verifiedAt = time.Time{}
	c.lastEditAt = time.Time{}
	c.retryAfter = time.Time{}
	c.blocked = false
	c.faultClass, c.faultChannelID, c.faultAt, c.faultReason = "", "", time.Time{}, ""
	c.transientAttempts = 0
	c.lastProbeAt, c.retryNow, c.probeArmed = time.Time{}, false, false
	// A rename queued for the previous channel is not carried over to this one.
	c.dirty = false
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.channelID = id
	c.bindRev++
}

// Faulted reports whether a permanent configuration fault stopped renames.
func (c *VoiceChannelCounter) Faulted() bool { return c.configFaulted() }

// configFaulted is the one reader of the permanent-fault flag behind Faulted and
// PermissionBlocked. It takes c.mu itself: never call it while holding c.mu.
func (c *VoiceChannelCounter) configFaulted() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocked
}

// Health returns the counter's delivery state for diagnostics.
func (c *VoiceChannelCounter) Health() CounterHealth {
	if c == nil {
		return CounterHealth{State: "UNBOUND"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h := CounterHealth{
		ChannelID: c.channelID, FaultClass: c.faultClass, FaultReason: c.faultReason, FaultChannelID: c.faultChannelID, FaultAt: c.faultAt,
		LastName: c.lastName, LastPublished: c.lastPublished, LastSuccessAt: c.lastPublishedAt, LastAttemptAt: c.lastAttemptAt,
		LastError: c.lastError, FailedAttempts: c.updateErrors, RequestedName: c.requestedName,
	}
	if !c.requestedAt.IsZero() {
		at := c.requestedAt
		h.RequestedAt = &at
	}
	if !c.verifiedAt.IsZero() {
		at := c.verifiedAt
		h.VerifiedAt = &at
	}
	h.GuildRowID, h.ServerID, h.Generation, h.BindingRevision = c.corr.GuildRowID, c.corr.ServerID, c.corr.Generation, c.bindRev
	if c.blocked && c.faultClass != "" && c.channelID != "" {
		last := c.lastProbeAt
		if !last.IsZero() {
			at := last
			h.LastProbeAt = &at
		} else {
			last = c.faultAt
		}
		if c.faultProbeInterval > 0 {
			next := last.Add(c.faultProbeInterval)
			if c.retryNow {
				next = last
			}
			h.NextProbeAt = &next
		}
	}
	switch {
	case c.channelID == "":
		h.State = "UNBOUND"
	case c.blocked:
		h.State = "CONFIG_FAULT"
	case time.Now().Before(c.retryAfter):
		h.State = "RATE_LIMITED"
	case c.transientAttempts > 0:
		h.State = "RETRYING"
	case c.dirty:
		h.State = "PENDING"
	default:
		h.State = "OK"
	}
	return h
}

// ChannelID returns the bound voice channel ID.
func (c *VoiceChannelCounter) ChannelID() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channelID
}

// UpdateErrors returns the count of failed rename attempts.
func (c *VoiceChannelCounter) UpdateErrors() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.updateErrors
}

// PermissionBlocked is Faulted under the name the server status uses
// (online_counter_permission_blocked): true for any permanent configuration fault that stopped
// renames until repair, a 403 and a missing channel alike. Health().FaultClass tells them apart.
func (c *VoiceChannelCounter) PermissionBlocked() bool { return c.configFaulted() }

// LastPublished returns the last known count shown in the channel name.
func (c *VoiceChannelCounter) LastPublished() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPublished
}

// LastName returns the channel name the counter last confirmed.
func (c *VoiceChannelCounter) LastName() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastName
}

func (c *VoiceChannelCounter) LastPublishedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPublishedAt
}

func (c *VoiceChannelCounter) LastPublishResult() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPublishResult
}

// OnPublish registers a callback run after each rename attempt. count is -1
// for an unknown reading.
func (c *VoiceChannelCounter) OnPublish(fn func(int, string)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onPublish = fn
	c.mu.Unlock()
}

// ActualCount reads the channel's current name from Discord and parses the
// count it shows.
func (c *VoiceChannelCounter) ActualCount() (int, bool, error) {
	name, ok, err := c.actualName()
	if err != nil || !ok {
		return 0, false, err
	}
	count, known := ParseOnlineCounterName(name)
	return count, known, nil
}

func (c *VoiceChannelCounter) actualName() (string, bool, error) {
	if c == nil {
		return "", false, nil
	}
	inspector, ok := c.namer.(VoiceChannelInspector)
	if !ok || c.ChannelID() == "" {
		return "", false, nil
	}
	c.mu.Lock()
	channelID, rev := c.channelID, c.bindRev
	c.mu.Unlock()
	if channelID == "" {
		return "", false, nil
	}
	channel, err := inspector.Channel(channelID)
	if err != nil {
		c.mu.Lock()
		if c.lateLocked(rev, channelID, "read") {
			c.mu.Unlock()
			return "", false, nil
		}
		c.lastAttemptAt = time.Now()
		c.lastError = counterErrString(err)
		if class := permanentCounterFault(err); class != "" {
			c.recordFaultLocked(class, channelID, ChannelFaultReason(err))
		}
		c.mu.Unlock()
		return "", false, err
	}
	if channel == nil {
		return "", false, nil
	}
	c.mu.Lock()
	guildID := c.guildID
	late := c.lateLocked(rev, channelID, "read")
	c.mu.Unlock()
	if late {
		return "", false, nil
	}
	// Ownership validation: never rename a channel of another guild or a
	// non-voice channel, even if a stored ID points at one.
	if class := channelOwnershipFault(channel, guildID); class != "" {
		c.mu.Lock()
		if !c.lateLocked(rev, channelID, "read") {
			c.recordFaultLocked(class, channelID, class)
		}
		c.mu.Unlock()
		return "", false, fmt.Errorf("online counter channel %s rejected: %s", channelID, class)
	}
	return channel.Name, true, nil
}

// lateLocked reports whether a Discord call made under binding revision rev is answering after
// the counter was bound to another channel or stopped. Such an answer describes a channel the
// counter no longer owns: the caller must record nothing from it. Caller holds mu.
func (c *VoiceChannelCounter) lateLocked(rev uint64, channelID, op string) bool {
	if c.bindRev == rev {
		return false
	}
	slog.Info("component=voice_counter", "event", "late_response_discarded", "op", op, "channel_id", channelID,
		"binding_revision", rev, "current_binding_revision", c.bindRev, "current_channel_id", c.channelID,
		"guild_row_id", c.corr.GuildRowID, "server_id", c.corr.ServerID, "generation", c.corr.Generation)
	return true
}

// channelOwnershipFault returns a fault class when channel is not a voice
// channel of guildID (guildID "" skips the guild check).
func channelOwnershipFault(channel *discordgo.Channel, guildID string) string {
	if guildID != "" && channel.GuildID != "" && channel.GuildID != guildID {
		return CounterFaultNotOwned
	}
	if channel.Type != discordgo.ChannelTypeGuildVoice {
		return CounterFaultWrongType
	}
	return ""
}

// Reconcile reads the channel's actual name from Discord and renames it now
// when it differs from the desired reading and the rate-limit spacing allows;
// otherwise the rename is scheduled for the earliest allowed moment. Use it
// when the channel may have been renamed outside this counter (startup, a
// new route); steady-state updates go through Publish.
func (c *VoiceChannelCounter) Reconcile(desired CounterReading) error {
	if c == nil {
		return nil
	}
	c.noteRequested(desired)
	if c.Faulted() {
		// A faulted binding is not retried on every reading: it is probed when a probe is due
		// (or an owner confirmed a repair), and only that probe's success ends the fault.
		c.mu.Lock()
		due := c.probeDueLocked(time.Now())
		if due {
			c.armProbeLocked(desired)
		}
		c.mu.Unlock()
		if due {
			return c.flushNow()
		}
		return nil
	}
	c.mu.Lock()
	rev := c.bindRev
	c.mu.Unlock()
	actual, ok, err := c.actualName()
	if err != nil {
		return err
	}
	name := desired.Name()
	c.mu.Lock()
	if c.bindRev != rev {
		c.mu.Unlock()
		return nil // bound elsewhere meanwhile: the next reading reconciles the new channel
	}
	if ok {
		c.lastName = actual
	}
	if ok && actual == name {
		c.verifiedAt = time.Now()
		if desired.Known {
			c.lastPublished = desired.Count
		}
		c.dirty = false
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	slog.Info("component=voice_counter", "event", "reconcile", "desired", name, "actual", actual)
	c.mu.Lock()
	c.pending, c.dirty, c.pendingCorr = desired, true, c.corr
	wait := c.waitLocked(time.Now())
	c.mu.Unlock()
	if wait > 0 {
		c.schedule(wait)
		return nil
	}
	return c.flushNow()
}

// Publish schedules a coalesced rename to the given reading. Nothing happens
// when the channel already shows it. Rapid changes collapse into one rename of
// the latest value, no sooner than the rate-limit spacing allows.
func (c *VoiceChannelCounter) Publish(r CounterReading) {
	if c == nil {
		return
	}
	c.noteRequested(r)
	c.mu.Lock()
	if c.blocked {
		// Faulted: no rename per reading. A due probe (or a confirmed repair) goes out with this
		// reading, even when its name is the one the channel was last known to show: an
		// unchanged name must not keep a faulted channel from ever being tried again.
		due := c.probeDueLocked(time.Now())
		if due {
			c.armProbeLocked(r)
		}
		c.mu.Unlock()
		if due {
			c.schedule(0)
		}
		return
	}
	if r.Name() == c.lastName {
		c.dirty = false
		if r.Known {
			c.lastPublished = r.Count
		}
		c.mu.Unlock()
		return // no change; do nothing
	}
	c.pending, c.dirty, c.pendingCorr = r, true, c.corr
	wait := c.waitLocked(time.Now())
	if wait < c.debounce {
		wait = c.debounce
	}
	c.mu.Unlock()
	c.schedule(wait)
}

// armProbeLocked makes r the pending reading of one probe of the faulted channel. Caller holds mu.
func (c *VoiceChannelCounter) armProbeLocked(r CounterReading) {
	c.pending, c.dirty, c.pendingCorr = r, true, c.corr
	c.probeArmed = true
	c.retryNow = false
	c.lastProbeAt = time.Now()
}

// noteRequested records what a caller wants the channel to show. The time moves only when the
// wanted name changes, so it says since when the channel should have shown it.
func (c *VoiceChannelCounter) noteRequested(r CounterReading) {
	name := r.Name()
	c.mu.Lock()
	if c.requestedName != name {
		c.requestedName, c.requestedAt = name, time.Now()
	}
	c.mu.Unlock()
}

// waitLocked is how long the next rename must wait for the rename spacing and
// any active Retry-After window. Caller holds mu.
func (c *VoiceChannelCounter) waitLocked(now time.Time) time.Duration {
	var wait time.Duration
	if !c.lastEditAt.IsZero() && c.minInterval > 0 {
		if d := c.lastEditAt.Add(c.minInterval).Sub(now); d > wait {
			wait = d
		}
	}
	if d := c.retryAfter.Sub(now); d > wait {
		wait = d
	}
	return wait
}

func (c *VoiceChannelCounter) schedule(wait time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.timer = time.AfterFunc(wait, func() { _ = c.flushNow() })
}

// Stop cancels any pending rename and makes the counter inert: a counter whose route was
// removed, or whose guild lost its last server, must not rename the channel from a timer that
// was armed before it was dropped (a debounce, a rename spacing wait or a 429 Retry-After can
// be minutes long). A stopped counter ignores Publish and Reconcile until a channel is bound
// again with SetChannelID.
func (c *VoiceChannelCounter) Stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.dirty = false
	c.probeArmed, c.retryNow = false, false
	c.blocked = true
	c.channelID = ""
	c.bindRev++ // an edit still in flight answers to a counter that is gone
}

// OnFault registers a callback for a permanent configuration fault (CounterFault* classes):
// the channel is gone or the bot may not manage it. It runs once per fault transition, on the
// counter's goroutine; it must not block.
func (c *VoiceChannelCounter) OnFault(fn func(class, channelID string)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onFault = fn
	c.mu.Unlock()
}

// flush performs the rename for the latest pending reading, if still due.
func (c *VoiceChannelCounter) flush() { _ = c.flushNow() }

func (c *VoiceChannelCounter) flushNow() error {
	c.editMu.Lock()
	defer c.editMu.Unlock()

	c.mu.Lock()
	probing := c.blocked && c.probeArmed
	if !c.dirty || (c.blocked && !probing) {
		c.mu.Unlock()
		return nil
	}
	reading := c.pending
	corr := c.pendingCorr
	name := reading.Name()
	channelID, rev, guildID := c.channelID, c.bindRev, c.guildID
	if !probing && name == c.lastName {
		c.dirty = false
		c.mu.Unlock()
		return nil
	}
	if wait := c.waitLocked(time.Now()); wait > 0 && !probing {
		c.mu.Unlock()
		c.schedule(wait)
		return nil
	}
	c.dirty = false
	c.probeArmed = false
	c.mu.Unlock()

	if c.namer == nil || channelID == "" {
		return nil
	}
	c.mu.Lock()
	c.lastAttemptAt = time.Now()
	c.mu.Unlock()
	var err error
	edited := true
	if probing {
		// The probe of a faulted channel looks before it writes: the channel must exist, be a
		// voice channel of this guild, and - when it already shows the wanted name - that read
		// alone is the verified success (no rename is spent on it).
		if inspector, ok := c.namer.(VoiceChannelInspector); ok {
			channel, readErr := inspector.Channel(channelID)
			switch {
			case readErr != nil:
				err, edited = readErr, false
			case channel == nil:
				err, edited = errors.New("online counter channel could not be read"), false
			default:
				if class := channelOwnershipFault(channel, guildID); class != "" {
					c.mu.Lock()
					if !c.lateLocked(rev, channelID, "probe") {
						c.recordFaultLocked(class, channelID, class)
					}
					c.mu.Unlock()
					return fmt.Errorf("online counter channel %s rejected: %s", channelID, class)
				}
				if channel.Name == name {
					edited = false
				}
			}
		}
	}
	if err == nil && edited {
		if renamer, ok := c.namer.(VoiceChannelRenamer); ok {
			_, err = renamer.ChannelRename(channelID, name)
		} else {
			_, err = c.namer.ChannelEdit(channelID, &discordgo.ChannelEdit{Name: name})
		}
	}

	count := reading.Count
	if !reading.Known {
		count = -1
	}
	c.mu.Lock()
	// A late response: the counter was bound to another channel (or stopped) while Discord was
	// answering. Its success is not this binding's success and its failure is not this
	// binding's fault; nothing is recorded and nothing is retried.
	if c.lateLocked(rev, channelID, "rename") {
		c.mu.Unlock()
		return nil
	}
	callback := c.onPublish
	if err == nil {
		c.lastName = name
		c.transientAttempts = 0
		c.lastError = ""
		if reading.Known {
			c.lastPublished = reading.Count
		}
		if edited {
			c.lastEditAt = time.Now()
			c.lastPublishedAt = c.lastEditAt
		} else {
			c.lastPublishedAt = time.Now()
		}
		c.verifiedAt = c.lastPublishedAt
		c.lastPublishResult = "SUCCESS"
		cleared := ""
		if c.blocked && c.faultClass != "" {
			// Verified success on the channel that is bound now: the only thing that ends a fault
			// short of binding another channel.
			cleared = c.faultClass
			c.blocked = false
			c.faultClass, c.faultChannelID, c.faultAt, c.faultReason = "", "", time.Time{}, ""
			c.lastProbeAt, c.retryNow = time.Time{}, false
		}
		c.mu.Unlock()
		if callback != nil {
			go callback(count, "SUCCESS")
		}
		if cleared != "" {
			slog.Info("component=voice_counter", "event", "fault_cleared_by_verified_success", "fault_class", cleared, "channel_id", channelID, "renamed", edited,
				"binding_revision", rev, "guild_id", guildID, "guild_row_id", corr.GuildRowID, "server_id", corr.ServerID, "generation", corr.Generation)
		}
		slog.Info("component=voice_counter", "event", "channel_edit_success", "name", name, "known", reading.Known, "renamed", edited,
			"channel_id", channelID, "binding_revision", rev, "guild_id", guildID, "guild_row_id", corr.GuildRowID, "server_id", corr.ServerID, "generation", corr.Generation)
		return nil
	}
	c.updateErrors++
	c.lastPublishResult = "FAILURE"
	c.lastError = counterErrString(err)
	wasFaulted := c.blocked
	retry := handleRenameError(err, c, channelID)
	if wasFaulted {
		// A failed probe leaves the fault exactly as it was and is not retried on a short timer:
		// the next probe is one interval away (or the next confirmed repair).
		c.dirty, c.transientAttempts = false, 0
		retry = 0
	}
	c.mu.Unlock()
	if callback != nil {
		go callback(count, "FAILURE")
	}
	slog.Warn("component=voice_counter", "event", "channel_edit_failed", "probe", probing, "channel_id", channelID, "binding_revision", rev,
		"guild_id", guildID, "guild_row_id", corr.GuildRowID, "server_id", corr.ServerID, "generation", corr.Generation, "err", counterErrString(err))
	if retry > 0 {
		c.schedule(retry)
	}
	return err
}

// permanentCounterFault returns the fault class for errors that retrying can
// never fix: the channel is gone (404 / 10003) or the bot may not manage it
// (403 / 50001 / 50013). Anything else is "" (transient or unknown).
func permanentCounterFault(err error) string {
	var restErr *discordgo.RESTError
	if !errors.As(err, &restErr) {
		return ""
	}
	if restErr.Message != nil {
		switch restErr.Message.Code {
		case discordCodeUnknownChannel:
			return CounterFaultUnknownChannel
		case discordCodeMissingAccess, discordCodeMissingPermission:
			return CounterFaultMissingPermissions
		}
	}
	if restErr.Response != nil {
		switch restErr.Response.StatusCode {
		case 404:
			return CounterFaultUnknownChannel
		case 403:
			return CounterFaultMissingPermissions
		}
	}
	return ""
}

// recordFaultLocked marks a permanent configuration fault. Caller holds c.mu.
func (c *VoiceChannelCounter) recordFaultLocked(class, channelID, reason string) {
	if c.blocked && c.faultClass == class && c.faultChannelID == channelID {
		c.faultReason = reason
		return
	}
	c.faultReason = reason
	c.blocked = true
	c.dirty = false
	c.transientAttempts = 0
	c.faultClass, c.faultChannelID, c.faultAt = class, channelID, time.Now()
	if c.timer != nil {
		c.timer.Stop()
	}
	slog.Error("component=voice_counter", "event", "config_fault", "fault_class", class, "channel_id", channelID,
		"msg", "online counter renames stopped until the channel is repaired", "action", "run /setup repair or re-map the ONLINE_COUNTER route")
	if fn := c.onFault; fn != nil {
		go fn(class, channelID)
	}
}

// handleRenameError classifies a rename failure and returns how long to wait
// before retrying (0 = no automatic retry; the next Publish retries).
// Permanent faults (403, 404, Unknown Channel, missing access) stop renames
// for this channel; 429 honours Retry-After without blocking; 5xx and network
// errors get bounded exponential retries. Caller holds mu.
func handleRenameError(err error, c *VoiceChannelCounter, channelID string) time.Duration {
	if class := permanentCounterFault(err); class != "" {
		c.recordFaultLocked(class, channelID, ChannelFaultReason(err))
		return 0
	}
	var rateErr *discordgo.RateLimitError
	if errors.As(err, &rateErr) && rateErr.RateLimit != nil && rateErr.TooManyRequests != nil {
		wait := rateErr.RetryAfter
		if wait <= 0 {
			wait = 5 * time.Second
		}
		c.retryAfter = time.Now().Add(wait)
		c.dirty = true
		slog.Warn("component=voice_counter", "event", "rate_limited", "wait", wait.String())
		return wait
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == 429 {
		wait := 5 * time.Second
		if h := restErr.Response.Header.Get("Retry-After"); h != "" {
			if secs, perr := strconv.ParseFloat(h, 64); perr == nil && secs > 0 {
				wait = time.Duration(secs * float64(time.Second))
			}
		}
		c.retryAfter = time.Now().Add(wait)
		c.dirty = true
		slog.Warn("component=voice_counter", "event", "rate_limited", "wait", wait.String())
		return wait
	}
	// Transient (5xx, network, unknown): bounded exponential retry.
	c.transientAttempts++
	if c.transientAttempts > maxCounterTransientRetries {
		slog.Warn("component=voice_counter", "event", "retry_budget_exhausted", "attempts", c.transientAttempts, "err", c.lastError)
		c.transientAttempts = 0
		return 0
	}
	base := c.retryBackoff
	if base <= 0 {
		base = 5 * time.Second
	}
	wait := base << (c.transientAttempts - 1)
	c.dirty = true
	slog.Warn("component=voice_counter", "event", "transient_failure", "attempt", c.transientAttempts, "retry_in", wait.String(), "err", c.lastError)
	return wait
}

func counterErrString(err error) string {
	if err == nil {
		return ""
	}
	m := err.Error()
	if len(m) > 200 {
		m = m[:200]
	}
	return m
}
