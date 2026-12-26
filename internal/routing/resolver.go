// Package routing resolves a Champion feature (a stable route key such as
// KILLFEED) to the Discord channel an installation configured for it - the
// runtime side of the SaaS installation_channel_routes table
// (internal/repository/saas_channel_routes_repository.go).
//
// Resolution is always keyed by (guild, DayZ server), never by guild alone:
// one Discord guild can host several DayZ servers, each with its own
// installation and its own routes.
package routing

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Stable route keys - identical to the SaaS API's route_key vocabulary
// (internal/app/saas_channel_layout.go's championDestinations). Runtime
// publishers migrated onto the resolver so far: KILLFEED, LINK_GAMERTAG,
// STATS_LEADERBOARDS, AUTO_LEADERBOARD, ADMIN_LOGS, HITFEED, CONNECTIONS,
// PVE_FEED, BOUNTY and BOUNTY_TRACKING (see
// docs/SAAS_RUNTIME_ROUTING.md); the rest are declared here so later
// migrations reuse one vocabulary.
const (
	RouteKillfeed          = "KILLFEED"
	RoutePveFeed           = "PVE_FEED"
	RouteLinkGamertag      = "LINK_GAMERTAG"
	RouteStatsLeaderboards = "STATS_LEADERBOARDS"
	RouteAutoLeaderboard   = "AUTO_LEADERBOARD"
	RouteServerRanks       = "SERVER_RANKS"
	RouteHitfeed           = "HITFEED"
	RouteBounty            = "BOUNTY"
	RouteBountyTracking    = "BOUNTY_TRACKING"
	RouteHeatmaps          = "HEATMAPS"
	RouteEconomy           = "ECONOMY"
	RouteShop              = "SHOP"
	RouteConnections       = "CONNECTIONS"
	RouteBuildFeed         = "BUILD_FEED"
	RouteAdminAlerts       = "ADMIN_ALERTS"
	RouteAdminLogs         = "ADMIN_LOGS"
	RouteServerStatus      = "SERVER_STATUS"
	// RouteEvents is where owner-built events are announced: the "upcoming" card when one is
	// scheduled, the "started" card when it goes live, and the results when it ends.
	RouteEvents = "EVENTS"
	// RouteFactionRecruitment is where faction leaders publish their recruitment card
	// (one embed per faction with a Join / Apply button; docs/FACTIONS.md "Recruitment").
	RouteFactionRecruitment = "FACTION_RECRUITMENT"
	// RoutePerkStore is where the perk store posts a shout-out when a player buys an offer
	// (docs/PERK_STORE.md).
	RoutePerkStore = "DONATION_PERKS"
	// RouteOnlineCounter points at the online-players voice counter channel
	// (a voice channel whose name is the count; never a message route).
	RouteOnlineCounter = "ONLINE_COUNTER"
)

// RouteStore is the persistence lookup the Resolver caches in front of -
// implemented by repository.ChannelRouteRepository.ResolveChannel.
type RouteStore interface {
	ResolveChannel(ctx context.Context, guildRowID, serverID int64, routeKey string) (channelID string, found bool, err error)
}

// DefaultTTL bounds how stale a cached route can be when nothing invalidates
// it explicitly: a route changed by another process (or a direct DB edit)
// takes effect within this window. In-process changes made through the SaaS
// API call InvalidateAll and take effect on the very next lookup.
const DefaultTTL = 30 * time.Second

// maxEntries caps the cache; it holds at most (servers x route keys)
// entries in practice, so hitting this means something is wrong - pruning
// expired entries first, then dropping everything, keeps memory bounded
// without ever serving a wrong answer.
const maxEntries = 4096

type cacheKey struct {
	guildRowID, serverID int64
	routeKey             string
}

type cacheEntry struct {
	channelID string
	found     bool
	expires   time.Time
}

// Resolver is a short-lived read-through cache over a RouteStore. It never
// caches errors, and both hits and misses expire after the TTL, so there is
// no permanent stale state. A nil *Resolver resolves nothing.
//
// The cache-hit path takes only a read lock (RWMutex, not a plain Mutex): a
// cache hit is the overwhelmingly common case once a route has been resolved
// once (every server worker re-resolves its own routes on essentially every
// event), and a plain Mutex would serialize every concurrent hit across
// every guild/server/route-key in the process on one exclusive lock even
// though a hit only ever reads the map. Only a miss (first lookup, or after
// TTL expiry) takes the write lock, to write the freshly-resolved entry
// back. Benchmarked (BenchmarkResolverCacheHit*, docs/PERFORMANCE.md): both
// forms are sub-microsecond and allocation-free on a cache hit, well under
// the <5ms target - the RWMutex change is about concurrent scalability
// across many simultaneous callers, not single-call latency.
type Resolver struct {
	store RouteStore
	ttl   time.Duration
	now   func() time.Time

	mu      sync.RWMutex
	entries map[cacheKey]cacheEntry
	// generation counts InvalidateAll calls. A store read that began under an
	// earlier generation is never written into the cache (see Resolve).
	generation uint64

	hits   atomic.Int64
	misses atomic.Int64
}

// NewResolver builds a Resolver; ttl <= 0 uses DefaultTTL.
func NewResolver(store RouteStore, ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Resolver{store: store, ttl: ttl, now: time.Now, entries: make(map[cacheKey]cacheEntry)}
}

// Resolve returns the channel configured for routeKey on the installation
// owning (guildRowID, serverID) - guildRowID is the internal guilds.id and
// serverID the game_servers.id, exactly the identifiers a server worker
// already holds. found=false means no route is configured (callers apply
// their own legacy fallback); a non-nil error means the lookup itself
// failed, which callers should also treat as "fall back", never as fatal.
func (r *Resolver) Resolve(ctx context.Context, guildRowID, serverID int64, routeKey string) (string, bool, error) {
	if r == nil || r.store == nil || guildRowID <= 0 || serverID <= 0 || routeKey == "" {
		return "", false, nil
	}
	key := cacheKey{guildRowID, serverID, routeKey}
	now := r.now()

	r.mu.RLock()
	e, ok := r.entries[key]
	generation := r.generation
	r.mu.RUnlock()
	if ok && now.Before(e.expires) {
		r.hits.Add(1)
		return e.channelID, e.found, nil
	}
	r.misses.Add(1)

	channelID, found, err := r.store.ResolveChannel(ctx, guildRowID, serverID, routeKey)
	if err != nil {
		return "", false, err
	}

	r.mu.Lock()
	if r.generation != generation {
		// InvalidateAll ran while the store was being read: a route changed in
		// this process, and the answer above may describe the route before the
		// change. It is neither returned nor cached. The store is read once
		// more; if the routes change again during that read, its answer is
		// returned without being cached, so the next lookup reads afresh.
		generation = r.generation
		r.mu.Unlock()
		channelID, found, err = r.store.ResolveChannel(ctx, guildRowID, serverID, routeKey)
		if err != nil {
			return "", false, err
		}
		r.mu.Lock()
		if r.generation != generation {
			r.mu.Unlock()
			return channelID, found, nil
		}
	}
	if len(r.entries) >= maxEntries {
		for k, e := range r.entries {
			if !now.Before(e.expires) {
				delete(r.entries, k)
			}
		}
		if len(r.entries) >= maxEntries {
			r.entries = make(map[cacheKey]cacheEntry)
		}
	}
	r.entries[key] = cacheEntry{channelID: channelID, found: found, expires: now.Add(r.ttl)}
	r.mu.Unlock()
	return channelID, found, nil
}

// InvalidateAll drops every cached entry so the next lookup re-reads the
// store. Called after any in-process route or installation-server change.
func (r *Resolver) InvalidateAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.entries = make(map[cacheKey]cacheEntry)
	r.generation++
	r.mu.Unlock()
}

// Invalidate drops the cached entries of one guild's route (every server of that guild) and
// nothing else, so a confirmed repair of one route does not make every other guild and route
// re-read the store. A store read in flight for any key is still not cached (the generation
// moves, as with InvalidateAll), so an answer from before the change can never be kept.
// routeKey "" drops every route of the guild.
func (r *Resolver) Invalidate(guildRowID int64, routeKey string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	for k := range r.entries {
		if k.guildRowID == guildRowID && (routeKey == "" || k.routeKey == routeKey) {
			delete(r.entries, k)
		}
	}
	r.generation++
	r.mu.Unlock()
}

// Stats is a point-in-time snapshot of resolver cache performance
// (Champion Performance Phase 1, section 35 "route cache hit rate"). Counts
// are cumulative since the Resolver was created and never reset.
type Stats struct {
	Hits, Misses int64
	Entries      int
}

// HitRate returns Hits/(Hits+Misses), or 0 when there have been no lookups
// yet.
func (s Stats) HitRate() float64 {
	total := s.Hits + s.Misses
	if total == 0 {
		return 0
	}
	return float64(s.Hits) / float64(total)
}

// Stats returns the resolver's current cache hit/miss counters and entry
// count, for the internal performance snapshot (docs/PERFORMANCE.md).
func (r *Resolver) Stats() Stats {
	if r == nil {
		return Stats{}
	}
	r.mu.RLock()
	entries := len(r.entries)
	r.mu.RUnlock()
	return Stats{Hits: r.hits.Load(), Misses: r.misses.Load(), Entries: entries}
}
