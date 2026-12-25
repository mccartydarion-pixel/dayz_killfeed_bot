package discord

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"unicode/utf8"
)

// F8 (evidence/F8-admin-descriptions-bot.md): the registered descriptions of /admin resync and
// /admin pipeline-reset-diagnostics promised work those subcommands do not do (B02). Only those
// two strings may differ from what was registered before.

// adminCommandTreeBeforeF8 is everything RegisterAdminCommands registered before F8, as the JSON
// Discord is sent (captured from the code at commit ac22b28).
const adminCommandTreeBeforeF8 = `[{"name":"admin","description":"Champion operations and diagnostics","options":[{"type":1,"name":"status","description":"Show system status","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"diagnostics","description":"Show sanitized diagnostics","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"link-diagnostics","description":"Show account-link readiness","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"presence-diagnostics","description":"Show live presence and voice counter state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"pipeline-diagnostics","description":"Show live pipeline state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"pipeline-reset-diagnostics","description":"Clear live pipeline diagnostics","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"leaderboard-refresh","description":"Manually refresh the public leaderboard panel","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"adm-source-scan","description":"Scan live Nitrado ADM candidates for the actual actively-written source","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"pipeline","description":"Show kill pipeline state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"workers","description":"Show worker state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"permissions","description":"Show Discord permission state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"health","description":"Show component health","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"logs","description":"Show recent operational state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"checkpoint","description":"Show checkpoint state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"resync","description":"Refresh safe runtime state","channel_types":null,"required":false,"options":null,"autocomplete":false,"choices":null},{"type":1,"name":"verify-link","description":"Manually verify a pending /link request (fallback when ADM verification can't complete)","channel_types":null,"required":false,"options":[{"type":3,"name":"username","description":"PlayStation username from the pending /link request","channel_types":null,"required":true,"options":null,"autocomplete":false,"choices":null}],"autocomplete":false,"choices":null}]}]`

// f8Leaves flattens a decoded JSON value into path -> leaf value.
func f8Leaves(prefix string, v any, out map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			f8Leaves(prefix+"."+k, child, out)
		}
	case []any:
		for i, child := range x {
			f8Leaves(fmt.Sprintf("%s[%d]", prefix, i), child, out)
		}
	default:
		out[prefix] = v
	}
}

func TestF8AdminCommandTreeDiffersOnlyInTheTwoDescriptions(t *testing.T) {
	batch := NewCommandBatch("app")
	if err := RegisterAdminCommands(batch, "guild"); err != nil {
		t.Fatal(err)
	}
	nowJSON, err := json.Marshal(batch.Commands())
	if err != nil {
		t.Fatal(err)
	}
	var before, now any
	if err := json.Unmarshal([]byte(adminCommandTreeBeforeF8), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(nowJSON, &now); err != nil {
		t.Fatal(err)
	}
	beforeLeaves, nowLeaves := map[string]any{}, map[string]any{}
	f8Leaves("", before, beforeLeaves)
	f8Leaves("", now, nowLeaves)

	type change struct{ from, to any }
	changed := map[string]change{}
	for path, was := range beforeLeaves {
		is, ok := nowLeaves[path]
		if !ok {
			t.Errorf("%s was removed (was %v)", path, was)
		} else if !reflect.DeepEqual(was, is) {
			changed[path] = change{was, is}
		}
	}
	for path, is := range nowLeaves {
		if _, ok := beforeLeaves[path]; !ok {
			t.Errorf("%s was added (%v)", path, is)
		}
	}

	// options[5] is pipeline-reset-diagnostics and options[14] is resync; their names are leaves
	// of the same tree, so a reordering or rename would show up as a further difference.
	want := map[string]change{
		"[0].options[5].description":  {"Clear live pipeline diagnostics", "Does nothing: pipeline diagnostics are not cleared (use pipeline-diagnostics)"},
		"[0].options[14].description": {"Refresh safe runtime state", "Does nothing: no runtime refresh is started (use leaderboard-refresh)"},
	}
	if beforeLeaves["[0].options[5].name"] != "pipeline-reset-diagnostics" || beforeLeaves["[0].options[14].name"] != "resync" {
		t.Fatalf("the captured tree does not have the two subcommands where this test expects them")
	}
	if !reflect.DeepEqual(changed, want) {
		paths := []string{}
		for p := range changed {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		t.Errorf("the /admin command tree differs from the one registered before F8 in %d place(s), want exactly the two descriptions:", len(changed))
		for _, p := range paths {
			t.Errorf("  %s: %q -> %q", p, changed[p].from, changed[p].to)
		}
	}
	for path, c := range want {
		if n := utf8.RuneCountInString(c.to.(string)); n < 1 || n > 100 {
			t.Errorf("%s: a description must be 1 to 100 characters, this one is %d", path, n)
		}
	}
}
