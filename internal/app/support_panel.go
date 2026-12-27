package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The public support channel (docs/SUPPORT_TICKETS.md "The support channel"). The support desk keeps
// it: a save of the switch only asks for a look, so Discord can never fail the save.

func discordGone(err error, code int) bool {
	var rest *discordgo.RESTError
	return errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == code
}

func (d *supportDesk) nextPanel(ctx context.Context) (bool, error) {
	job, err := d.store.ClaimPanel(ctx, d.now())
	if err != nil || job == nil {
		return false, err
	}
	err = d.store.WithGuildLock(ctx, job.GuildRowID, func() error { return d.syncPanel(ctx, *job) })
	if err != nil {
		slog.Warn("component=support_discord", "event", "panel_failed", "guild_row_id", job.GuildRowID, "attempt", job.Attempts, "err", err.Error(),
			"action", "give the bot Manage Roles and Manage Channels, and keep room in the Support tickets category")
	}
	return true, d.store.EndPanel(ctx, *job, err != nil, d.now())
}

// syncPanel makes Discord show the panel the switch asks for. What was created is recorded at once,
// so a later failure never makes a second channel or message.
func (d *supportDesk) syncPanel(ctx context.Context, job repository.SupportPanelJob) error {
	p, err := d.store.Panel(ctx, job.GuildRowID)
	if err != nil {
		return fmt.Errorf("load the panel: %w", err)
	}
	save := func() error { return d.store.SavePanel(ctx, job.GuildRowID, p) }
	want := discord.SupportPanelShown(job.Open)
	if p.ChannelID != "" && p.MessageID != "" {
		if p.Shown == want {
			_, err = d.api.ChannelMessage(p.ChannelID, p.MessageID)
		} else {
			_, err = d.api.ChannelMessageEditComplex(discord.BuildSupportPanelEdit(p.ChannelID, p.MessageID, job.Open))
		}
		switch {
		case err == nil && p.Shown == want:
			return nil
		case err == nil:
			p.Shown = want
			return save()
		case discordGone(err, discordgo.ErrCodeUnknownMessage):
			p.MessageID, p.Shown = "", ""
		case discordGone(err, discordgo.ErrCodeUnknownChannel):
			p = repository.SupportPanel{}
		default:
			return fmt.Errorf("check the panel: %w", err)
		}
		if err := save(); err != nil {
			return err
		}
	}
	found := ""
	if p.ChannelID != "" {
		found, err = discord.FindSupportPanelMessage(d.api, p.ChannelID)
		if discordGone(err, discordgo.ErrCodeUnknownChannel) {
			p, err = repository.SupportPanel{}, save()
		}
		if err != nil {
			return fmt.Errorf("look for the panel: %w", err)
		}
	}
	if p.ChannelID == "" {
		if !job.Open {
			return save() // deleted while tickets are closed: nothing to bring back
		}
		_, category, err := d.ensureSupportPlace(ctx, job.GuildRowID, job.DiscordGuildID)
		if err != nil {
			return err
		}
		if p.ChannelID, err = discord.EnsureSupportPanelChannel(d.api, job.DiscordGuildID, category); err != nil {
			return err
		}
		if err := save(); err != nil {
			return err
		}
		if found, err = discord.FindSupportPanelMessage(d.api, p.ChannelID); err != nil {
			return fmt.Errorf("look for the panel: %w", err)
		}
		slog.Info("component=support_discord", "event", "panel_channel_ready", "guild_row_id", job.GuildRowID)
	}
	if found != "" {
		if _, err := d.api.ChannelMessageEditComplex(discord.BuildSupportPanelEdit(p.ChannelID, found, job.Open)); err != nil {
			return fmt.Errorf("edit the panel: %w", err)
		}
		p.MessageID, p.Shown = found, want
		return save()
	}
	msg, err := d.api.ChannelMessageSendComplex(p.ChannelID, discord.BuildSupportPanel(job.Open))
	if err != nil {
		return fmt.Errorf("post the panel: %w", err)
	}
	p.MessageID, p.Shown = msg.ID, want
	return save()
}

// supportSwitchSaved asks for a look at the panel after a server's switches were saved.
func (a *App) supportSwitchSaved(ctx context.Context, serverID int64) {
	if a.supportRepo == nil {
		return
	}
	if err := a.supportRepo.QueuePanel(ctx, serverID); err != nil {
		slog.Warn("component=support_discord", "event", "panel_queue_failed", "server_id", serverID, "err", err.Error()) // the timer looks later
	}
	a.supportDesk.Load().wake()
}
