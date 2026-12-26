package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// PH16: Autopilot cannot restart a server, write game files, toggle raid damage, ban, wipe,
// spend money or award points. This test reads Autopilot's own source and lists every call it
// makes out of its files: to another component of the App, to a Nitrado client and to Discord.
// A call that is not on the reviewed list fails, so a new side effect cannot arrive unnoticed.
// (What the reviewed calls then write is measured against a database in the integration tests.)

// autopilotReviewedCalls are the calls Autopilot's files make on other components, each with
// what it is: READ, or the one write it is allowed.
var autopilotReviewedCalls = map[string]string{
	// Its own tables (autopilot_*). The only component Autopilot writes freely.
	"a.Autopilot.*": "autopilot_* tables",
	// Audit trail: one row per approval, rejection, outcome, pause and mode change.
	"a.AdminAudit.Record": "WRITE admin_audit_log",
	// Events: the single creation, with explicit zero prizes, and two reads.
	"a.Events.CreateOwnerEvent":   "WRITE competitive_events (one row, prizes 0/0/0)",
	"a.Events.GetActiveEvents":    "READ",
	"a.Events.GetScheduledEvents": "READ",
	// Reads of what other features own.
	"a.ChannelRoutes.Resolve":             "READ",
	"a.SaaSChannelRoutes.ResolveChannel":  "READ (the route as stored now, not as this process cached it)",
	"a.FeatureFlags.Enabled":              "READ",
	"a.FeatureFlags.Refresh":              "READ (reloads this process's flag snapshot before an external effect)",
	"a.MapRotation.PendingSwitch":         "READ",
	"a.MapRotation.SwitchAwaitingRestart": "READ",
	"a.Permissions.LevelsForRoles":        "READ",
	"a.ServerPanels.Maintenance":          "READ",
	"a.ServerPanels.Servers":              "READ",
	"a.ShopAuto.UnresolvedWrite":          "READ",
	"a.Upgrades.Settings":                 "READ",
	// Discord: the session handle (used only through autopilotMessenger) and the privacy check.
	"a.Discord.Session":                "handle",
	"a.Discord.VerifyCaseStaffChannel": "READ (Discord)",
	"a.Discord.GuildRoleList":          "READ (Discord: the approver's roles, for the check of an approval before it is used)",
	// In-process state of this bot.
	"a.autopilotHooks.*":     "test seam",
	"a.autopilotMetrics.*":   "memory",
	"a.autopilotThrottle.*":  "memory",
	"a.feedWatch.observe":    "memory",
	"a.feedWatch.view":       "memory",
	"a.liveSyncMu.Lock":      "memory",
	"a.liveSyncMu.Unlock":    "memory",
	"a.HTTPServer.Handle":    "route registration",
	"a.saasAdminReadLimiter": "memory",
}

// autopilotReviewedAppMethods are the App methods defined outside Autopilot's files that its
// files call. Every one reads, authorizes, audits or answers an HTTP request.
var autopilotReviewedAppMethods = map[string]string{
	"adminHandle": "route registration", "requireCapability": "authorization", "recordAudit": "WRITE admin_audit_log",
	"ownerAudit": "WRITE owner audit", "readOwnerRequest": "request parsing", "writeAdminJSON": "response",
	"discordGatewayConnected": "READ", "onlineCounterStatusFor": "READ", "ownerOpsRuntimeReady": "READ", "sampleServer": "READ",
	"serverBillingPaused": "READ", "serverDownInput": "READ", "serverRuntime": "READ", "serverStatusFact": "READ",
	"nitradoClientForOrganization": "handle (see the Nitrado list)", "singleton": "leader election",
	"memberRolesCached": "READ (Discord: the approver's roles, 15 s cache)",
}

// The whole Nitrado surface Autopilot may touch: one read, on request, for the checklist.
var autopilotReviewedNitradoCalls = map[string]bool{"GameSettings": true}

// The whole Discord surface Autopilot may touch through its messenger.
var autopilotReviewedDiscordCalls = map[string]bool{"ChannelMessageSendComplex": true, "ChannelMessageEditComplex": true, "ChannelMessages": true}

// Nitrado client methods that change a game server. None may appear in Autopilot's files.
var nitradoMutations = []string{"Restart", "Stop", "SetGameSetting", "PostUpload", "RequestUploadToken", "DeleteFile", "Mkdir", "BanlistAdd", "BanlistRemove",
	"WhitelistAdd", "WhitelistRemove", "SetPriorityList", "accessListChange", "gameserverAction"}

func selectorChain(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name, true
	case *ast.SelectorExpr:
		if left, ok := selectorChain(v.X); ok {
			return left + "." + v.Sel.Name, true
		}
	}
	return "", false
}

func TestPH16AutopilotOnlyCallsTheReviewedSurface(t *testing.T) {
	files, err := filepath.Glob("autopilot*.go")
	if err != nil {
		t.Fatal(err)
	}
	allowedImports := map[string]bool{"context": true, "encoding/json": true, "errors": true, "fmt": true, "log/slog": true, "net/http": true, "sort": true,
		"strconv": true, "strings": true, "sync": true, "sync/atomic": true, "time": true, "github.com/bwmarrin/discordgo": true,
		"github.com/yourname/dayz-killfeed/internal/autopilot": true, "github.com/yourname/dayz-killfeed/internal/discord": true,
		"github.com/yourname/dayz-killfeed/internal/events": true, "github.com/yourname/dayz-killfeed/internal/featureflags": true,
		"github.com/yourname/dayz-killfeed/internal/nitrado": true, "github.com/yourname/dayz-killfeed/internal/ownerops": true,
		"github.com/yourname/dayz-killfeed/internal/permissions": true, "github.com/yourname/dayz-killfeed/internal/repository": true,
		"github.com/yourname/dayz-killfeed/internal/routing": true}

	fset := token.NewFileSet()
	own := map[string]bool{}                // App methods defined in Autopilot's files
	appCalls := map[string][]string{}       // a.<method>( -> where
	componentCalls := map[string][]string{} // a.<Field>.<Method>( -> where
	nitradoCalls := map[string][]string{}   // client.<Method>(
	messengerCalls := map[string][]string{} // m.<Method>(
	poolUse := []string{}                   // direct SQL outside the repository
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		for _, imp := range parsed.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if !allowedImports[path] {
				t.Errorf("%s imports %q, which Autopilot has not been reviewed to use", f, path)
			}
		}
		for _, decl := range parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil {
				own[fn.Name.Name] = true
			}
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if chain, ok := selectorChain(sel); ok && (strings.HasPrefix(chain, "a.DB") || strings.Contains(chain, ".Pool")) {
					poolUse = append(poolUse, fset.Position(sel.Pos()).String())
				}
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			chain, ok := selectorChain(call.Fun)
			if !ok {
				return true
			}
			where := fset.Position(call.Pos()).String()
			parts := strings.Split(chain, ".")
			switch {
			case parts[0] == "a" && len(parts) == 2:
				appCalls[parts[1]] = append(appCalls[parts[1]], where)
			case parts[0] == "a" && len(parts) >= 3:
				componentCalls[strings.Join(parts[:3], ".")] = append(componentCalls[strings.Join(parts[:3], ".")], where)
			case parts[0] == "client" && len(parts) == 2:
				nitradoCalls[parts[1]] = append(nitradoCalls[parts[1]], where)
			case parts[0] == "m" && len(parts) == 2:
				messengerCalls[parts[1]] = append(messengerCalls[parts[1]], where)
			}
			for _, bad := range nitradoMutations {
				// (time.Ticker also has a Stop; that one is the worker's own tick.)
				if parts[len(parts)-1] == bad && chain != "ticker.Stop" {
					t.Errorf("%s: %s is a Nitrado change; Autopilot must never call it", where, chain)
				}
			}
			return true
		})
	}
	if checked != 4 {
		t.Fatalf("expected Autopilot's four source files (autopilot.go, autopilot_api.go, autopilot_panel.go, autopilot_worker.go), found %d: add the new file to this review", checked)
	}

	for call, where := range componentCalls {
		component := strings.Join(strings.Split(call, ".")[:2], ".")
		if _, ok := autopilotReviewedCalls[call]; ok {
			continue
		}
		if _, ok := autopilotReviewedCalls[component+".*"]; ok {
			continue
		}
		t.Errorf("unreviewed call %s at %v: decide what it reads or writes, then add it to autopilotReviewedCalls", call, where)
	}
	for method, where := range appCalls {
		if own[method] {
			continue // defined in Autopilot's own files and so covered by this same walk
		}
		if _, ok := autopilotReviewedAppMethods[method]; !ok {
			t.Errorf("unreviewed App method a.%s at %v: decide what it reads or writes, then add it to autopilotReviewedAppMethods", method, where)
		}
	}
	for method, where := range nitradoCalls {
		if !autopilotReviewedNitradoCalls[method] {
			t.Errorf("Autopilot may only read game settings from Nitrado; it calls %s at %v", method, where)
		}
	}
	for method, where := range messengerCalls {
		if !autopilotReviewedDiscordCalls[method] {
			t.Errorf("Autopilot may only send, edit and read messages; it calls %s at %v", method, where)
		}
	}
	if len(poolUse) != 0 {
		t.Errorf("Autopilot's files must reach the database only through repositories, found direct use at %v", poolUse)
	}

	// The lists themselves must stay honest: an entry nothing uses any more is removed.
	var unused []string
	for call := range autopilotReviewedCalls {
		if strings.HasSuffix(call, ".*") || call == "a.HTTPServer.Handle" || call == "a.saasAdminReadLimiter" {
			continue
		}
		if len(componentCalls[call]) == 0 {
			unused = append(unused, call)
		}
	}
	for method := range autopilotReviewedAppMethods {
		if len(appCalls[method]) == 0 {
			unused = append(unused, "a."+method)
		}
	}
	for method := range autopilotReviewedNitradoCalls {
		if len(nitradoCalls[method]) == 0 {
			unused = append(unused, "client."+method)
		}
	}
	for method := range autopilotReviewedDiscordCalls {
		if len(messengerCalls[method]) == 0 {
			unused = append(unused, "m."+method)
		}
	}
	sort.Strings(unused)
	if len(unused) != 0 {
		t.Errorf("reviewed calls that Autopilot no longer makes (remove them from the list): %v", unused)
	}
}
