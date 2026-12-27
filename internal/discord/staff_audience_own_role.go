package discord

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Champion's own integration role, and the member lookups of the staff audience check
// (Phase 2.3, section 1).
//
// Discord gives every bot one managed role when it joins a server. The role object names its
// owner in tags.bot_id ("the id of the bot this role belongs to", Discord developer docs,
// Permissions > Role Tags Structure). discordgo v0.29.0 decodes roles into discordgo.Role, which
// has Managed and no tags, both over REST and in the gateway state, so the tags are read here
// with one raw GET /guilds/{id}/roles through the same session (same token, same rate limiter).
//
// Only "managed AND tags.bot_id == this bot's user id" is Champion's role. A managed flag alone
// is not: every other bot's role, the Booster role and linked or purchasable roles are managed
// too. A role's name, colour and position are never read.

const (
	// audienceLookupTimeout bounds every Discord request of one audience check together.
	audienceLookupTimeout = 8 * time.Second
	// ownRoleCacheTTL is how long a successful tags read answers checks that are not fresh (every
	// alert send). This remembers whose role it is, never that a channel is private: the guild,
	// the channel's overwrites, the Staff-page mapping and the members added by name are read
	// again for every check. A role's owner never changes and a role id is never reused, so an
	// old answer can only miss a role created since (Champion was removed and invited again);
	// a role created or deleted, or the server joined or left, drops it at once
	// (watchAudienceRoles). A fresh check never uses it.
	ownRoleCacheTTL = 5 * time.Minute
	// ownRoleFailureTTL is how long a failed tags read is remembered, so that a server whose
	// roles cannot be listed is not asked once per alert.
	ownRoleFailureTTL = 30 * time.Second
	// audienceGatewayMaxSilence is how long after Discord's last heartbeat answer the gateway
	// state still counts as current (Discord asks for a heartbeat about every 41 seconds).
	audienceGatewayMaxSilence = 90 * time.Second
)

type ownRoleAnswer struct {
	roles map[string]bool
	known bool
	at    time.Time
}

// audienceCache holds the only thing the staff audience check reuses between checks that are not
// fresh: which roles Discord's tags attribute to this bot. The zero value is ready to use.
type audienceCache struct {
	mu  sync.Mutex
	own map[string]ownRoleAnswer // by guild id
	// generation counts forget calls: an answer asked for before one is not remembered after it.
	generation uint64
	now        func() time.Time // tests
}

// forget drops what is remembered about guildID.
func (a *audienceCache) forget(guildID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.own, guildID)
	a.generation++
}

func (a *audienceCache) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// roleWithTags is the part of Discord's role object the identity check reads.
type roleWithTags struct {
	ID      string `json:"id"`
	Managed bool   `json:"managed"`
	Tags    *struct {
		BotID string `json:"bot_id"`
	} `json:"tags"`
}

// ownRolesFromJSON returns the ids of the roles in body (Discord's answer to GET guild roles)
// that are managed and whose tags name botID. known is false when body is not the complete role
// list of guildID: not a JSON array, or without the server's @everyone role, which every role
// list contains.
func ownRolesFromJSON(body []byte, guildID, botID string) (own map[string]bool, known bool) {
	if guildID == "" || botID == "" {
		return nil, false
	}
	var roles []roleWithTags
	if err := json.Unmarshal(body, &roles); err != nil {
		return nil, false
	}
	own = map[string]bool{}
	everyone := false
	for _, r := range roles {
		if r.ID == guildID {
			everyone = true
		}
		if r.ID != "" && r.Managed && r.Tags != nil && r.Tags.BotID == botID {
			own[r.ID] = true
		}
	}
	if !everyone {
		return nil, false
	}
	return own, true
}

// championOwnRoles returns the roles of guildID that Discord attributes to this bot. known is
// false when Discord could not be asked or its answer was incomplete; the caller then trusts no
// role on that ground. fresh always asks Discord; otherwise an answer younger than its TTL is
// reused.
func (c *Client) championOwnRoles(ctx context.Context, guildID, botID string, fresh bool) (map[string]bool, bool) {
	if c == nil || c.session == nil || guildID == "" || botID == "" {
		return nil, false
	}
	cache := &c.audience
	cache.mu.Lock()
	got, ok := cache.own[guildID]
	now, generation := cache.clock(), cache.generation
	cache.mu.Unlock()
	if !fresh {
		if ok {
			ttl := ownRoleFailureTTL
			if got.known {
				ttl = ownRoleCacheTTL
			}
			if age := now.Sub(got.at); age >= 0 && age < ttl {
				return got.roles, got.known
			}
		}
	}
	var own map[string]bool
	known := false
	endpoint := discordgo.EndpointGuildRoles(guildID)
	if body, err := c.session.RequestWithBucketID("GET", endpoint, nil, endpoint, audienceRequest(ctx)...); err == nil {
		own, known = ownRolesFromJSON(body, guildID, botID)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.generation == generation {
		if cache.own == nil {
			cache.own = map[string]ownRoleAnswer{}
		}
		cache.own[guildID] = ownRoleAnswer{roles: own, known: known, at: cache.clock()}
	}
	return own, known
}

// audienceRequest are the options of every Discord request the check makes: ended by ctx, and a
// rate-limit answer is a failed lookup (the content is held) instead of a sleep ctx cannot end.
func audienceRequest(ctx context.Context) []discordgo.RequestOption {
	return []discordgo.RequestOption{discordgo.WithContext(ctx), discordgo.WithRetryOnRatelimit(false)}
}

// audienceMemberRoles returns the roles of a member added to a staff channel by name: always
// Discord's answer now, never the gateway state and never a remembered one. Without the
// privileged Guild Members intent Discord does not tell the bot that a member lost a role, so
// anything kept here could go on approving a former staff member. Only a channel that admits
// people by name costs these requests, at most audienceMaxMemberChecks per check. An error
// leaves the member unverified.
func (c *Client) audienceMemberRoles(ctx context.Context, guildID, userID string) ([]string, error) {
	if guildID == "" || userID == "" {
		return nil, fmt.Errorf("guild id and user id are required")
	}
	body, err := c.session.RequestWithBucketID("GET", discordgo.EndpointGuildMember(guildID, userID), nil, discordgo.EndpointGuildMember(guildID, ""), audienceRequest(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("fetch guild member: %w", err)
	}
	var member struct {
		Roles *[]string `json:"roles"`
	}
	if err := json.Unmarshal(body, &member); err != nil || member.Roles == nil {
		return nil, fmt.Errorf("fetch guild member: incomplete answer")
	}
	return *member.Roles, nil
}

// audienceBotRoles returns the roles Champion holds, which approve nobody
// (StaffAudienceInput.BotRoles). botGuildRoles stays the source for Champion's own permissions;
// this one never writes to the gateway state and is bounded like every request of the check.
func (c *Client) audienceBotRoles(ctx context.Context, guildID, botID string) ([]string, error) {
	if member, err := c.session.State.Member(guildID, botID); err == nil && member != nil {
		c.session.State.RLock()
		defer c.session.State.RUnlock()
		return append([]string{}, member.Roles...), nil
	}
	return c.audienceMemberRoles(ctx, guildID, botID)
}

// gatewayCurrent reports whether the gateway state may answer for Discord: the connection is up
// and Discord answered a heartbeat recently. While it is down the state keeps the last thing it
// heard, so a channel opened meanwhile would still look private; the check then asks over REST.
// It never waits: discordgo holds the session lock for a whole reconnect.
func (c *Client) gatewayCurrent() bool {
	if c.session.State == nil || !c.session.TryRLock() {
		return false
	}
	defer c.session.RUnlock()
	return c.session.DataReady && time.Since(c.session.LastHeartbeatAck) < audienceGatewayMaxSilence
}
