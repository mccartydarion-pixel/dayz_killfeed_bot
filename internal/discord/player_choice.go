package discord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Choosing between players who share a name.
//
// A display name is not unique in a guild: a player who renames can take a name that another
// player row still carries. A command that names a player and then does something that cannot be
// undone (points credited or debited, a bounty placed, a link approved) must not pick one of them
// on its own. When the name matches more than one player the command changes nothing and answers
// with a private menu of the matches; the action runs only after the member who ran the command
// picks one, and only if, at that moment:
//
//   - the menu is still pending: it is used once, it expires after playerChoiceTTL, and it does
//     not survive a restart (an old menu answers "expired" and changes nothing);
//   - the pick comes from the same member in the same Discord server;
//   - the member still has the permission the command needs;
//   - the picked player is one the menu offered and is still a match (still in this guild, still
//     carrying the name).
//
// A name that matches exactly one player never reaches this file: those commands behave as before.
// The menu lists only players of the guild the command ran in, and shows the name, when the
// player was last seen and whether a member is linked. It never shows a game account id.

const (
	// PlayerChoicePrefix is the custom id prefix of the menu; the rest is a random token.
	PlayerChoicePrefix = "champion_pick:"
	playerChoiceTTL    = 5 * time.Minute
	// playerChoiceMax is how many options a Discord select menu holds.
	playerChoiceMax = 25
	// playerChoicePending bounds the menus kept in memory; the oldest is dropped beyond it.
	playerChoicePending = 500
)

const (
	playerChoiceExpiredText   = "That menu has expired or was already used. Nothing was changed. Run the command again."
	playerChoiceForeignText   = "That menu belongs to another request. Nothing was changed."
	playerChoiceNotOfferedTxt = "That player was not one of the choices. Nothing was changed. Run the command again."
	playerChoiceNoAccessText  = "You no longer have the permission this needs. Nothing was changed."
	playerChoiceStaleText     = "That player no longer matches: the name changed or the request is gone. Nothing was changed. Run the command again."
	playerChoiceCheckFailed   = "Could not check that player right now. Nothing was changed. Run the command again."
)

// PlayerNameLookup finds a guild's players by display name; *repository.PlayerRepository is one.
type PlayerNameLookup interface {
	FindAllByDisplayName(ctx context.Context, guildRowID int64, name string) ([]repository.PlayerNameMatch, error)
}

// choiceOption is one line of the menu. Label and Description are plain text; Line is the same
// option in the message body, where a mention renders.
type choiceOption struct {
	ID          int64
	Label       string
	Description string
	Line        string
}

type pendingChoice struct {
	discordGuildID string
	actor          string
	options        map[int64]struct{}
	created        time.Time
	expires        time.Time
	adminOnly      bool
	// still reports whether id is still a valid target right now.
	still func(ctx context.Context, id int64) (bool, error)
	// run does the action for id and returns the reply.
	run func(ctx context.Context, id int64) string
}

// PlayerChoiceStats counts what happened to the menus of this process.
type PlayerChoiceStats struct {
	Asked     int64 // menus shown: an action was held back because the name was ambiguous
	Completed int64 // actions run after a valid pick
	Refused   int64 // picks refused: expired, used, foreign, not offered, no permission, stale
}

// PlayerChoices holds the pending menus of this process. The zero value is not usable; a nil
// *PlayerChoices is: asking it returns a refusal with no menu.
type PlayerChoices struct {
	mu      sync.Mutex
	pending map[string]*pendingChoice
	now     func() time.Time

	asked, completed, refused atomic.Int64
}

func NewPlayerChoices() *PlayerChoices {
	return &PlayerChoices{pending: map[string]*pendingChoice{}, now: time.Now}
}

// Stats returns the counters.
func (c *PlayerChoices) Stats() PlayerChoiceStats {
	if c == nil {
		return PlayerChoiceStats{}
	}
	return PlayerChoiceStats{Asked: c.asked.Load(), Completed: c.completed.Load(), Refused: c.refused.Load()}
}

// Register routes the menu.
func (c *PlayerChoices) Register(routes *InteractionRouter) {
	if c == nil || routes == nil {
		return
	}
	routes.ComponentPrefix(PlayerChoicePrefix, AckUpdate, c.HandleComponent)
}

func interactionMemberID(i *discordgo.InteractionCreate) string {
	if i == nil || i.Member == nil || i.Member.User == nil {
		return ""
	}
	return i.Member.User.ID
}

// ask holds an action back and returns the menu to answer with. Nothing is changed by asking.
func (c *PlayerChoices) ask(i *discordgo.InteractionCreate, prompt string, options []choiceOption, adminOnly bool,
	still func(ctx context.Context, id int64) (bool, error), run func(ctx context.Context, id int64) string) *discordgo.InteractionResponseData {
	actor := interactionMemberID(i)
	if c == nil || actor == "" || i.GuildID == "" || len(options) < 2 || len(options) > playerChoiceMax {
		return &discordgo.InteractionResponseData{Content: prompt + "\n\nThis cannot be chosen here. Nothing was changed."}
	}
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return &discordgo.InteractionResponseData{Content: prompt + "\n\nThis cannot be chosen right now. Nothing was changed."}
	}
	token := hex.EncodeToString(raw)
	now := c.now()
	p := &pendingChoice{discordGuildID: i.GuildID, actor: actor, options: map[int64]struct{}{}, created: now, expires: now.Add(playerChoiceTTL),
		adminOnly: adminOnly, still: still, run: run}
	var body strings.Builder
	body.WriteString(prompt)
	body.WriteString("\n")
	menu := make([]discordgo.SelectMenuOption, 0, len(options))
	for n, o := range options {
		p.options[o.ID] = struct{}{}
		fmt.Fprintf(&body, "\n%d. %s", n+1, o.Line)
		menu = append(menu, discordgo.SelectMenuOption{Label: safeTrunc(fmt.Sprintf("%d. %s", n+1, o.Label), 100), Description: safeTrunc(o.Description, 100), Value: strconv.FormatInt(o.ID, 10)})
	}
	fmt.Fprintf(&body, "\n\nNothing was changed. Pick one within %d minutes, or dismiss this message to cancel.", int(playerChoiceTTL.Minutes()))

	c.mu.Lock()
	for t, old := range c.pending {
		if !now.Before(old.expires) {
			delete(c.pending, t)
		}
	}
	for len(c.pending) >= playerChoicePending {
		oldest, at := "", time.Time{}
		for t, old := range c.pending {
			if oldest == "" || old.created.Before(at) {
				oldest, at = t, old.created
			}
		}
		delete(c.pending, oldest)
	}
	c.pending[token] = p
	c.mu.Unlock()
	c.asked.Add(1)

	one := 1
	return &discordgo.InteractionResponseData{
		Content:         body.String(),
		AllowedMentions: &discordgo.MessageAllowedMentions{}, // the list names members; it pings no one
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.SelectMenu{CustomID: PlayerChoicePrefix + token, Placeholder: "Choose the player", MinValues: &one, MaxValues: 1, Options: menu},
		}}},
	}
}

// choose is the decision behind a pick: the reply, and whether the menu is finished (false only
// for a pick that was not the owner's, which leaves the owner's menu as it is).
func (c *PlayerChoices) choose(ctx context.Context, i *discordgo.InteractionCreate) (reply string, finished bool) {
	if c == nil || i == nil || i.Type != discordgo.InteractionMessageComponent {
		return playerChoiceExpiredText, true
	}
	data := i.MessageComponentData()
	token := strings.TrimPrefix(data.CustomID, PlayerChoicePrefix)
	var id int64
	if len(data.Values) == 1 {
		id, _ = strconv.ParseInt(data.Values[0], 10, 64)
	}
	actor := interactionMemberID(i)

	c.mu.Lock()
	p := c.pending[token]
	if p != nil && !c.now().Before(p.expires) {
		delete(c.pending, token)
		p = nil
	}
	if p == nil {
		c.mu.Unlock()
		c.refused.Add(1)
		return playerChoiceExpiredText, true
	}
	if actor == "" || p.actor != actor || p.discordGuildID != i.GuildID {
		c.mu.Unlock()
		c.refused.Add(1)
		return playerChoiceForeignText, false
	}
	// From here the menu is spent, whatever the outcome: a second submission of the same menu
	// (a double click, a retried interaction) finds nothing and changes nothing.
	delete(c.pending, token)
	c.mu.Unlock()

	if _, offered := p.options[id]; !offered {
		c.refused.Add(1)
		return playerChoiceNotOfferedTxt, true
	}
	if p.adminOnly && !isAdminInteraction(i) {
		c.refused.Add(1)
		return playerChoiceNoAccessText, true
	}
	ok, err := p.still(ctx, id)
	if err != nil {
		c.refused.Add(1)
		return playerChoiceCheckFailed, true
	}
	if !ok {
		c.refused.Add(1)
		return playerChoiceStaleText, true
	}
	c.completed.Add(1)
	return p.run(ctx, id), true
}

// HandleComponent answers a pick.
func (c *PlayerChoices) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reply, finished := c.choose(ctx, i)
	if !finished {
		respondPrivate(s, i, &discordgo.InteractionResponseData{Content: reply})
		return
	}
	respondUpdate(s, i, &discordgo.InteractionResponseData{Content: reply, Components: []discordgo.MessageComponent{}, AllowedMentions: &discordgo.MessageAllowedMentions{}})
}

// playerOptions turns name matches into menu options.
func playerOptions(matches []repository.PlayerNameMatch) []choiceOption {
	out := make([]choiceOption, 0, len(matches))
	for _, m := range matches {
		seenText, seenLine := "never seen", "never seen"
		if m.LastSeenAt != nil {
			seenText = "last seen " + m.LastSeenAt.UTC().Format("2006-01-02 15:04") + " UTC"
			seenLine = fmt.Sprintf("last seen <t:%d:R>", m.LastSeenAt.Unix())
		}
		linkText, linkLine := "not linked", "not linked"
		if m.LinkedDiscordUserID != "" {
			linkText, linkLine = "linked to a member", "linked to <@"+m.LinkedDiscordUserID+">"
		}
		name := sanitizeName(m.DisplayName)
		out = append(out, choiceOption{ID: m.ID, Label: name, Description: seenText + " · " + linkText, Line: fmt.Sprintf("**%s** · %s · %s", name, seenLine, linkLine)})
	}
	return out
}

// namedPlayer is the outcome of looking a player up by name for something that cannot be undone.
// Exactly one of the three is set: the player, the menu to answer with, or the refusal text.
type namedPlayer struct {
	PlayerID int64
	Menu     *discordgo.InteractionResponseData
	Refusal  string
}

// resolveNamedPlayer looks name up in the guild. One match is returned as it is. Several are held
// back behind a menu: run is called with the picked player only after the pick is validated.
// purpose completes "Choose who you mean to ...".
func resolveNamedPlayer(ctx context.Context, lookup PlayerNameLookup, choices *PlayerChoices, i *discordgo.InteractionCreate, guildRowID int64, name, purpose string,
	adminOnly bool, run func(ctx context.Context, playerID int64) string) namedPlayer {
	name = strings.TrimSpace(name)
	if lookup == nil || name == "" {
		return namedPlayer{Refusal: ReplyPlayerNotFound}
	}
	matches, err := lookup.FindAllByDisplayName(ctx, guildRowID, name)
	if err != nil {
		return namedPlayer{Refusal: ReplyCouldNot("look that player up")}
	}
	switch {
	case len(matches) == 0:
		return namedPlayer{Refusal: ReplyPlayerNotFound}
	case len(matches) == 1:
		return namedPlayer{PlayerID: matches[0].ID}
	case len(matches) > playerChoiceMax:
		return namedPlayer{Refusal: fmt.Sprintf("More than %d players are named %s, too many to choose from here. Nothing was changed. Use the Champion website, which lists each account.", playerChoiceMax, sanitizeName(name))}
	}
	still := func(ctx context.Context, id int64) (bool, error) {
		now, err := lookup.FindAllByDisplayName(ctx, guildRowID, name)
		if err != nil {
			return false, err
		}
		for _, m := range now {
			if m.ID == id {
				return true, nil
			}
		}
		return false, nil
	}
	prompt := fmt.Sprintf("⚠️ **%d players are named %s.** Choose who you mean to %s:", len(matches), sanitizeName(name), purpose)
	return namedPlayer{Menu: choices.ask(i, prompt, playerOptions(matches), adminOnly, still, run)}
}
