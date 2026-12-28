//go:build integration

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yourname/dayz-killfeed/internal/nitrado"
)

type accessListAnswer struct {
	Items []accessEntryDTO `json:"items"`
	Total int              `json:"total"`
	Live  bool             `json:"live"`
}

// The website's ban list is Nitrado's list, whoever put a name there.
func TestBanListShowsWhatIsOnNitrado(t *testing.T) {
	w := newLinkWorld(t, "ENFORCE")
	withFakeNitradoActions(t, w.a)
	connectNitrado(t, w.a, w.f.OrgID, w.f.OwnerDiscordID)
	client := w.a.saasNitradoClientFactory("token")
	ctx := t.Context()
	w.l.lists = func(context.Context, int64) (linkBanList, string, error) { return client, w.providerServiceID, nil }
	list := func() accessListAnswer {
		t.Helper()
		w.a.liveAccess = liveAccessLists{}
		rr := w.call(w.a.handleListBanlist, http.MethodGet, w.path("/banlist"), w.f.OwnerDiscordID, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		return decodeBody[accessListAnswer](t, rr)
	}
	if a := list(); !a.Live || a.Total != 0 {
		t.Fatalf("empty list %+v", a)
	}

	// Added in Nitrado's own panel.
	if err := client.BanlistAdd(ctx, w.providerServiceID, "From_Panel"); err != nil {
		t.Fatal(err)
	}
	// Banned by staff on the website.
	if rr := w.call(w.a.handleAddBanlist, http.MethodPost, w.path("/banlist"), w.f.OwnerDiscordID, map[string]string{"identifier": "By_Staff", "reason": "cheating"}, nil); rr.Code != http.StatusCreated {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	// Banned by account-linking enforcement.
	p := w.player("Not_Linked")
	w.join(p)
	w.play(60, p)
	if w.bans(p) != "ACTIVE" {
		t.Fatalf("bans %q", w.bans(p))
	}

	a := list()
	if a.Total != 3 || len(a.Items) != 3 {
		t.Fatalf("list %+v", a)
	}
	if e := a.Items[0]; e.Identifier != "Not_Linked" || e.Source != accessSourceLinking || e.Reason == "" || e.ExpiresAt == nil {
		t.Fatalf("temporary ban %+v", e)
	}
	if e := a.Items[1]; e.Identifier != "By_Staff" || e.Source != "" || e.Reason != "cheating" {
		t.Fatalf("staff ban %+v", e)
	}
	if e := a.Items[2]; e.Identifier != "From_Panel" || e.Source != accessSourceNitrado {
		t.Fatalf("panel ban %+v", e)
	}

	// Taken off in Nitrado's panel: Champion's record alone does not keep them on the page.
	if err := client.BanlistRemove(ctx, w.providerServiceID, "By_Staff"); err != nil {
		t.Fatal(err)
	}
	if a := list(); a.Total != 2 {
		t.Fatalf("after a removal in Nitrado %+v", a)
	}
	// A name Champion never recorded can be taken off from the website, and the list follows at once.
	w.call(w.a.handleListBanlist, http.MethodGet, w.path("/banlist"), w.f.OwnerDiscordID, nil, nil)
	if rr := w.call(w.a.handleRemoveBanlist, http.MethodDelete, w.path("/banlist/From_Panel"), w.f.OwnerDiscordID, nil, map[string]string{"identifier": "From_Panel"}); rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	rr := w.call(w.a.handleListBanlist, http.MethodGet, w.path("/banlist"), w.f.OwnerDiscordID, nil, nil)
	if a := decodeBody[accessListAnswer](t, rr); a.Total != 1 || a.Items[0].Identifier != "Not_Linked" {
		t.Fatalf("after a removal on the website %+v", a)
	}

	// Nitrado down: Champion's own records, marked as such, never "nobody is banned".
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer down.Close()
	w.a.saasNitradoClientFactory = func(token string) *nitrado.Client { return nitrado.NewClient(down.URL, token, nil) }
	started := time.Now()
	if a := list(); a.Live || a.Total != 1 || a.Items[0].Identifier != "By_Staff" {
		t.Fatalf("nitrado down %+v", a)
	}
	if took := time.Since(started); took > 8*time.Second {
		t.Fatalf("a dead Nitrado held the page for %s", took)
	}
}
