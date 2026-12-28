// Package infopanels is the information panels an owner writes for their own Discord server: a
// welcome card, rules, how to join and so on (docs/INFO_PANELS.md). Champion supplies no text for
// them, so it never states a rule, a schedule or a benefit the owner did not write.
package infopanels

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/yourname/dayz-killfeed/internal/discord"
	"github.com/yourname/dayz-killfeed/internal/presentation"
)

// Kind is one panel an owner can publish. Linking and server status are not kinds: they have live
// panels of their own (the LINK_GAMERTAG and SERVER_STATUS routes).
type Kind struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// Kinds in display order. A key is stored; never rename one.
var Kinds = []Kind{
	{"welcome", "Welcome"},
	{"verification", "Verification"},
	{"how_to_join", "How to join"},
	{"server_boosters", "Server boosters"},
	{"server_rules", "Server rules"},
	{"faction_rules", "Faction rules"},
	{"raid_rules", "Raid rules"},
	{"building_rules", "Building rules"},
	{"server_map", "Server map"},
	{"server_details", "Server details"},
	{"restart_schedule", "Restart schedule"},
	{"bot_commands", "Bot commands"},
}

func ByKey(key string) (Kind, bool) {
	for _, k := range Kinds {
		if k.Key == key {
			return k, true
		}
	}
	return Kind{}, false
}

// Button kinds. Every action is a button Champion already answers, so it works after a restart.
const (
	ButtonURL          = "url"
	ButtonChannel      = "channel"
	ButtonLink         = "link_account"
	ButtonSupport      = "support"
	ButtonMyStats      = "my_stats"
	ButtonSearchPlayer = "search_player"
	ButtonMyBalance    = "my_balance"
)

var actionIDs = map[string]string{
	ButtonLink:         discord.LinkPanelButtonID,
	ButtonSupport:      discord.TicketOpenButtonID,
	ButtonMyStats:      discord.StatsPanelMeButtonID,
	ButtonSearchPlayer: discord.StatsPanelSearchButtonID,
	ButtonMyBalance:    discord.EconomyBalanceButtonID,
}

// ActionIDs are the custom IDs the action buttons use.
func ActionIDs() []string {
	out := make([]string, 0, len(actionIDs))
	for _, id := range actionIDs {
		out = append(out, id)
	}
	return out
}

type Button struct {
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	URL       string `json:"url,omitempty"`
	ChannelID string `json:"channelId,omitempty"`
}

type Field struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

// Content is what the owner wrote.
type Content struct {
	Title    string   `json:"title"`
	Body     string   `json:"body,omitempty"`
	Fields   []Field  `json:"fields,omitempty"`
	Color    *int     `json:"color,omitempty"` // nil: crimson
	ImageURL string   `json:"imageUrl,omitempty"`
	Footer   string   `json:"footer,omitempty"`
	Buttons  []Button `json:"buttons,omitempty"`
}

const (
	maxTitle, maxBody            = 256, 4000
	maxFields                    = 25
	maxFieldName, maxFieldValue  = 256, 1024
	maxFooter, maxLabel, maxLink = 150, 80, 512
	maxButtons, buttonsPerRow    = 10, 5
	maxEmbed                     = 6000 // Discord's limit for all text of one message's embeds

	poweredBy = "Powered by CHAMPIONS®"
)

var snowflake = regexp.MustCompile(`^[0-9]{17,20}$`)

func length(s string) int { return utf8.RuneCountInString(s) }

// Clean trims what the owner typed.
func (c Content) Clean() Content {
	c.Title, c.Body, c.ImageURL, c.Footer = strings.TrimSpace(c.Title), strings.TrimSpace(c.Body), strings.TrimSpace(c.ImageURL), strings.TrimSpace(c.Footer)
	c.Fields = append([]Field(nil), c.Fields...)
	for i := range c.Fields {
		c.Fields[i].Name, c.Fields[i].Value = strings.TrimSpace(c.Fields[i].Name), strings.TrimSpace(c.Fields[i].Value)
	}
	c.Buttons = append([]Button(nil), c.Buttons...)
	for i := range c.Buttons {
		b := &c.Buttons[i]
		b.Label, b.URL, b.ChannelID = strings.TrimSpace(b.Label), strings.TrimSpace(b.URL), strings.TrimSpace(b.ChannelID)
	}
	return c
}

// Validate says, in words for the owner, why Discord or Champion would refuse the content.
func (c Content) Validate() error {
	switch {
	case c.Title == "":
		return errors.New("the panel needs a title")
	case c.Body == "" && len(c.Fields) == 0 && c.ImageURL == "":
		return errors.New("the panel needs some text, a section or a picture")
	case length(c.Title) > maxTitle:
		return fmt.Errorf("the title can have at most %d characters", maxTitle)
	case length(c.Body) > maxBody:
		return fmt.Errorf("the text can have at most %d characters", maxBody)
	case length(c.Footer) > maxFooter:
		return fmt.Errorf("the footer can have at most %d characters", maxFooter)
	case len(c.Fields) > maxFields:
		return fmt.Errorf("a panel can have at most %d sections", maxFields)
	case len(c.Buttons) > maxButtons:
		return fmt.Errorf("a panel can have at most %d buttons", maxButtons)
	case c.Color != nil && (*c.Color < 0 || *c.Color > 0xFFFFFF):
		return errors.New("the colour is not valid")
	case c.ImageURL != "" && !httpsURL(c.ImageURL):
		return errors.New("the picture needs a full https:// address")
	}
	for _, f := range c.Fields {
		if f.Name == "" || f.Value == "" {
			return errors.New("every section needs a heading and text")
		}
		if length(f.Name) > maxFieldName || length(f.Value) > maxFieldValue {
			return fmt.Errorf("a section can have at most %d characters in its heading and %d in its text", maxFieldName, maxFieldValue)
		}
	}
	seen := map[string]bool{}
	for _, b := range c.Buttons {
		if b.Label == "" || length(b.Label) > maxLabel {
			return fmt.Errorf("every button needs a label of at most %d characters", maxLabel)
		}
		switch b.Kind {
		case ButtonURL:
			if !httpsURL(b.URL) {
				return fmt.Errorf("the button %q needs a full https:// address", b.Label)
			}
		case ButtonChannel:
			if !snowflake.MatchString(b.ChannelID) {
				return fmt.Errorf("the button %q needs a channel", b.Label)
			}
		default:
			if actionIDs[b.Kind] == "" {
				return fmt.Errorf("the button %q has an unknown action", b.Label)
			}
			if seen[b.Kind] {
				return fmt.Errorf("the button %q repeats an action the panel already has", b.Label)
			}
			seen[b.Kind] = true
		}
	}
	if presentation.EmbedLength(c.embed()) > maxEmbed {
		return fmt.Errorf("the panel is too long: all its text together can have at most %d characters", maxEmbed)
	}
	return nil
}

func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && len(s) <= maxLink && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func (c Content) embed() *discordgo.MessageEmbed {
	color := presentation.Crimson
	if c.Color != nil {
		color = *c.Color
	}
	footer := poweredBy
	if c.Footer != "" {
		footer = c.Footer + " · " + poweredBy
	}
	e := &discordgo.MessageEmbed{Title: c.Title, Description: c.Body, Color: color, Footer: &discordgo.MessageEmbedFooter{Text: footer}}
	for _, f := range c.Fields {
		e.Fields = append(e.Fields, &discordgo.MessageEmbedField{Name: f.Name, Value: f.Value, Inline: f.Inline})
	}
	if c.ImageURL != "" {
		e.Image = &discordgo.MessageEmbedImage{URL: c.ImageURL}
	}
	return e
}

// Build is the Discord message of valid content. The same content always builds the same message,
// so an unchanged panel is never edited.
func (c Content) Build(discordGuildID string) discord.PanelContent {
	out := discord.PanelContent{Embed: c.embed()}
	var row []discordgo.MessageComponent
	for _, b := range c.Buttons {
		btn := discordgo.Button{Label: b.Label}
		switch b.Kind {
		case ButtonURL:
			btn.Style, btn.URL = discordgo.LinkButton, b.URL
		case ButtonChannel:
			btn.Style, btn.URL = discordgo.LinkButton, "https://discord.com/channels/"+discordGuildID+"/"+b.ChannelID
		case ButtonLink:
			btn.Style, btn.CustomID = discordgo.PrimaryButton, actionIDs[b.Kind]
		default:
			btn.Style, btn.CustomID = discordgo.SecondaryButton, actionIDs[b.Kind]
		}
		if row = append(row, btn); len(row) == buttonsPerRow {
			out.Components, row = append(out.Components, discordgo.ActionsRow{Components: row}), nil
		}
	}
	if len(row) > 0 {
		out.Components = append(out.Components, discordgo.ActionsRow{Components: row})
	}
	return out
}

// ChannelIDs are the channels the buttons open.
func (c Content) ChannelIDs() []string {
	var out []string
	for _, b := range c.Buttons {
		if b.Kind == ButtonChannel {
			out = append(out, b.ChannelID)
		}
	}
	return out
}
