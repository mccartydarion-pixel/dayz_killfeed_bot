package discord

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Client wraps the Discord session.
type Client struct {
	session *discordgo.Session
	timer   *interactionTimer
	router  *InteractionRouter
	// audience remembers which roles are Champion's own (staff_audience_own_role.go).
	audience audienceCache
}

// New creates a Discord session using the minimally required intents for Phase 1.
func New(token string, membersIntent ...bool) (*Client, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("discord token is required")
	}
	session, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, err
	}
	// GuildInvites (not privileged) feeds invite tracking: INVITE_CREATE keeps the use counts current.
	session.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsGuilds | discordgo.IntentsGuildInvites
	if len(membersIntent) > 0 && membersIntent[0] {
		session.Identify.Intents |= discordgo.IntentsGuildMembers
	}
	timer := newInteractionTimer()
	session.Client.Transport = &timingTransport{base: session.Client.Transport, timer: timer}
	router := newInteractionRouter(timer)
	// The one interaction listener: everything else is a route on the router.
	session.AddHandler(router.Dispatch)
	client := &Client{session: session, timer: timer, router: router}
	client.watchAudienceRoles()
	return client, nil
}

// watchAudienceRoles drops the remembered role owners of a server when its roles are created or
// deleted and when Champion joins or leaves it. These events need no privileged intent.
func (c *Client) watchAudienceRoles() {
	c.session.AddHandler(func(_ *discordgo.Session, e *discordgo.GuildRoleCreate) { c.audience.forget(e.GuildID) })
	c.session.AddHandler(func(_ *discordgo.Session, e *discordgo.GuildRoleDelete) { c.audience.forget(e.GuildID) })
	c.session.AddHandler(func(_ *discordgo.Session, e *discordgo.GuildCreate) { c.audience.forget(e.ID) })
	c.session.AddHandler(func(_ *discordgo.Session, e *discordgo.GuildDelete) { c.audience.forget(e.ID) })
}

// Start connects the bot and registers the /server command.
//
// Open() returns as soon as the gateway handshake (Op 10 Hello) completes; it
// does NOT wait for the READY event that populates session.State.User. Command
// registration needs the bot's application ID from that user, so Start blocks
// (bounded) until READY arrives or a timeout is reached, to avoid the
// "discord application ID is not available" race during startup.
func (c *Client) Start(ctx context.Context) error {
	if c == nil || c.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	if err := c.session.Open(); err != nil {
		return fmt.Errorf("open discord session: %w", err)
	}
	slog.Info("component=discord", "msg", "guild members intent requested in code", "requested", c.session.Identify.Intents&discordgo.IntentsGuildMembers != 0, "developer_portal_required", true)

	if !waitForSessionUser(ctx, c.session, 10*time.Second) {
		slog.Error("component=discord", "msg", "discord application ID is not available after connecting; command registration will fail", "err", "ready_event_timeout")
		return fmt.Errorf("discord application ID is not available: READY event did not arrive in time")
	}

	slog.Info("component=discord", "msg", "connected", "user", c.session.State.User.Username, "bot_user_id", c.session.State.User.ID)
	return nil
}

// waitForSessionUser polls (bounded) for the READY event to populate
// session.State.User, which discordgo delivers asynchronously after Open()
// returns. Returns false if ctx is cancelled or timeout elapses first.
func waitForSessionUser(ctx context.Context, session *discordgo.Session, timeout time.Duration) bool {
	if session == nil {
		return false
	}
	if sessionUserReady(session) {
		return true
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if sessionUserReady(session) {
				return true
			}
			if time.Now().After(deadline) {
				return sessionUserReady(session)
			}
		}
	}
}

// sessionUserReady reports whether State.User has been populated. discordgo
// writes State.Ready (which embeds User) under State's write lock when the
// READY event is handled on the gateway goroutine, so it must be read under the
// read lock.
func sessionUserReady(session *discordgo.Session) bool {
	if session == nil || session.State == nil {
		return false
	}
	session.State.RLock()
	defer session.State.RUnlock()
	return session.State.User != nil
}

// GuildMembersIntentRequested reports whether the session requests the
// privileged intent required for GuildMemberAdd delivery.
func (c *Client) GuildMembersIntentRequested() bool {
	return c != nil && c.session != nil && c.session.Identify.Intents&discordgo.IntentsGuildMembers != 0
}

// BotUsername returns the connected bot's username, or an empty string.
func (c *Client) BotUsername() string {
	if c == nil || c.session == nil || c.session.State == nil || c.session.State.User == nil {
		return ""
	}
	return c.session.State.User.Username
}

// BotID returns the connected bot's user ID, or an empty string.
func (c *Client) BotID() string {
	if c == nil || c.session == nil || c.session.State == nil || c.session.State.User == nil {
		return ""
	}
	return c.session.State.User.ID
}

// Interactions returns the router every slash command, button, form and
// autocomplete handler is registered on. Calls on a nil router are not
// possible: a Client always has one.
func (c *Client) Interactions() *InteractionRouter {
	if c == nil {
		return nil
	}
	return c.router
}

// AddMemberJoinHandler registers a GuildMemberAdd listener.
func (c *Client) AddMemberJoinHandler(fn func(*discordgo.Session, *discordgo.GuildMemberAdd)) {
	if c == nil || c.session == nil {
		return
	}
	c.session.AddHandler(fn)
}

// AddInviteTracking feeds the invite tracker from the gateway: a snapshot when the bot sees a
// guild, new invites as they are created, and member joins/leaves. Joins are handled off the
// gateway goroutine because attributing one is a REST call.
func (c *Client) AddInviteTracking(ctx context.Context, t *InviteTracker) {
	if c == nil || c.session == nil || t == nil {
		return
	}
	c.session.AddHandler(func(_ *discordgo.Session, g *discordgo.GuildCreate) {
		if g != nil && g.Guild != nil {
			go t.Snapshot(g.ID)
		}
	})
	c.session.AddHandler(func(_ *discordgo.Session, e *discordgo.InviteCreate) { t.InviteCreated(e) })
	c.session.AddHandler(func(_ *discordgo.Session, m *discordgo.GuildMemberAdd) {
		if m == nil || m.Member == nil || m.User == nil {
			return
		}
		go func() {
			jctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			t.MemberJoined(jctx, m.GuildID, m.User.ID, m.User.Bot)
		}()
	})
	c.session.AddHandler(func(_ *discordgo.Session, m *discordgo.GuildMemberRemove) {
		if m == nil || m.Member == nil || m.User == nil {
			return
		}
		go func() {
			lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			t.MemberLeft(lctx, m.GuildID, m.User.ID)
		}()
	})
}

// HasGuildCached reports whether guildID is present in this session's local
// gateway state cache (populated by GUILD_CREATE events for every guild the
// bot is currently a member of) - a pure in-memory lookup
// (State.Guild -> RLock + map read), never a Discord REST call. Unlike
// Verify (which calls session.Guild, always a live REST round-trip),
// this is safe to call once per candidate in a loop without risking a
// timeout - see internal/app/saas_api_discord.go's eligible-guilds handler,
// which does exactly that.
func (c *Client) HasGuildCached(guildID string) bool {
	if c == nil || guildID == "" || c.session == nil || c.session.State == nil {
		return false
	}
	_, err := c.session.State.Guild(guildID)
	return err == nil
}

// Verification describes the result of guild/channel/permission validation.
type Verification struct {
	GuildFound   bool
	ChannelFound bool
	Missing      []string
	// GuildLookupFailed is set when the bot could not tell whether it is in the guild: the
	// guild was not in the gateway cache and the REST lookup failed for a reason other than
	// "not a member" (rate limit, timeout, outage). GuildFound is false then, but it is not
	// evidence of anything and must not be stored as "not installed".
	GuildLookupFailed bool
}

// Verify checks that the configured guild and killfeed channel exist and that
// the bot holds the permissions required for future killfeed messages.
// Findings are logged clearly; nothing fails silently.
func (c *Client) Verify(guildID, channelID string) Verification {
	result := Verification{}
	if c == nil || c.session == nil {
		slog.Error("component=discord", "msg", "verification failed: session not initialized")
		return result
	}

	if guildID != "" {
		// Cache-first: the bot's local gateway state (populated in real
		// time by GUILD_CREATE) is authoritative for "is the bot in this
		// guild" and costs no network call, so a cache hit is trusted
		// immediately. Only fall back to a live REST lookup on a cache
		// miss - never let a single flaky/rate-limited REST call alone
		// produce a false "not installed" for a guild the bot is
		// genuinely, visibly already in (the bug this fixes).
		cached := c.HasGuildCached(guildID)
		restChecked := false
		if cached {
			result.GuildFound = true
		} else {
			restChecked = true
			if _, err := c.session.Guild(guildID); err != nil {
				result.GuildLookupFailed = permanentCounterFault(err) == "" // 403/404 is a real answer; anything else is not
				slog.Error("component=discord", "msg", "configured guild not found or not accessible", "guild_id", guildID, "lookup_failed", result.GuildLookupFailed, "err", err.Error())
			} else {
				result.GuildFound = true
			}
		}
		slog.Info("component=discord", "event", "discord_guild_verify",
			"bot_user_id", c.BotID(), "guild_id", guildID,
			"guild_cached", cached, "rest_checked", restChecked, "guild_found", result.GuildFound)
	} else {
		slog.Warn("component=discord", "msg", "DISCORD_GUILD_ID not configured; skipping guild verification")
	}

	if channelID == "" {
		slog.Warn("component=discord", "msg", "KILLFEED_CHANNEL_ID not configured; skipping channel verification")
		return result
	}

	if _, err := c.session.Channel(channelID); err != nil {
		slog.Error("component=discord", "msg", "killfeed channel not found or not accessible", "channel_id", channelID)
		return result
	}
	result.ChannelFound = true
	slog.Info("component=discord", "msg", "killfeed channel verified", "channel_id", channelID)

	userID := ""
	if c.session.State != nil && c.session.State.User != nil {
		userID = c.session.State.User.ID
	}
	if userID == "" {
		slog.Warn("component=discord", "msg", "bot user unavailable; skipping permission validation", "channel_id", channelID)
		return result
	}

	perms, err := c.session.UserChannelPermissions(userID, channelID)
	if err != nil {
		slog.Error("component=discord", "msg", "could not resolve channel permissions", "channel_id", channelID)
		return result
	}

	required := []struct {
		name string
		bit  int64
	}{
		{"View Channel", discordgo.PermissionViewChannel},
		{"Send Messages", discordgo.PermissionSendMessages},
		{"Embed Links", discordgo.PermissionEmbedLinks},
		{"Read Message History", discordgo.PermissionReadMessageHistory},
	}
	for _, req := range required {
		if perms&req.bit == 0 {
			result.Missing = append(result.Missing, req.name)
		}
	}
	if len(result.Missing) > 0 {
		slog.Error("component=discord",
			"msg", "missing killfeed channel permissions",
			"channel_id", channelID,
			"missing", result.Missing,
			"fix", "grant the bot these permissions on the channel (or a role it has), then restart",
		)
	} else {
		slog.Info("component=discord", "msg", "killfeed channel permissions verified", "channel_id", channelID)
	}
	return result
}

// UpdatePresence sets the bot's Discord status and activity (see
// PresenceManager). Presence updates are purely cosmetic: callers must treat
// a returned error as non-fatal and simply retry on the next cycle.
func (c *Client) UpdatePresence(status string, activityType discordgo.ActivityType, text string) error {
	if c == nil || c.session == nil {
		return fmt.Errorf("discord session not initialized")
	}
	return c.session.UpdateStatusComplex(discordgo.UpdateStatusData{
		Status:     status,
		Activities: []*discordgo.Activity{{Name: text, Type: activityType}},
	})
}

// Close shuts down the Discord session.
func (c *Client) Close() error {
	if c == nil || c.session == nil {
		return nil
	}
	return c.session.Close()
}

// Session returns the wrapped Discord session for command registration or future extensions.
func (c *Client) Session() *discordgo.Session {
	if c == nil {
		return nil
	}
	return c.session
}

func ApplicationID(r CommandRegistrar) (string, error) {
	switch v := r.(type) {
	case *CommandBatch:
		if v != nil && v.appID != "" {
			return v.appID, nil
		}
	case *discordgo.Session:
		if v != nil && v.State != nil && v.State.User != nil && v.State.User.ID != "" {
			return v.State.User.ID, nil
		}
	}
	return "", fmt.Errorf("discord application ID is not available")
}
