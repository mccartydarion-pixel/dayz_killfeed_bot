// Package onboarding is what a new Discord member finishes before a community lets them in
// (docs/MEMBER_ONBOARDING.md): the questions, when somebody is finished, and which roles may ever be
// given automatically. It talks to neither Discord nor the database.
package onboarding

import (
	"time"

	"github.com/bwmarrin/discordgo"
)

// Modes of a community.
const (
	ModeOff   = "OFF"
	ModeWatch = "WATCH" // reports only: no buttons, no role changes
	ModeOn    = "ON"
)

type Settings struct {
	GuildRowID     int64
	DiscordGuildID string
	Mode           string
	MemberRoleID   string
}

// Option is one answer. Values are stored; never rename one.
type Option struct{ Value, Label string }

type Question struct {
	Key, Text string
	Many      bool
	Options   []Option
}

// Questions fill one Discord message: it holds at most five menus.
var Questions = []Question{
	{Key: "heard", Text: "How did you hear about us?", Options: []Option{{"tiktok", "TikTok"}, {"youtube", "YouTube"}, {"discord", "Discord"}, {"friend", "Friend or faction member"}, {"browser", "DayZ server browser"}, {"other", "Other"}}},
	{Key: "platform", Text: "Which platform do you play on?", Options: []Option{{"ps4", "PlayStation 4"}, {"ps5", "PlayStation 5"}}},
	{Key: "style", Text: "How do you normally play DayZ?", Options: []Option{{"solo", "Solo"}, {"duo", "Duo"}, {"small", "Small group"}, {"faction", "Competitive faction"}}},
	{Key: "interests", Text: "What are you interested in? Pick any", Many: true, Options: []Option{{"pvp", "Competitive PvP"}, {"war", "Faction warfare"}, {"raid", "Base building and raiding"}, {"events", "Events"}, {"team", "Finding teammates"}}},
	{Key: "experience", Text: "How experienced are you?", Options: []Option{{"new", "New to DayZ"}, {"casual", "Casual"}, {"experienced", "Experienced"}, {"competitive", "Competitive player"}}},
}

func Keys() []string {
	out := make([]string, 0, len(Questions))
	for _, q := range Questions {
		out = append(out, q.Key)
	}
	return out
}

// Accept checks an answer against the question it is for.
func Accept(key string, values []string) (Question, bool) {
	for _, q := range Questions {
		if q.Key != key {
			continue
		}
		if len(values) == 0 || (!q.Many && len(values) > 1) || len(values) > len(q.Options) {
			return q, false
		}
		seen := map[string]bool{}
		for _, v := range values {
			known := false
			for _, o := range q.Options {
				known = known || o.Value == v
			}
			if !known || seen[v] {
				return q, false
			}
			seen[v] = true
		}
		return q, true
	}
	return Question{}, false
}

// Member is where one person stands. Linked is read from the account links every time.
type Member struct {
	DiscordUserID string
	RulesAt       *time.Time
	ConfirmedAt   *time.Time
	AnsweredAt    *time.Time
	Answers       map[string][]string
	Linked        bool
	// Granted: Champion saw this member finished and holding the member role. Only such a member can
	// lose the role again, so one who held it before onboarding existed never does.
	Granted bool
}

func (m Member) Finished() bool {
	return m.RulesAt != nil && m.ConfirmedAt != nil && m.AnsweredAt != nil && m.Linked
}

// Action is what Champion does with the member role.
type Action int

const (
	Keep Action = iota
	Give
	Take
)

func (m Member) Action(hasRole bool) Action {
	switch {
	case m.Finished() && !hasRole:
		return Give
	case m.Granted && !m.Linked:
		return Take
	}
	return Keep
}

// powers are permissions no automatically given role may carry.
const powers = discordgo.PermissionAdministrator | discordgo.PermissionManageServer | discordgo.PermissionManageRoles | discordgo.PermissionManageChannels |
	discordgo.PermissionKickMembers | discordgo.PermissionBanMembers | discordgo.PermissionModerateMembers | discordgo.PermissionManageMessages |
	discordgo.PermissionManageWebhooks | discordgo.PermissionManageNicknames | discordgo.PermissionManageThreads | discordgo.PermissionManageEvents |
	discordgo.PermissionMentionEveryone | discordgo.PermissionViewAuditLogs | discordgo.PermissionVoiceMoveMembers | discordgo.PermissionVoiceMuteMembers | discordgo.PermissionVoiceDeafenMembers

// RoleRefusal is why a role can't be the member role, in words for an administrator, or "". botRoles
// are the roles Champion holds.
func RoleRefusal(roles []*discordgo.Role, botRoles []string, discordGuildID, roleID string) string {
	mine := map[string]bool{discordGuildID: true}
	for _, id := range botRoles {
		mine[id] = true
	}
	var target *discordgo.Role
	var may int64
	highest := 0
	for _, r := range roles {
		if r == nil {
			continue
		}
		if r.ID == roleID {
			target = r
		}
		if mine[r.ID] {
			may |= r.Permissions
			highest = max(highest, r.Position)
		}
	}
	switch {
	case target == nil:
		return "that role doesn't exist in this Discord server"
	case target.ID == discordGuildID:
		return "everyone already has @everyone; choose a role of its own"
	case target.Managed:
		return "that role belongs to a bot or to Discord, so nobody can give it"
	case target.Permissions&powers != 0:
		return "that role has staff permissions, and Champion never gives those automatically"
	case may&(discordgo.PermissionManageRoles|discordgo.PermissionAdministrator) == 0:
		return "Champion needs the Manage Roles permission"
	case target.Position >= highest:
		return "that role is above Champion's own role; move Champion's role higher"
	}
	return ""
}
