package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/yourname/dayz-killfeed/internal/analytics"
	competitiveevents "github.com/yourname/dayz-killfeed/internal/events"
	"github.com/yourname/dayz-killfeed/internal/killfeed"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// The store side of the owed-card record (killfeed/card_recovery.go, production hardening PH04).
//
// The rebuilders below fill a rebuilt event with what its card shows. They only read. The card
// was built the first time from the kill's own row and from lookups made right after the kill's
// rewards ran (ProcessPersistedKillStaged); here the same row and the same lookups are read,
// and the rewards are not run:
//
//   - from the kill's row, exactly as stored with the kill: the killer's streak, the spree and
//     streak-ended marks, the war badge;
//   - read as recorded, if the stopped process got that far: the ranked award of this kill
//     (ranked_awards) and the bounty this kill claimed (bounties.claimed_kill_id). When it did
//     not get that far the card shows neither - the ranked reconciler may still award the kill
//     later, and the card then stays without its RP tag;
//   - read at rebuild time: both players' kills and deaths, the head-to-head count, the active
//     events' badges, the supporter badge and whether the killer is wanted. They show the state
//     at the moment of the rebuild, which differs from the moment of the kill when other events
//     were stored in between.
//
// One thing is not rebuilt: the badge of an event that qualifies kills by where they happened.
// The snapshot holds no coordinates, by design.

var errNoOwedCards = errors.New("owed-card record is not available")

// OwedCards and SettleOwedCard make the adapter a killfeed.OwedCardStore.
func (p *persistenceStoreAdapter) OwedCards(ctx context.Context, guildID, serverID int64, minAge time.Duration, limit int) ([]repository.OwedCard, error) {
	if p.feedCards == nil {
		return nil, errNoOwedCards
	}
	return p.feedCards.OwedCards(ctx, guildID, serverID, minAge, limit)
}

func (p *persistenceStoreAdapter) SettleOwedCard(ctx context.Context, key repository.OwedCardKey) error {
	if p.feedCards == nil {
		return errNoOwedCards
	}
	_, err := p.feedCards.SettleOwed(ctx, key)
	return err
}

// RebuildKillCard implements killfeed.KillCardRebuilder. Read-only.
func (p *persistenceStoreAdapter) RebuildKillCard(ctx context.Context, key repository.OwedCardKey, ev *killfeed.Event) (bool, error) {
	if p.kills == nil || ev == nil {
		return false, nil
	}
	killID, record, found, err := p.kills.KillCardContext(ctx, key.GuildID, key.Ref)
	if err != nil {
		slog.Warn("component=killfeed", "msg", "owed kill card: the kill could not be read", "guild_id", key.GuildID, "err", err.Error())
		return false, err
	}
	if !found {
		return false, nil
	}
	at := time.Now().UTC()
	if !ev.Timestamp.IsZero() {
		at = ev.Timestamp.UTC()
	}
	if p.ranked != nil && record.ServerID > 0 && p.rankedTags != nil && p.rankedTags(ctx, record.ServerID) {
		if award, ok, awardErr := p.ranked.AwardForKill(ctx, killID); awardErr == nil && ok {
			ev.RankedTag = rankedTag(award)
		}
	}
	if p.streaks == nil {
		// As the first build: without streak processing the card carries the ranked tag only.
		return true, nil
	}
	if record.KillerStreakAfter != nil {
		streak := *record.KillerStreakAfter
		ev.KillerStreak = &streak
	}
	ev.KillingSpree = record.KillingSpree
	ev.StreakEnded = record.StreakEnded
	ev.EndedStreakCount = record.EndedStreakCount

	var killerStats, victimStats *killfeed.CombatRecord
	var encounters *killfeed.HeadToHead
	var eventBadges []string
	var supporterBadge string
	bountyClaimed, bountyTarget := false, false
	var bountyPoints int64
	var reads []func()
	if p.stats != nil {
		reads = append(reads, func() {
			if prof, statErr := p.stats.GetPlayerProfileByPlayerID(ctx, record.GuildID, record.KillerPlayerID); statErr == nil && prof != nil {
				killerStats = combatRecordOf(prof)
			}
			if record.VictimPlayerID > 0 {
				if prof, statErr := p.stats.GetPlayerProfileByPlayerID(ctx, record.GuildID, record.VictimPlayerID); statErr == nil && prof != nil {
					victimStats = combatRecordOf(prof)
				}
			}
		})
	}
	if p.analytics != nil && ev.Killer != nil && ev.Victim != nil && ev.Killer.Name != "" && ev.Victim.Name != "" && ev.Killer.Name != ev.Victim.Name {
		killerName, victimName := ev.Killer.Name, ev.Victim.Name
		reads = append(reads, func() {
			if m, matchupErr := p.analytics.Matchup(ctx, record.GuildID, killerName, victimName, analytics.ScopeLifetime, 0); matchupErr == nil && m != nil {
				encounters = &killfeed.HeadToHead{KillerWins: m.AKills, VictimWins: m.BKills}
			}
		})
	}
	if p.events != nil {
		streak := 0
		if record.KillerStreakAfter != nil {
			streak = *record.KillerStreakAfter
		}
		reads = append(reads, func() {
			active, listErr := p.events.GetActiveEvents(ctx, record.GuildID)
			if listErr != nil {
				return
			}
			for _, stored := range active {
				competitive := competitiveevents.Event{ID: stored.ID, GuildID: stored.GuildID, SeasonID: stored.SeasonID, Type: stored.Type, Name: stored.Name, Description: stored.Description, Status: stored.Status, StartsAt: stored.StartsAt, EndsAt: stored.EndsAt, Config: stored.Config}
				// Qualify only decides the badge here. No score is written.
				input := competitiveevents.KillInput{KillID: killID, KillerPlayerID: record.KillerPlayerID, VictimPlayerID: record.VictimPlayerID, KillerFactionID: record.KillerFactionID, VictimFactionID: record.VictimFactionID, WarID: record.WarID, WeaponDisplay: record.WeaponDisplay, Distance: record.Distance, Headshot: record.Headshot, Streak: streak, EventTime: at, ServerID: record.ServerID}
				if competitiveevents.Qualify(competitive, input).Qualifies && len(eventBadges) < 2 {
					eventBadges = append(eventBadges, "🔥 "+stored.Name)
				}
			}
		})
	}
	reads = append(reads, func() {
		if p.vip != nil && record.KillerPlayerID > 0 && record.KillerPlayerID != record.VictimPlayerID {
			if badge, vipErr := p.vip.ActiveBadge(ctx, record.GuildID, record.KillerPlayerID); vipErr == nil {
				supporterBadge = badge
			}
		}
		if p.bounties != nil {
			// What this kill claimed, as recorded. Nothing is claimed here.
			if count, total, claimErr := p.bounties.ClaimedByKill(ctx, record.GuildID, killID); claimErr == nil && count > 0 {
				bountyClaimed, bountyPoints = true, total
			}
			if p.bountySvc != nil && record.KillerPlayerID > 0 {
				if wanted, wantedErr := p.bounties.HasActiveAt(ctx, record.GuildID, record.ServerID, record.KillerPlayerID, at); wantedErr == nil && wanted {
					bountyTarget = true
				}
			}
		}
	})
	runSideBySide(reads...)

	ev.KillerStats, ev.VictimStats = killerStats, victimStats
	ev.Encounters = encounters
	if p.events != nil {
		ev.ActiveEventBadges = eventBadges
	}
	if supporterBadge != "" {
		ev.SupporterBadge = supporterBadge
	}
	if record.WarID != nil {
		ev.WarBadge = "⚔️ FACTION WAR"
	}
	if bountyClaimed {
		ev.BountyClaimed = true
		ev.BountyPoints = bountyPoints
	}
	if bountyTarget {
		ev.BountyTarget = true
	}
	return true, nil
}

// RebuildDeathCard implements killfeed.DeathCardRebuilder: the deceased player's stats, as
// ProcessPersistedDeathStaged reads them for the card. Read-only.
func (p *persistenceStoreAdapter) RebuildDeathCard(ctx context.Context, key repository.OwedCardKey, ev *killfeed.Event) (bool, error) {
	if p.deaths == nil || ev == nil {
		return false, nil
	}
	record, found, err := p.deaths.DeathCardContext(ctx, key.GuildID, key.Ref)
	if err != nil {
		slog.Warn("component=killfeed", "msg", "owed death card: the death could not be read", "guild_id", key.GuildID, "err", err.Error())
		return false, err
	}
	if !found {
		return false, nil
	}
	if p.stats == nil || record.PlayerID == 0 {
		return true, nil
	}
	if prof, statErr := p.stats.GetPlayerProfileByPlayerID(ctx, record.GuildID, record.PlayerID); statErr == nil && prof != nil {
		ev.PlayerStats = combatRecordOf(prof)
	}
	return true, nil
}
