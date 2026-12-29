package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/featureflags"
	"github.com/yourname/dayz-killfeed/internal/onboarding"
	"github.com/yourname/dayz-killfeed/internal/ranked"
	"github.com/yourname/dayz-killfeed/internal/rankroles"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Rank roles (docs/RANK_ROLES.md): a linked player holds the Discord role of their Ranked tier. The
// ranked engine decides the tier; this worker compares it with what was last put right in Discord.
//
// It is woken by stored events (RP awarded, a season started or reset, a link completed or ended,
// the member role given) and compares once a minute besides, in the database only. Discord is asked
// when something differs, and for one member list an hour to find roles changed by hand.

const (
	rankRoleEvery    = time.Minute      // database comparison, for anything no event reported
	rankRoleSettle   = 2 * time.Second  // events that arrive together become one pass
	rankRoleSweep    = time.Hour        // comparison with Discord's member list
	rankRoleRecheck  = 24 * time.Hour   // per member, only while that list can't be read
	rankRoleWaitLook = time.Hour        // a member who is not let in yet; being let in is an event
	rankRoleGone     = 6 * time.Hour    // left the Discord server; a rejoin is handled at once
	rankRoleBroken   = 10 * time.Minute // a role that is missing or out of reach: nobody asks Discord about the member
	rankRoleBatch    = 50
	rankRoleGiveUp   = 3 // failures in a row that end a pass: Discord is down, not one member
	rankBoardEvery   = time.Minute
)

// rankRoleDiscord is what rank roles ask of Discord.
type rankRoleDiscord interface {
	onboardingDiscord
	Guild(guildID string) (*discordgo.Guild, error)
	CreateRole(guildID string, p *discordgo.RoleParams) (*discordgo.Role, error)
	EditRole(guildID, roleID string, p *discordgo.RoleParams) error
	OrderRoles(guildID string, roles []*discordgo.Role) error
}

type rankRoleSession struct{ onboardingSession }

func (o rankRoleSession) Guild(g string) (*discordgo.Guild, error) { return o.s.Guild(g) }
func (o rankRoleSession) CreateRole(g string, p *discordgo.RoleParams) (*discordgo.Role, error) {
	return o.s.GuildRoleCreate(g, p)
}
func (o rankRoleSession) EditRole(g, r string, p *discordgo.RoleParams) error {
	_, err := o.s.GuildRoleEdit(g, r, p)
	return err
}
func (o rankRoleSession) OrderRoles(g string, roles []*discordgo.Role) error {
	_, err := o.s.GuildRoleReorder(g, roles)
	return err
}

// rankRoleWorker is this process's part of the work. Losing it costs nothing: the first pass after a
// start compares everything.
type rankRoleWorker struct {
	api  rankRoleDiscord
	wake chan struct{}
	// publish serializes making and editing roles, so two presses don't make two sets.
	publish sync.Mutex

	mu      sync.Mutex
	servers map[int64]int64                  // game server -> guild row, for those switched on
	asked   map[int64]bool                   // guild rows an event named
	sweepAt map[int64]time.Time              // next member list
	blind   map[int64]bool                   // the member list can't be read
	tiers   map[int64]map[string]ranked.Tier // last seen, to refresh the boards once per change
	boards  map[int64]time.Time              // last board refresh
}

func (a *App) startRankRoles(ctx context.Context, session *discordgo.Session) {
	if a.RankRoles == nil || session == nil {
		return
	}
	a.rankRoles.api = rankRoleSession{onboardingSession{s: session, bot: a.Discord.BotID}}
	a.rankRoles.wake = make(chan struct{}, 1)
	if a.Ranked != nil {
		a.Ranked.OnChange(a.rankRoleServerChanged)
	}
	a.LinkService.SetLinkObserver(a.rankRoleMemberChanged)
	a.Discord.AddMemberJoinHandler(func(_ *discordgo.Session, m *discordgo.GuildMemberAdd) {
		if m == nil || m.Member == nil || m.User == nil || m.User.Bot {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if _, guildRowID, err := a.Guilds.GetGuild(ctx, m.GuildID); err == nil && guildRowID != 0 {
				a.rankRoleMemberChanged(guildRowID, m.User.ID)
			}
		}()
	})
	go a.singleton(ctx, "rank_roles", a.runRankRoles)
}

// rankRoleServerChanged is called on the kill path: it only takes a note, and only for a server that
// uses rank roles.
func (a *App) rankRoleServerChanged(serverID int64) {
	w := &a.rankRoles
	w.mu.Lock()
	guildRowID := w.servers[serverID]
	w.mu.Unlock()
	if guildRowID != 0 {
		w.ask(guildRowID)
	}
}

// rankRoleMemberChanged makes one member due now: their link or their access changed, or they came back.
func (a *App) rankRoleMemberChanged(guildRowID int64, discordUserID string) {
	if a.RankRoles == nil || a.rankRoles.api == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := a.RankRoles.Recheck(ctx, guildRowID, discordUserID); err != nil {
			slog.Warn("component=rank_roles", "event", "recheck_failed", "guild_id", guildRowID, "err", err.Error())
		}
		a.rankRoles.ask(guildRowID)
	}()
}

func (w *rankRoleWorker) ask(guildRowID int64) {
	w.mu.Lock()
	if w.asked == nil {
		w.asked = map[int64]bool{}
	}
	w.asked[guildRowID] = true
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *rankRoleWorker) takeAsked() map[int64]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	asked := w.asked
	w.asked = nil
	return asked
}

func (a *App) runRankRoles(ctx context.Context) {
	ticker := time.NewTicker(rankRoleEvery)
	defer ticker.Stop()
	a.rankRolePass(ctx, nil)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.rankRolePass(ctx, nil)
		case <-a.rankRoles.wake:
			select {
			case <-ctx.Done():
				return
			case <-time.After(rankRoleSettle):
			}
			if asked := a.rankRoles.takeAsked(); len(asked) > 0 {
				a.rankRolePass(ctx, asked)
			}
		}
	}
}

// rankRolePass works through the Discord servers that use rank roles; only those in only, unless nil.
func (a *App) rankRolePass(ctx context.Context, only map[int64]bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("component=rank_roles", "event", "pass_panic", "err", fmt.Sprint(r))
		}
	}()
	list, err := a.RankRoles.Active(ctx)
	if err != nil {
		slog.Warn("component=rank_roles", "event", "list_failed", "err", err.Error())
		return
	}
	servers := map[int64]int64{}
	list = slices.DeleteFunc(list, func(s rankroles.Settings) bool {
		if !a.guildFlagOn(ctx, s.GuildRowID, featureflags.RankRoles) {
			return true
		}
		servers[s.ServerID] = s.GuildRowID
		return only != nil && !only[s.GuildRowID]
	})
	a.rankRoles.mu.Lock()
	a.rankRoles.servers = servers
	a.rankRoles.mu.Unlock()
	for _, s := range list {
		if ctx.Err() != nil {
			return
		}
		one, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := a.rankRoleGuild(one, s); err != nil && ctx.Err() == nil {
			slog.Warn("component=rank_roles", "event", "guild_failed", "guild_id", s.GuildRowID, "err", err.Error())
		}
		cancel()
	}
}

func (a *App) rankRoleGuild(ctx context.Context, s rankroles.Settings) error {
	blind := a.rankRoleSweepDue(ctx, s)
	members, err := a.RankRoles.Members(ctx, s, "")
	if err != nil {
		return err
	}
	a.rankRoleBoards(ctx, s, members)
	recheck := time.Duration(0)
	if blind {
		recheck = rankRoleRecheck
	}
	now := time.Now()
	due := slices.DeleteFunc(members, func(m rankroles.Member) bool { return !m.Due(s, now, recheck) })
	if len(due) == 0 {
		return nil
	}
	// A rank that changed goes before a routine look and before a retry.
	slices.SortStableFunc(due, func(x, y rankroles.Member) int { return rankRoleTurn(x, s) - rankRoleTurn(y, s) })
	more := len(due) > rankRoleBatch
	due = due[:min(len(due), rankRoleBatch)]
	pass, err := a.newRankRolePass(ctx, s)
	if err != nil {
		return err // Discord doesn't answer: everybody stays due
	}
	failed := 0
	for _, m := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if a.rankRoleApply(ctx, pass, m) {
			failed = 0
		} else if failed++; failed >= rankRoleGiveUp {
			return errors.New("several members in a row failed; the rest wait for the next pass")
		}
	}
	if more {
		a.rankRoles.ask(s.GuildRowID)
	}
	return nil
}

func rankRoleTurn(m rankroles.Member, s rankroles.Settings) int {
	switch {
	case m.Attempts > 0:
		return 2
	case m.GivenRoleID != m.Want(s):
		return 0
	}
	return 1
}

// rankPass is what one pass needs to know about the Discord server, read once.
type rankPass struct {
	s       rankroles.Settings
	roles   []*discordgo.Role
	bot     []string
	access  string   // the member role while onboarding decides who gets in, else ""
	protect []string // roles that are never treated as rank roles, whatever the settings say
}

func (a *App) newRankRolePass(ctx context.Context, s rankroles.Settings) (*rankPass, error) {
	p := &rankPass{s: s}
	var err error
	if p.access, p.protect, err = a.rankRoleGuards(ctx, s); err != nil {
		return nil, err
	}
	if p.roles, err = a.rankRoles.api.Roles(s.DiscordGuildID); err != nil {
		return nil, fmt.Errorf("read roles: %w", err)
	}
	bot, err := a.rankRoles.api.Member(s.DiscordGuildID, a.rankRoles.api.BotID())
	if err != nil {
		return nil, fmt.Errorf("read Champion's roles: %w", err)
	}
	p.bot = bot.Roles
	return p, nil
}

// rankRoleGuards are the roles of member onboarding and of linked accounts. They open the server or
// prove a link, so neither is ever given or taken as a rank.
func (a *App) rankRoleGuards(ctx context.Context, s rankroles.Settings) (access string, protect []string, err error) {
	if a.Onboarding != nil {
		o, err := a.Onboarding.Settings(ctx, s.GuildRowID)
		if err != nil {
			return "", nil, err
		}
		if o.MemberRoleID != "" {
			protect = append(protect, o.MemberRoleID)
		}
		if a.onboardingOn(ctx, o) {
			access = o.MemberRoleID
		}
	}
	if a.setupStore != nil {
		setup, err := a.setupStore.Get(s.DiscordGuildID)
		if err != nil {
			return "", nil, fmt.Errorf("load guild setup: %w", err)
		}
		if setup != nil && setup.VerifiedRoleID != "" {
			protect = append(protect, setup.VerifiedRoleID)
		}
	}
	return access, protect, nil
}

// refusal is why a role can't be used as a rank role, in words for an administrator, or "".
func (p *rankPass) refusal(roleID string) string {
	if slices.Contains(p.protect, roleID) {
		return "that role opens the server or marks linked accounts, so it can't be a rank"
	}
	return onboarding.RoleRefusal(p.roles, p.bot, p.s.DiscordGuildID, roleID)
}

// managed are the roles that may be taken from the member: today's rank roles, and the one they were
// given before the owner chose another.
func (p *rankPass) managed(m rankroles.Member) []string {
	out := p.s.RoleIDs()
	if m.GivenRoleID != "" {
		out = append(out, m.GivenRoleID)
	}
	return slices.DeleteFunc(out, func(id string) bool { return slices.Contains(p.protect, id) })
}

// rankRoleApply makes one member's rank role match their tier. It reports false only when Discord or
// the database failed in a way the next member would meet too.
func (a *App) rankRoleApply(ctx context.Context, p *rankPass, m rankroles.Member) (ok bool) {
	s := p.s
	later := func(reason string, wait time.Duration) {
		slog.Warn("component=rank_roles", "event", "role_failed", "guild_id", s.GuildRowID, "attempt", m.Attempts+1, "err", reason)
		if err := a.RankRoles.Later(ctx, s.GuildRowID, m.DiscordUserID, reason, wait); err != nil {
			slog.Warn("component=rank_roles", "event", "retry_not_recorded", "guild_id", s.GuildRowID, "err", err.Error())
		}
	}
	broken := func(m rankroles.Member) bool {
		want := m.Want(s)
		if want == "" {
			return false
		}
		why := p.refusal(want)
		if why != "" {
			later(repository.TierName(m.Tier)+" role: "+why, rankRoleBroken)
		}
		return why != ""
	}
	if broken(m) {
		return true
	}
	// Discord first, the stored state last: a rank or link that changes meanwhile is not missed.
	dm, err := a.rankRoles.api.Member(s.DiscordGuildID, m.DiscordUserID)
	if err != nil {
		if discordCode(err) == discordgo.ErrCodeUnknownMember {
			if !m.Linked {
				_ = a.RankRoles.Done(ctx, s.GuildRowID, m, "")
				return true
			}
			later("not in the Discord server", rankRoleGone)
			return true
		}
		later("Discord didn't answer: "+shortDiscordError(err), rankroles.Backoff(m.Attempts+1))
		return false
	}
	if m, err = a.RankRoles.Member(ctx, s, m.DiscordUserID); err != nil {
		slog.Warn("component=rank_roles", "event", "member_failed", "guild_id", s.GuildRowID, "err", err.Error())
		return false
	}
	if broken(m) {
		return true
	}
	want := m.Want(s)
	waiting := want != "" && p.access != "" && !slices.Contains(dm.Roles, p.access)
	if waiting {
		want = ""
	}
	change := rankroles.Plan(want, dm.Roles, p.managed(m))
	// The new role comes first, so a failure in between never leaves a ranked player without one.
	if change.Add != "" {
		if err := a.rankRoles.api.AddRole(s.DiscordGuildID, m.DiscordUserID, change.Add); err != nil {
			later("couldn't give the "+repository.TierName(m.Tier)+" role: "+shortDiscordError(err), rankroles.Backoff(m.Attempts+1))
			return discordCode(err) != 0
		}
	}
	for _, id := range change.Remove {
		if err := a.rankRoles.api.RemoveRole(s.DiscordGuildID, m.DiscordUserID, id); err != nil && discordCode(err) != discordgo.ErrCodeUnknownRole {
			later("couldn't take the earlier rank role: "+shortDiscordError(err), rankroles.Backoff(m.Attempts+1))
			return discordCode(err) != 0
		}
	}
	if waiting {
		err = a.RankRoles.Wait(ctx, s.GuildRowID, m.DiscordUserID, rankRoleWaitLook)
	} else {
		err = a.RankRoles.Done(ctx, s.GuildRowID, m, want)
	}
	if err != nil {
		slog.Warn("component=rank_roles", "event", "result_not_recorded", "guild_id", s.GuildRowID, "err", err.Error())
		return false
	}
	if !change.Empty() {
		slog.Info("component=rank_roles", "event", "role_changed", "guild_id", s.GuildRowID, "tier", m.Tier, "from", m.GivenTier, "removed", len(change.Remove))
	}
	return true
}

func discordCode(err error) int {
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Message != nil {
		return rest.Message.Code
	}
	return 0
}

// shortDiscordError is an error an owner can read; it never carries the request.
func shortDiscordError(err error) string {
	var rest *discordgo.RESTError
	if errors.As(err, &rest) {
		switch discordCode(err) {
		case discordgo.ErrCodeMissingPermissions, discordgo.ErrCodeMissingAccess:
			return "Discord says Champion may not. Its role must be above the rank roles and have Manage Roles"
		case discordgo.ErrCodeUnknownRole:
			return "the role no longer exists"
		}
		if rest.Response != nil {
			return "Discord error " + fmt.Sprint(rest.Response.StatusCode)
		}
		return "Discord refused the request"
	}
	return "no connection to Discord"
}

// rankRoleSweepDue compares everybody's roles with Discord's member list when an hour has passed, and
// reports whether that list can't be read.
func (a *App) rankRoleSweepDue(ctx context.Context, s rankroles.Settings) (blind bool) {
	w := &a.rankRoles
	w.mu.Lock()
	due, blind := !time.Now().Before(w.sweepAt[s.GuildRowID]), w.blind[s.GuildRowID]
	w.mu.Unlock()
	if !due {
		return blind
	}
	err := a.rankRoleCompare(ctx, s)
	if err != nil {
		slog.Warn("component=rank_roles", "event", "sweep_failed", "guild_id", s.GuildRowID, "err", err.Error())
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sweepAt == nil {
		w.sweepAt, w.blind = map[int64]time.Time{}, map[int64]bool{}
	}
	w.sweepAt[s.GuildRowID], w.blind[s.GuildRowID] = time.Now().Add(rankRoleSweep), err != nil
	return err != nil
}

func (w *rankRoleWorker) sweepNow(guildRowID int64) {
	w.mu.Lock()
	delete(w.sweepAt, guildRowID)
	w.mu.Unlock()
	w.ask(guildRowID)
}

// rankRoleListed is one member of the Discord server and what has to change about them.
type rankRoleListed struct {
	discord *discordgo.Member
	member  rankroles.Member
	known   bool // linked, or on record
	waiting bool
	change  rankroles.Change
}

// rankRoleList walks Discord's member list and says for each member what is not as it should be. It
// changes nothing.
func (a *App) rankRoleList(ctx context.Context, s rankroles.Settings, each func(rankRoleListed) error) error {
	access, protect, err := a.rankRoleGuards(ctx, s)
	if err != nil {
		return err
	}
	p := &rankPass{s: s, access: access, protect: protect}
	list, err := a.RankRoles.Members(ctx, s, "")
	if err != nil {
		return err
	}
	known := make(map[string]rankroles.Member, len(list))
	for _, m := range list {
		known[m.DiscordUserID] = m
	}
	for after := ""; ; {
		page, err := a.rankRoles.api.Members(s.DiscordGuildID, after, 1000)
		if err != nil {
			return fmt.Errorf("read member list: %w", err)
		}
		for _, dm := range page {
			if dm == nil || dm.User == nil {
				continue
			}
			after = dm.User.ID
			if dm.User.Bot {
				continue
			}
			l := rankRoleListed{discord: dm}
			l.member, l.known = known[dm.User.ID]
			want := ""
			if l.known {
				want = l.member.Want(s)
			}
			if l.waiting = want != "" && access != "" && !slices.Contains(dm.Roles, access); l.waiting {
				want = ""
			}
			l.change = rankroles.Plan(want, dm.Roles, p.managed(l.member))
			if err := each(l); err != nil {
				return err
			}
		}
		if len(page) < 1000 || ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (a *App) rankRoleCompare(ctx context.Context, s rankroles.Settings) error {
	strays := 0
	err := a.rankRoleList(ctx, s, func(l rankRoleListed) error {
		switch {
		case l.change.Empty():
			return nil
		case !l.known:
			strays++ // never linked: somebody gave it by hand, so it is theirs to take
			return nil
		}
		return a.RankRoles.Mismatch(ctx, s.GuildRowID, l.member.DiscordUserID)
	})
	if err != nil {
		return err
	}
	return a.RankRoles.Swept(ctx, s.GuildRowID, strays)
}

// rankRoleBoards refreshes the server ranks panel and the leaderboard when a linked player's tier
// changed, so neither shows an old rank for hours beside a new role.
func (a *App) rankRoleBoards(ctx context.Context, s rankroles.Settings, members []rankroles.Member) {
	now := make(map[string]ranked.Tier, len(members))
	for _, m := range members {
		now[m.DiscordUserID] = m.Tier
	}
	w := &a.rankRoles
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tiers == nil {
		w.tiers, w.boards = map[int64]map[string]ranked.Tier{}, map[int64]time.Time{}
	}
	before, seen := w.tiers[s.GuildRowID]
	changed := false
	for user, tier := range now {
		if old, ok := before[user]; ok && old != tier {
			changed = true
		}
	}
	if !seen {
		w.tiers[s.GuildRowID] = now
		return // a start: the boards refresh by themselves then
	}
	if !changed {
		w.tiers[s.GuildRowID] = now
		return
	}
	if time.Since(w.boards[s.GuildRowID]) < rankBoardEvery {
		return // the earlier tiers stay on record, so the next pass refreshes
	}
	w.tiers[s.GuildRowID], w.boards[s.GuildRowID] = now, time.Now()
	a.refreshRankBoards(context.WithoutCancel(ctx), s.GuildRowID)
}

func (a *App) refreshRankBoards(ctx context.Context, guildRowID int64) {
	if a.rankBoardsRefresh != nil {
		a.rankBoardsRefresh(guildRowID)
		return
	}
	a.ServerRanksBoards.Trigger(guildRowID)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := a.LeaderboardScheduler.RefreshGuild(ctx, guildRowID); err != nil {
			slog.Warn("component=rank_roles", "event", "leaderboard_failed", "guild_id", guildRowID, "err", err.Error())
		}
	}()
}

// --- making the roles ------------------------------------------------------------------------------------

type rankRolePublish struct {
	Created []string `json:"created"`
	// Existing are tiers without a role whose name a role in the server already has. Champion does not
	// make a second one: the owner picks it or renames it.
	Existing []string `json:"existing"`
	Updated  int      `json:"updated"`
	Problems []string `json:"problems"`
	Icons    bool     `json:"icons"` // the server may use role icons
}

func rankIconsAllowed(g *discordgo.Guild) bool {
	return g != nil && slices.Contains(g.Features, discordgo.GuildFeatureRoleIcons)
}

func (a *App) rankRoleParams(s rankroles.Settings, tier ranked.Tier, icons bool, custom map[ranked.Tier][]byte) (*discordgo.RoleParams, error) {
	t := s.Roles[tier]
	color := rankTierColor(tier)
	if t.Color != nil {
		color = *t.Color
	}
	p := &discordgo.RoleParams{Color: &color}
	if !icons || t.Icon == rankroles.IconNone {
		return p, nil
	}
	png := custom[tier]
	if t.Icon != rankroles.IconCustom || len(png) == 0 {
		var err error
		if png, err = rankroles.DefaultIcon(tier); err != nil {
			return nil, err
		}
	}
	icon := pngDataURI(png)
	p.Icon = &icon
	return p, nil
}

// publishRankRoles makes the missing rank roles (create) and gives all of them their colour and icon
// (look). New roles carry no permission at all. It gives no member a role.
func (a *App) publishRankRoles(ctx context.Context, guildRowID int64, create, look bool) (rankRolePublish, error) {
	out := rankRolePublish{Created: []string{}, Existing: []string{}, Problems: []string{}}
	a.rankRoles.publish.Lock()
	defer a.rankRoles.publish.Unlock()
	s, err := a.RankRoles.Settings(ctx, guildRowID)
	if err != nil {
		return out, err
	}
	g, err := a.rankRoles.api.Guild(s.DiscordGuildID)
	if err != nil {
		return out, fmt.Errorf("read server: %w", err)
	}
	out.Icons = rankIconsAllowed(g)
	p, err := a.newRankRolePass(ctx, s)
	if err != nil {
		return out, err
	}
	custom, err := a.RankRoles.CustomIcons(ctx, guildRowID)
	if err != nil {
		return out, err
	}
	exists := func(id string) bool {
		return id != "" && slices.ContainsFunc(p.roles, func(r *discordgo.Role) bool { return r != nil && r.ID == id })
	}
	var made []string // highest rank first
	for i := len(rankroles.Tiers) - 1; i >= 0; i-- {
		tier := rankroles.Tiers[i]
		name, roleID := repository.TierName(tier), s.RoleFor(tier)
		params, err := a.rankRoleParams(s, tier, out.Icons, custom)
		if err != nil {
			return out, err
		}
		switch {
		case exists(roleID):
			if !look {
				continue
			}
			if why := p.refusal(roleID); why != "" {
				out.Problems = append(out.Problems, name+": "+why)
				continue
			}
			if err := a.rankRoles.api.EditRole(s.DiscordGuildID, roleID, params); err != nil {
				out.Problems = append(out.Problems, name+": "+shortDiscordError(err))
				continue
			}
			out.Updated++
		case !create:
		case slices.ContainsFunc(p.roles, func(r *discordgo.Role) bool { return r != nil && strings.EqualFold(strings.TrimSpace(r.Name), name) }):
			out.Existing = append(out.Existing, name)
		default:
			none, no := int64(0), false
			params.Name, params.Permissions, params.Hoist, params.Mentionable = name, &none, &no, &no
			role, err := a.rankRoles.api.CreateRole(s.DiscordGuildID, params)
			if err != nil {
				out.Problems = append(out.Problems, name+": "+shortDiscordError(err))
				continue
			}
			if err := a.RankRoles.SetRole(ctx, guildRowID, tier, role.ID); err != nil {
				return out, fmt.Errorf("the %s role was made in Discord but could not be saved: %w", name, err)
			}
			made = append(made, role.ID)
			out.Created = append(out.Created, name)
		}
	}
	slices.Reverse(out.Created)
	slices.Reverse(out.Existing)
	if len(made) > 1 {
		if err := a.orderRankRoles(s.DiscordGuildID, made); err != nil {
			out.Problems = append(out.Problems, "The new roles may be in the wrong order: "+shortDiscordError(err))
		}
	}
	return out, nil
}

// orderRankRoles puts new roles in order, highest first, using only the places they already have, so
// no other role moves.
func (a *App) orderRankRoles(discordGuildID string, highestFirst []string) error {
	roles, err := a.rankRoles.api.Roles(discordGuildID)
	if err != nil {
		return err
	}
	byID := map[string]*discordgo.Role{}
	var places []int
	for _, r := range roles {
		if r != nil && slices.Contains(highestFirst, r.ID) {
			byID[r.ID] = r
			places = append(places, r.Position)
		}
	}
	slices.Sort(places)
	slices.Reverse(places)
	if len(places) != len(highestFirst) {
		return errors.New("a new role is missing")
	}
	if len(slices.Compact(slices.Clone(places))) != len(places) {
		// New roles can share one place; Discord then shows the one made first on top, which is ours.
		return nil
	}
	var move []*discordgo.Role
	for i, id := range highestFirst {
		if r := *byID[id]; r.Position != places[i] {
			r.Position = places[i]
			move = append(move, &r)
		}
	}
	if len(move) == 0 {
		return nil
	}
	return a.rankRoles.api.OrderRoles(discordGuildID, move)
}
