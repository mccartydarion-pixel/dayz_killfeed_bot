//go:build integration

package app

import (
	"context"
	"sync"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/discord"
)

// The fake Discord's answer to "who can read this channel" (Phase 2.2, section 2). It builds
// the guild and the channel Discord would return from the fake's own channel store and hands
// them to the real evaluator (discord.EvaluateStaffAudience), so these tests exercise the
// production rule, not a copy of it:
//
//   - a channel flagged Private, or a channel without PublicViewOverride inside a Private
//     category (synced with it), denies View Channel to @everyone;
//   - anything else is visible to @everyone, including a PublicViewOverride child of a private
//     category;
//   - p22AllowRole / p22AllowMember add an allow overwrite on top;
//   - the guild's roles are those of GuildRoleList (fakeDiscordVerifier.guildRoles), and a
//     member's roles those of MemberRoles.

type p22AudienceState struct {
	roleAllow   map[string][]string // channel -> role ids allowed to view
	memberAllow map[string][]string // channel -> user ids allowed to view
	down        map[string]bool     // channel -> Discord cannot be asked
	calls       map[string]int      // channel -> questions asked
	freshCalls  map[string]int      // channel -> of which fresh (not from the gateway state)
}

var (
	p22AudienceMu     sync.Mutex
	p22AudienceStates = map[*fakeDiscordVerifier]*p22AudienceState{}
)

func p22Audience(f *fakeDiscordVerifier) *p22AudienceState {
	p22AudienceMu.Lock()
	defer p22AudienceMu.Unlock()
	st := p22AudienceStates[f]
	if st == nil {
		st = &p22AudienceState{roleAllow: map[string][]string{}, memberAllow: map[string][]string{}, down: map[string]bool{}, calls: map[string]int{}, freshCalls: map[string]int{}}
		p22AudienceStates[f] = st
	}
	return st
}

// p22AllowRole lets roleID view channelID (an allow overwrite). "" removes every role allow.
func p22AllowRole(f *fakeDiscordVerifier, channelID, roleID string) {
	st := p22Audience(f)
	p22AudienceMu.Lock()
	defer p22AudienceMu.Unlock()
	if roleID == "" {
		delete(st.roleAllow, channelID)
		return
	}
	st.roleAllow[channelID] = append(st.roleAllow[channelID], roleID)
}

// p22AllowMember adds userID to channelID by name.
func p22AllowMember(f *fakeDiscordVerifier, channelID, userID string) {
	st := p22Audience(f)
	p22AudienceMu.Lock()
	defer p22AudienceMu.Unlock()
	st.memberAllow[channelID] = append(st.memberAllow[channelID], userID)
}

// p22AudienceDown makes Discord unable to answer for channelID.
func p22AudienceDown(f *fakeDiscordVerifier, channelID string, down bool) {
	st := p22Audience(f)
	p22AudienceMu.Lock()
	defer p22AudienceMu.Unlock()
	st.down[channelID] = down
}

// p22AudienceCalls returns how often channelID was asked about, and how many of those fresh.
func p22AudienceCalls(f *fakeDiscordVerifier, channelID string) (int, int) {
	st := p22Audience(f)
	p22AudienceMu.Lock()
	defer p22AudienceMu.Unlock()
	return st.calls[channelID], st.freshCalls[channelID]
}

const p22FakeOwnerID = "fake-guild-owner"

func (f *fakeDiscordVerifier) StaffOnlyAudience(_ context.Context, guildID, channelID string, approved map[string]bool, fresh bool) discord.StaffAudience {
	st := p22Audience(f)
	p22AudienceMu.Lock()
	st.calls[channelID]++
	if fresh {
		st.freshCalls[channelID]++
	}
	down := st.down[channelID]
	roleAllow := append([]string(nil), st.roleAllow[channelID]...)
	memberAllow := append([]string(nil), st.memberAllow[channelID]...)
	p22AudienceMu.Unlock()
	if down {
		return discord.StaffAudience{State: discord.StaffAudienceUnverified, Reason: discord.AudienceChannelLookupFailed}
	}

	const view = int64(discordgo.PermissionViewChannel)
	guild := &discordgo.Guild{ID: guildID, OwnerID: p22FakeOwnerID, Roles: []*discordgo.Role{{ID: guildID, Name: "@everyone", Permissions: view}}}
	for _, r := range f.guildRoles[guildID] {
		guild.Roles = append(guild.Roles, &discordgo.Role{ID: r.ID, Name: r.Name, Permissions: r.Permissions})
	}
	var channel *discordgo.Channel
	for g, chans := range f.channels {
		byID := map[string]fakeGuildChannel{}
		for _, ch := range chans {
			byID[ch.ID] = ch
		}
		ch, ok := byID[channelID]
		if !ok {
			continue
		}
		channel = &discordgo.Channel{ID: ch.ID, GuildID: g, Type: ch.Type, ParentID: ch.ParentID, Name: ch.Name}
		if ch.Private || (!ch.PublicViewOverride && ch.ParentID != "" && byID[ch.ParentID].Private) {
			channel.PermissionOverwrites = append(channel.PermissionOverwrites, &discordgo.PermissionOverwrite{ID: g, Type: discordgo.PermissionOverwriteTypeRole, Deny: view})
		}
		break
	}
	if channel != nil {
		for _, id := range roleAllow {
			channel.PermissionOverwrites = append(channel.PermissionOverwrites, &discordgo.PermissionOverwrite{ID: id, Type: discordgo.PermissionOverwriteTypeRole, Allow: view})
		}
		for _, id := range memberAllow {
			channel.PermissionOverwrites = append(channel.PermissionOverwrites, &discordgo.PermissionOverwrite{ID: id, Type: discordgo.PermissionOverwriteTypeMember, Allow: view})
		}
	}
	return discord.EvaluateStaffAudience(guild, channel, f.BotID(), nil, approved, func(userID string) ([]string, error) {
		return f.MemberRoles(guildID, userID)
	})
}
