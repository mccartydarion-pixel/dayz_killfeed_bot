package infopanels

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestValidate(t *testing.T) {
	ok := Content{Title: "Rules", Body: "Be fair."}
	with := func(f func(*Content)) Content { c := ok; f(&c); return c }
	bad := -1
	for name, tc := range map[string]struct {
		c    Content
		want string // "" = valid
	}{
		"plain":         {ok, ""},
		"no title":      {Content{Body: "x"}, "title"},
		"title only":    {Content{Title: "x"}, "some text"},
		"picture only":  {Content{Title: "Map", ImageURL: "https://example.com/m.png"}, ""},
		"http picture":  {with(func(c *Content) { c.ImageURL = "http://example.com/m.png" }), "https://"},
		"long body":     {with(func(c *Content) { c.Body = strings.Repeat("é", maxBody+1) }), "at most 4000"},
		"full body":     {with(func(c *Content) { c.Body = strings.Repeat("é", maxBody) }), ""},
		"empty section": {with(func(c *Content) { c.Fields = []Field{{Name: "Raids"}} }), "heading and text"},
		"colour":        {with(func(c *Content) { c.Color = &bad }), "colour"},
		"script link":   {with(func(c *Content) { c.Buttons = []Button{{Kind: ButtonURL, Label: "x", URL: "javascript:alert(1)"}} }), "https://"},
		"login in link": {with(func(c *Content) {
			c.Buttons = []Button{{Kind: ButtonURL, Label: "x", URL: "https://discord.com@evil.example"}}
		}), "https://"},
		"channel":         {with(func(c *Content) { c.Buttons = []Button{{Kind: ButtonChannel, Label: "x", ChannelID: "../1"}} }), "needs a channel"},
		"unknown action":  {with(func(c *Content) { c.Buttons = []Button{{Kind: "champion:admin", Label: "x"}} }), "unknown action"},
		"repeated action": {with(func(c *Content) { c.Buttons = []Button{{Kind: ButtonLink, Label: "a"}, {Kind: ButtonLink, Label: "b"}} }), "repeats"},
		"no label":        {with(func(c *Content) { c.Buttons = []Button{{Kind: ButtonLink}} }), "label"},
		"too long together": {with(func(c *Content) {
			for range 3 {
				c.Fields = append(c.Fields, Field{Name: "n", Value: strings.Repeat("x", 1000)})
			}
			c.Body = strings.Repeat("x", 3500)
		}), "too long"},
	} {
		err := tc.c.Clean().Validate()
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestBuild(t *testing.T) {
	c := Content{Title: "Welcome", Body: "Hello", Footer: "My server"}
	for k := range actionIDs {
		c.Buttons = append(c.Buttons, Button{Kind: k, Label: k})
	}
	c.Buttons = append(c.Buttons, Button{Kind: ButtonChannel, Label: "Rules", ChannelID: "123456789012345678"}, Button{Kind: ButtonURL, Label: "Hub", URL: "https://example.com/hub"})
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	got := c.Build("99")
	if !reflect.DeepEqual(got, c.Build("99")) {
		t.Fatal("the same content must build the same message, or the panel is edited on every pass")
	}
	if f := got.Embed.Footer.Text; f != "My server · Powered by CHAMPIONS®" || got.Embed.Author != nil {
		t.Fatalf("the owner's brand comes first: footer %q author %v", f, got.Embed.Author)
	}
	n, link := 0, ""
	for _, row := range got.Components {
		buttons := row.(discordgo.ActionsRow).Components
		if len(buttons) > buttonsPerRow {
			t.Fatalf("%d buttons in a row", len(buttons))
		}
		for _, b := range buttons {
			btn := b.(discordgo.Button)
			if (btn.URL == "") == (btn.CustomID == "") {
				t.Errorf("%s needs either an address or an action", btn.Label)
			}
			if btn.Label == "Rules" {
				link = btn.URL
			}
			n++
		}
	}
	if n != len(c.Buttons) || link != "https://discord.com/channels/99/123456789012345678" {
		t.Fatalf("%d buttons, channel link %q", n, link)
	}
}
