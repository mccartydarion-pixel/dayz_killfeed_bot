package onboarding

import (
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestOnlyEveryStepTogetherFinishes(t *testing.T) {
	now := time.Now()
	for bits := range 16 {
		m := Member{Linked: bits&8 != 0}
		if bits&1 != 0 {
			m.RulesAt = &now
		}
		if bits&2 != 0 {
			m.ConfirmedAt = &now
		}
		if bits&4 != 0 {
			m.AnsweredAt = &now
		}
		if m.Finished() != (bits == 15) {
			t.Fatalf("steps %04b: finished=%v", bits, m.Finished())
		}
		if got := m.Action(false); (got == Give) != (bits == 15) {
			t.Fatalf("steps %04b: action %v", bits, got)
		}
		// Somebody who held the role before onboarding existed never loses it.
		if m.Action(true) != Keep {
			t.Fatalf("steps %04b: an existing member would lose the role", bits)
		}
	}
	if (Member{Granted: true}).Action(true) != Take {
		t.Fatal("a member who unlinked keeps the role")
	}
	if (Member{Granted: true, Linked: true}).Action(true) != Keep {
		t.Fatal("removed answers must not close the server")
	}
}

func TestAcceptRefusesForgedAnswers(t *testing.T) {
	good := map[string][]string{"heard": {"tiktok"}, "platform": {"ps5"}, "style": {"solo"}, "interests": {"pvp", "events"}, "experience": {"new"}}
	for k, v := range good {
		if _, ok := Accept(k, v); !ok {
			t.Fatalf("%s refused", k)
		}
	}
	for k, v := range map[string][]string{"platform": {"ps4", "ps5"}, "style": {"admin"}, "interests": {"pvp", "pvp"}, "heard": nil, "role": {"x"}} {
		if _, ok := Accept(k, v); ok {
			t.Fatalf("%s %v accepted", k, v)
		}
	}
	if len(Questions) > 5 {
		t.Fatal("a Discord message holds five menus")
	}
}

func TestRoleRefusal(t *testing.T) {
	const guild = "1"
	roles := []*discordgo.Role{{ID: guild}, {ID: "bot", Position: 9, Permissions: discordgo.PermissionManageRoles}, {ID: "ok", Position: 3, Permissions: discordgo.PermissionSendMessages},
		{ID: "admin", Position: 4, Permissions: discordgo.PermissionAdministrator}, {ID: "mod", Position: 4, Permissions: discordgo.PermissionKickMembers}, {ID: "top", Position: 10}, {ID: "managed", Position: 2, Managed: true}}
	for id, want := range map[string]string{"ok": "", "admin": "staff permissions", "mod": "staff permissions", "top": "above", "managed": "bot or to Discord", guild: "@everyone", "gone": "doesn't exist"} {
		got := RoleRefusal(roles, []string{"bot"}, guild, id)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Fatalf("%s: %q", id, got)
		}
	}
	if RoleRefusal(roles, nil, guild, "ok") == "" {
		t.Fatal("without Manage Roles nothing can be given")
	}
}
