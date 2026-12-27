package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/support"
)

// Discord side of general support tickets (docs/SUPPORT_TICKETS.md "Discord sync"). Every message is
// stored first, whichever side it came from; this desk then posts it in the ticket's channel. The
// buttons write through the same service as the website.

const (
	supportDeskInterval = time.Minute
	supportDeskBatch    = 20
)

// supportDeskStore is the persistence the desk needs (*repository.SupportTicketRepository).
type supportDeskStore interface {
	ClaimChannel(ctx context.Context, now time.Time) (*repository.SupportChannelJob, error)
	ReleaseChannel(ctx context.Context, ticketID int64, attempts int, now time.Time) error
	SetChannel(ctx context.Context, ticketID int64, channelID string) (bool, error)
	ForgetChannel(ctx context.Context, ticketID int64, channelID string) error
	ClaimPost(ctx context.Context, now time.Time) (*repository.SupportPostJob, error)
	MarkPosted(ctx context.Context, messageID int64, discordMessageID string) error
	ReleasePost(ctx context.Context, messageID int64, attempts int, now time.Time) error
	ClaimExpiredChannel(ctx context.Context, now time.Time) (*repository.SupportChannelJob, error)
	SupportCategory(ctx context.Context, guildRowID int64) (string, error)
	SaveSupportCategory(ctx context.Context, guildRowID int64, categoryID string) error
	WithGuildLock(ctx context.Context, guildRowID int64, fn func() error) error
	ClaimPanel(ctx context.Context, now time.Time) (*repository.SupportPanelJob, error)
	Panel(ctx context.Context, guildRowID int64) (repository.SupportPanel, error)
	SavePanel(ctx context.Context, guildRowID int64, p repository.SupportPanel) error
	EndPanel(ctx context.Context, j repository.SupportPanelJob, failed bool, now time.Time) error
}

// supportRoleStore holds the Owner and Staff roles order tickets and support tickets share.
type supportRoleStore interface {
	TicketDiscordSetup(ctx context.Context, guildRowID int64) (repository.ShopTicketDiscordSetup, error)
	SaveTicketDiscordSetup(ctx context.Context, guildRowID int64, s repository.ShopTicketDiscordSetup) error
}

type supportDesk struct {
	store   supportDeskStore
	roles   supportRoleStore
	api     discord.SupportPanelAPI
	siteURL string
	now     func() time.Time
	kick    chan struct{}
	// setupMu is the order desk's lock: both desks create the same two roles.
	setupMu *sync.Mutex
}

func newSupportDesk(store supportDeskStore, roles supportRoleStore, api discord.SupportPanelAPI, siteURL string, setupMu *sync.Mutex) *supportDesk {
	return &supportDesk{store: store, roles: roles, api: api, siteURL: siteURL, now: time.Now, kick: make(chan struct{}, 1), setupMu: setupMu}
}

// wake asks for a pass now (the timer does one anyway). Safe on a nil desk.
func (d *supportDesk) wake() {
	if d == nil {
		return
	}
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

func (d *supportDesk) run(ctx context.Context) {
	tick := time.NewTicker(supportDeskInterval)
	defer tick.Stop()
	for {
		d.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-d.kick:
		}
	}
}

func (d *supportDesk) warn(event string, ticketID int64, err error, attrs ...any) {
	slog.Warn("component=support_discord", append([]any{"event", event, "ticket_id", ticketID, "err", err.Error()}, attrs...)...)
}

// pass keeps the public support channels, creates missing ticket channels, posts pending replies and removes the channels of closed tickets.
func (d *supportDesk) pass(parent context.Context) {
	each := func(event string, step func(context.Context) (bool, error)) {
		for i := 0; i < supportDeskBatch && parent.Err() == nil; i++ {
			ctx, cancel := context.WithTimeout(parent, 2*shopDeskTimeout)
			more, err := step(ctx)
			cancel()
			if err != nil {
				if parent.Err() == nil {
					d.warn(event, 0, err)
				}
				return
			}
			if !more {
				return
			}
		}
		// The batch was full: come back soon instead of waiting for the timer.
		d.wake()
	}
	each("panel_step_failed", d.nextPanel)
	each("channel_step_failed", d.nextChannel)
	each("post_step_failed", d.nextPost)
	each("cleanup_step_failed", d.nextExpired)
}

func supportChannelGone(err error) bool {
	return discordGone(err, discordgo.ErrCodeUnknownChannel)
}

func (d *supportDesk) nextChannel(ctx context.Context) (bool, error) {
	job, err := d.store.ClaimChannel(ctx, d.now())
	if err != nil || job == nil {
		return false, err
	}
	if err := d.openChannel(ctx, *job); err != nil {
		d.warn("channel_failed", job.Ticket.ID, err, "attempt", job.Attempts, "action", "the bot needs Manage Roles and Manage Channels on this Discord server")
		return true, d.store.ReleaseChannel(ctx, job.Ticket.ID, job.Attempts, d.now())
	}
	return true, nil
}

// ensureSupportPlace makes sure the server has the two ticket roles and the support category. The
// caller holds the server's lock (WithGuildLock).
func (d *supportDesk) ensureSupportPlace(ctx context.Context, guildRowID int64, discordGuildID string) (setup repository.ShopTicketDiscordSetup, category string, err error) {
	d.setupMu.Lock()
	defer d.setupMu.Unlock()
	stored, err := d.roles.TicketDiscordSetup(ctx, guildRowID)
	if err != nil {
		return setup, "", fmt.Errorf("load ticket setup: %w", err)
	}
	var warning error
	setup, warning, err = discord.EnsureTicketRoles(d.api, discordGuildID, stored)
	// Whatever was created is remembered even when a later step failed, so it is never created twice.
	if setup != stored {
		if serr := d.roles.SaveTicketDiscordSetup(ctx, guildRowID, setup); serr != nil {
			return setup, "", fmt.Errorf("save ticket setup: %w", serr)
		}
	}
	if err != nil {
		return setup, "", err
	}
	if warning != nil {
		slog.Warn("component=support_discord", "event", "owner_role_not_assigned", "guild_row_id", guildRowID, "err", warning.Error())
	}
	storedCategory, err := d.store.SupportCategory(ctx, guildRowID)
	if err != nil {
		return setup, "", fmt.Errorf("load support category: %w", err)
	}
	category, err = discord.EnsureSupportCategory(d.api, discordGuildID, storedCategory, setup)
	if category != "" && category != storedCategory {
		if serr := d.store.SaveSupportCategory(ctx, guildRowID, category); serr != nil {
			return setup, "", fmt.Errorf("save support category: %w", serr)
		}
	}
	if err != nil {
		return setup, "", err
	}
	return setup, category, nil
}

func (d *supportDesk) openChannel(ctx context.Context, job repository.SupportChannelJob) error {
	var setup repository.ShopTicketDiscordSetup
	var category string
	err := d.store.WithGuildLock(ctx, job.GuildRowID, func() (err error) {
		setup, category, err = d.ensureSupportPlace(ctx, job.GuildRowID, job.DiscordGuildID)
		return err
	})
	if err != nil {
		return err
	}
	channelID, err := discord.CreateSupportChannel(d.api, job, setup, category, d.siteURL)
	if err != nil {
		return err
	}
	ok, err := d.store.SetChannel(ctx, job.Ticket.ID, channelID)
	if err != nil || !ok {
		// Not recorded: this channel would be a stray the bot never posts in or removes.
		if derr := d.api.ChannelDelete(channelID); derr != nil {
			d.warn("stray_channel", job.Ticket.ID, derr, "channel_id", channelID)
		}
		return err
	}
	slog.Info("component=support_discord", "event", "channel_created", "ticket_id", job.Ticket.ID)
	return nil
}

func (d *supportDesk) nextPost(ctx context.Context) (bool, error) {
	job, err := d.store.ClaimPost(ctx, d.now())
	if err != nil || job == nil {
		return false, err
	}
	setup, err := d.roles.TicketDiscordSetup(ctx, job.GuildRowID)
	if err != nil {
		return false, err // the lease runs out and the reply is retried
	}
	channelID := *job.Ticket.DiscordChannelID
	msg, err := d.api.ChannelMessageSendComplex(channelID, discord.BuildSupportMessage(*job, setup))
	if err == nil {
		return true, d.store.MarkPosted(ctx, job.Message.ID, msg.ID)
	}
	d.warn("post_failed", job.Ticket.ID, err, "attempt", job.Attempts)
	if supportChannelGone(err) {
		if ferr := d.store.ForgetChannel(ctx, job.Ticket.ID, channelID); ferr != nil {
			return true, ferr
		}
	}
	return true, d.store.ReleasePost(ctx, job.Message.ID, job.Attempts, d.now())
}

func (d *supportDesk) nextExpired(ctx context.Context) (bool, error) {
	job, err := d.store.ClaimExpiredChannel(ctx, d.now())
	if err != nil || job == nil {
		return false, err
	}
	channelID := *job.Ticket.DiscordChannelID
	if err := d.api.ChannelDelete(channelID); err != nil && !supportChannelGone(err) {
		d.warn("channel_delete_failed", job.Ticket.ID, err) // tried again in an hour
		return true, nil
	}
	return true, d.store.ForgetChannel(ctx, job.Ticket.ID, channelID)
}

// startSupportDesk starts the desk on a connected session, after the order desk it shares a lock with.
func (a *App) startSupportDesk(ctx context.Context, session *discordgo.Session) {
	orders := a.shopOrderDesk.Load()
	if a.supportRepo == nil || a.shopConfirmationRepo == nil || session == nil || orders == nil {
		return
	}
	desk := newSupportDesk(a.supportRepo, a.shopConfirmationRepo, discord.ShopTicketSession{S: session}, a.siteURL(), &orders.setupMu)
	a.supportDesk.Store(desk)
	go desk.run(ctx)
}

const (
	supportTextNotYours = "This ticket isn't yours to answer, or it no longer exists."
	supportTextClosed   = "This ticket is already closed."
)

// supportPresser decides who a Discord user is on a ticket: its player (with the verified link still
// in place), staff (the Staff role, the Owner role or the Discord server owner), or nobody.
func supportPresser(d repository.SupportDiscordTicket, setup repository.ShopTicketDiscordSetup, userID string, memberRoles []string, guildOwnerID string) (support.Actor, bool) {
	if userID == d.Ticket.OpenedByDiscordID {
		return support.Actor{DiscordID: userID, Via: support.ViaDiscord, Player: &repository.SupportPlayer{PlayerID: d.Ticket.PlayerID, DiscordID: userID}}, d.OpenerLinked
	}
	staff := guildOwnerID != "" && userID == guildOwnerID
	for _, role := range []string{setup.StaffRoleID, setup.OwnerRoleID} {
		staff = staff || (role != "" && slices.Contains(memberRoles, role))
	}
	return support.Actor{DiscordID: userID, Via: support.ViaDiscord}, staff
}

func supportReplyFailure(err error) string {
	var invalid support.InvalidError
	switch {
	case errors.As(err, &invalid):
		return "Write a message of up to 1,500 characters."
	case errors.Is(err, repository.ErrSupportTicketNotFound), errors.Is(err, repository.ErrSupportOrderTicket):
		return supportTextNotYours
	case errors.Is(err, repository.ErrSupportTicketClosed):
		return supportTextClosed
	case errors.Is(err, repository.ErrSupportTooFast):
		return "You are sending messages too fast. Try again later."
	case errors.Is(err, repository.ErrSupportTicketFull):
		return "This ticket has reached its message limit. Close it and open a new one."
	case errors.Is(err, repository.ErrSupportSuspended):
		return "Support is paused on this server right now."
	}
	return ""
}

// HandleSupportInteraction handles the Reply and Close buttons and the reply form.
func (a *App) HandleSupportInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i == nil || a.Support == nil || a.supportRepo == nil || a.shopConfirmationRepo == nil {
		return
	}
	var customID string
	switch i.Type {
	case discordgo.InteractionMessageComponent:
		customID = i.MessageComponentData().CustomID
	case discordgo.InteractionModalSubmit:
		customID = i.ModalSubmitData().CustomID
	default:
		return
	}
	reply := func(text string) { discord.RespondEphemeral(s, i, text) }
	action, ticketID, ok := discord.ParseSupportCustomID(customID)
	if !ok || (action == discord.SupportActionReplyModal) != (i.Type == discordgo.InteractionModalSubmit) {
		reply(discord.ReplyButtonExpired)
		return
	}
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		reply(supportTextNotYours)
		return
	}
	if action == discord.SupportActionReply {
		// Discord needs the form as the first answer; who may answer is checked when it is submitted.
		_ = discord.RespondModal(s, i, discord.BuildSupportReplyModal(ticketID, support.MaxMessage))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), economyTimeout)
	defer cancel()
	fail := func(what string, err error) {
		if text := supportReplyFailure(err); text != "" {
			reply(text)
			return
		}
		slog.Warn("component=support_discord", "event", what, "ticket_id", ticketID, "err", err.Error())
		reply(discord.ReplyTryAgain)
	}
	found, err := a.supportRepo.TicketInGuild(ctx, ticketID, i.GuildID)
	if err != nil {
		fail("ticket_lookup_failed", err)
		return
	}
	setup, err := a.shopConfirmationRepo.TicketDiscordSetup(ctx, found.GuildRowID)
	if err != nil {
		fail("setup_lookup_failed", err)
		return
	}
	ownerID := ""
	if s != nil {
		// A failed lookup only means the owner needs one of the two roles for this press.
		ownerID, _ = discord.ShopTicketSession{S: s}.GuildOwnerID(i.GuildID)
	}
	actor, allowed := supportPresser(found, setup, i.Member.User.ID, i.Member.Roles, ownerID)
	if !allowed {
		reply(supportTextNotYours)
		return
	}
	t := found.Ticket
	scope := repository.SupportScope{OrganizationID: t.OrganizationID, InstallationID: t.InstallationID}
	call := supportCall{scope: scope, player: actor.Player, actor: actor}
	switch action {
	case discord.SupportActionReplyModal:
		saved, _, created, err := a.Support.Reply(ctx, scope, actor, ticketID, discord.SupportModalMessage(i.ModalSubmitData()), "discord:"+i.ID)
		if err != nil {
			fail("reply_failed", err)
			return
		}
		if created {
			call.audit("support_ticket_replied", saved)
		}
		a.supportDesk.Load().wake()
		reply("Sent. It appears here and on the website.")
	case discord.SupportActionClose:
		if t.Status == repository.SupportClosed {
			reply(supportTextClosed)
			return
		}
		discord.RespondPrivate(s, i, discord.BuildSupportCloseConfirm(ticketID))
	case discord.SupportActionConfirmClose:
		closed, err := a.Support.Close(ctx, scope, actor, ticketID)
		if err != nil {
			fail("close_failed", err)
			return
		}
		call.audit("support_ticket_closed", closed)
		a.supportDesk.Load().wake()
		reply(fmt.Sprintf("Ticket #%d is closed.", ticketID))
	}
}

var _ supportDeskStore = (*repository.SupportTicketRepository)(nil)
var _ supportRoleStore = (*repository.ShopConfirmationRepository)(nil)
var _ discord.SupportPanelAPI = discord.ShopTicketSession{}
