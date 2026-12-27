// Package channelmodules is the registry of Champion's official faction, recruitment and economy
// channels. It is the single source of truth for them: setup, repair, the dashboard and the
// running panels all read the types here, so a channel's name, route, module and requirements are
// written down once.
//
// A ChannelType is stored and exchanged by its Key (faction_registration). RouteKey is the
// existing channel-route vocabulary (installation_channel_routes.route_key), so the channel of a
// type is resolved by the resolver every other feature uses. Two types existed as routes before
// this registry and keep them: faction_recruitment is FACTION_RECRUITMENT and bounties is BOUNTY.
//
// The package is pure: no Discord, no database.
package channelmodules

import "strings"

// Module groups the channel types the dashboard shows together. Each module is one Discord
// category.
type Module string

const (
	Factions    Module = "factions"
	Recruitment Module = "recruitment"
	Economy     Module = "economy"
)

// Category is a module's official Discord category.
type Category struct {
	Module Module
	Label  string
	Name   string
	// Aliases are other names the same category goes by, already normalised (Normalize).
	Aliases []string
}

// Categories lists the categories in the order Discord and the dashboard show them.
var Categories = []Category{
	{Module: Factions, Label: "Factions", Name: "「 🔻 FACTIONS 🔻 」", Aliases: []string{"faction"}},
	{Module: Recruitment, Label: "Recruitment", Name: "「 🔻 RECRUITMENT 🔻 」", Aliases: []string{"factionrecruitment", "recruiting"}},
	{Module: Economy, Label: "Economy", Name: "「 🔻 ECONOMY 🔻 」", Aliases: []string{"economychannels", "bankandeconomy"}},
}

// Scope says whose data a panel shows, and so how many panels a channel holds when a Discord
// server has several DayZ servers.
type Scope int

const (
	// PerServer panels show one DayZ server: a shared channel holds one panel per server.
	PerServer Scope = iota
	// PerGuild panels show something the whole Discord server shares (the points balance): a
	// channel holds one panel however many DayZ servers use it.
	PerGuild
)

// ChannelType is one official channel.
type ChannelType struct {
	Key      string
	RouteKey string
	Module   Module
	Label    string
	Name     string // the official Discord name
	// Summary is one plain sentence: what the channel is for. Also the Discord channel topic.
	Summary string
	// Aliases are other names the channel is recognised by, already normalised (Normalize).
	Aliases []string
	Scope   Scope
	// PanelVersion goes up when the panel's layout or buttons change. A panel published by an
	// older version is reported and refreshed.
	PanelVersion int
}

// Keys of the official channel types.
const (
	FactionRegistration = "faction_registration"
	FactionRosters      = "faction_rosters"
	ReigningFaction     = "reigning_faction"
	FactionRankings     = "faction_rankings"
	WarDeclarations     = "war_declarations"
	TerritoryControl    = "territory_control"
	RaidReports         = "raid_reports"
	FactionHistory      = "faction_history"

	FactionRecruitment = "faction_recruitment"
	LookingForFaction  = "looking_for_faction"
	FreeAgents         = "free_agents"

	EconomyGuide    = "economy_guide"
	Bank            = "bank"
	DailyRewards    = "daily_rewards"
	MoneyTransfers  = "money_transfers"
	Bounties        = "bounties"
	RichList        = "rich_list"
	EconomyCommands = "economy_commands"
)

// Types lists every official channel type in display order.
var Types = []ChannelType{
	{Key: FactionRegistration, RouteKey: "FACTION_REGISTRATION", Module: Factions, Label: "Faction registration", Name: "🏳️・faction-registration",
		Summary: "Register a new faction.", Aliases: []string{"registerfaction", "factionregister", "createfaction", "factioncreation"}, PanelVersion: 1},
	{Key: FactionRosters, RouteKey: "FACTION_ROSTERS", Module: Factions, Label: "Faction rosters", Name: "🛡️・faction-rosters",
		Summary: "Every faction's leader, officers and members.", Aliases: []string{"factionroster", "rosters", "roster", "factionmembers"}, PanelVersion: 1},
	{Key: ReigningFaction, RouteKey: "REIGNING_FACTION", Module: Factions, Label: "Reigning faction", Name: "👑・reigning-faction",
		Summary: "The faction at the top of the rankings.", Aliases: []string{"reigningfactions", "topfaction", "factionofthemonth"}, PanelVersion: 1},
	{Key: FactionRankings, RouteKey: "FACTION_RANKINGS", Module: Factions, Label: "Faction rankings", Name: "🏆・faction-rankings",
		Summary: "The live faction leaderboard.", Aliases: []string{"factionranking", "factionleaderboard", "factionleaderboards", "factionranks"}, PanelVersion: 1},
	{Key: WarDeclarations, RouteKey: "WAR_DECLARATIONS", Module: Factions, Label: "War declarations", Name: "⚔️・war-declarations",
		Summary: "Declared, active and finished faction wars.", Aliases: []string{"wardeclaration", "factionwars", "factionwar", "wars", "declarewar"}, PanelVersion: 1},
	{Key: TerritoryControl, RouteKey: "TERRITORY_CONTROL", Module: Factions, Label: "Territory control", Name: "🚩・territory-control",
		Summary: "Who holds each territory.", Aliases: []string{"territories", "territory", "territorycontrols", "factionterritory"}, PanelVersion: 1},
	{Key: RaidReports, RouteKey: "RAID_REPORTS", Module: Factions, Label: "Raid reports", Name: "💣・raid-reports",
		Summary: "Raids reported by players and reviewed by staff.", Aliases: []string{"raidreport", "raids", "raidlogs", "raidlog"}, PanelVersion: 1},
	{Key: FactionHistory, RouteKey: "FACTION_HISTORY", Module: Factions, Label: "Faction history", Name: "📜・faction-history",
		Summary: "Creations, leadership changes, wars and other milestones.", Aliases: []string{"factionhistories", "factionlog", "factionlogs", "factiontimeline"}, PanelVersion: 1},

	{Key: FactionRecruitment, RouteKey: "FACTION_RECRUITMENT", Module: Recruitment, Label: "Faction recruitment", Name: "🛡️・faction-recruitment",
		Summary: "Factions that are looking for members.", Aliases: []string{"factionrecruiting", "recruitment", "recruiting", "recruit"}, PanelVersion: 1},
	{Key: LookingForFaction, RouteKey: "LOOKING_FOR_FACTION", Module: Recruitment, Label: "Looking for faction", Name: "🔍・looking-for-faction",
		Summary: "Players who want to join a faction.", Aliases: []string{"lookingforfactions", "lookingforafaction", "lff"}, PanelVersion: 1},
	{Key: FreeAgents, RouteKey: "FREE_AGENTS", Module: Recruitment, Label: "Free agents", Name: "🎯・free-agents",
		Summary: "Players who are open to invitations.", Aliases: []string{"freeagent", "freeagency"}, PanelVersion: 1},

	{Key: EconomyGuide, RouteKey: "ECONOMY_GUIDE", Module: Economy, Label: "Economy guide", Name: "💰・economy-guide",
		Summary: "How points are earned and spent on this server.", Aliases: []string{"economyinfo", "economyinformation", "economyrules", "howtoearn"}, PanelVersion: 2},
	{Key: Bank, RouteKey: "BANK", Module: Economy, Label: "Bank", Name: "🏦・bank",
		Summary: "Your private bank: balances, transfers, rewards and history.", Aliases: []string{"banking", "thebank", "bankaccount"}, Scope: PerGuild, PanelVersion: 2},
	{Key: DailyRewards, RouteKey: "DAILY_REWARDS", Module: Economy, Label: "Daily rewards", Name: "🪙・daily-rewards",
		Summary: "Claim your daily reward.", Aliases: []string{"dailyreward", "daily", "dailies", "claimdaily"}, PanelVersion: 1},
	{Key: MoneyTransfers, RouteKey: "MONEY_TRANSFERS", Module: Economy, Label: "Money transfers", Name: "💸・money-transfers",
		Summary: "Send points to another player.", Aliases: []string{"moneytransfer", "transfers", "transfer", "sendmoney", "pay"}, Scope: PerGuild, PanelVersion: 1},
	{Key: Bounties, RouteKey: "BOUNTY", Module: Economy, Label: "Bounties", Name: "🎯・bounties",
		Summary: "Active bounties, and placing one.", Aliases: []string{"bounty", "bountyboard", "bountys"}, PanelVersion: 1},
	{Key: RichList, RouteKey: "RICH_LIST", Module: Economy, Label: "Rich list", Name: "📈・rich-list",
		Summary: "The players with the most points.", Aliases: []string{"richest", "richestplayers", "toprich", "wealthiest"}, Scope: PerGuild, PanelVersion: 1},
	{Key: EconomyCommands, RouteKey: "ECONOMY_COMMANDS", Module: Economy, Label: "Economy commands", Name: "🤖・economy-commands",
		Summary: "The economy commands you can use here.", Aliases: []string{"economycommand", "ecocommands", "bankcommands"}, Scope: PerGuild, PanelVersion: 1},
}

var (
	byKey   = map[string]ChannelType{}
	byRoute = map[string]ChannelType{}
)

func init() {
	for _, t := range Types {
		byKey[t.Key], byRoute[t.RouteKey] = t, t
	}
}

// ByKey finds a type by its key; the key is matched without regard to case.
func ByKey(key string) (ChannelType, bool) {
	t, ok := byKey[strings.ToLower(strings.TrimSpace(key))]
	return t, ok
}

// ByRoute finds the type a route key belongs to.
func ByRoute(routeKey string) (ChannelType, bool) { t, ok := byRoute[routeKey]; return t, ok }

// SharedRoute reports whether the type's route is also one of the standard layout's own (it
// existed before this registry). The standard layout goes on managing such a route.
func (t ChannelType) SharedRoute() bool {
	return t.RouteKey == "FACTION_RECRUITMENT" || t.RouteKey == "BOUNTY"
}

// OnlyRoute reports whether routeKey exists only because of this registry.
func OnlyRoute(routeKey string) bool {
	t, ok := byRoute[routeKey]
	return ok && !t.SharedRoute()
}

// CategoryOf returns the official category of a module.
func CategoryOf(m Module) Category {
	for _, c := range Categories {
		if c.Module == m {
			return c
		}
	}
	return Category{}
}

// OfModule lists a module's types in display order.
func OfModule(m Module) []ChannelType {
	var out []ChannelType
	for _, t := range Types {
		if t.Module == m {
			out = append(out, t)
		}
	}
	return out
}
