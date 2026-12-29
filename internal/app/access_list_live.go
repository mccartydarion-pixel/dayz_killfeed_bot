package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Nitrado's own list is what keeps a player out or lets them in, and it can be changed outside
// Champion (Nitrado's panel, another tool, account-linking enforcement). So the website's
// whitelist and ban list show Nitrado's names; Champion's records only add reason, notes and expiry.

const (
	accessSourceNitrado = "NITRADO"         // on Nitrado's list, with no Champion record
	accessSourceLinking = "ACCOUNT_LINKING" // a temporary ban of account-linking enforcement

	liveAccessListFor     = 15 * time.Second // Home, Connection and Access all ask for these lists
	liveAccessListTimeout = 6 * time.Second
)

// liveAccessLists keeps each list for a few seconds. The zero value is ready to use.
type liveAccessLists struct {
	mu    sync.Mutex
	lists map[string]liveAccessList
}

type liveAccessList struct {
	names []string
	at    time.Time
}

func (c *liveAccessLists) get(key string, now time.Time) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.lists[key]
	return l.names, ok && now.Sub(l.at) < liveAccessListFor
}

func (c *liveAccessLists) put(key string, names []string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lists == nil {
		c.lists = map[string]liveAccessList{}
	}
	c.lists[key] = liveAccessList{names, now}
}

func (c *liveAccessLists) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.lists, key)
}

func accessListKey(serverID *int64, listType string) string {
	if serverID == nil {
		return listType
	}
	return fmt.Sprintf("%d:%s", *serverID, listType)
}

// readLiveAccessList reads the list from Nitrado. ok is false when that was not possible: the
// caller then has Champion's own records only, and says so.
func (a *App) readLiveAccessList(ctx context.Context, ac adminActor, listType string) ([]string, bool) {
	if ac.scope.ServerID == nil || a.Servers == nil || a.SaaSCredentials == nil || a.CredentialCipher == nil {
		return nil, false
	}
	key := accessListKey(ac.scope.ServerID, listType)
	if names, ok := a.liveAccess.get(key, time.Now()); ok {
		return names, true
	}
	ctx, cancel := context.WithTimeout(ctx, liveAccessListTimeout)
	defer cancel()
	names, err := func() ([]string, error) {
		server, err := a.Servers.GetByID(ctx, *ac.scope.ServerID)
		if err != nil {
			return nil, err
		}
		client, _, reason := a.nitradoClientForOrganization(ctx, ac.scope.OrganizationID)
		if client == nil {
			return nil, fmt.Errorf("no nitrado client: %s", reason)
		}
		if listType == "WHITELIST" {
			return client.Whitelist(ctx, server.ProviderServiceID)
		}
		return client.Banlist(ctx, server.ProviderServiceID)
	}()
	if err != nil {
		slog.Warn("component=saas_api", "msg", "live access list could not be read", "list_type", listType, "server_id", *ac.scope.ServerID, "err", err.Error())
		return nil, false
	}
	a.liveAccess.put(key, names, time.Now())
	return names, true
}

// mergeAccessList is Nitrado's list, newest name first (Nitrado appends), with what Champion
// knows about each name. A record whose name is no longer on Nitrado's list is left out: that
// player is not on the list, whatever Champion wrote down.
func mergeAccessList(names []string, records []repository.AccessEntry, bans []repository.LinkBan) []accessEntryDTO {
	byName := make(map[string]repository.AccessEntry, len(records))
	for _, e := range records {
		if _, seen := byName[strings.ToLower(e.Identifier)]; !seen {
			byName[strings.ToLower(e.Identifier)] = e
		}
	}
	linking := make(map[string]repository.LinkBan, len(bans))
	for _, b := range bans {
		linking[strings.ToLower(b.PlayerName)] = b
	}
	out := make([]accessEntryDTO, 0, len(names))
	for i := len(names) - 1; i >= 0; i-- {
		name := strings.ToLower(names[i])
		if e, ok := byName[name]; ok { // a staff ban outlives a temporary one
			out = append(out, toAccessEntryDTO(e))
			continue
		}
		dto := accessEntryDTO{Identifier: names[i], Source: accessSourceNitrado}
		if b, ok := linking[name]; ok {
			dto.Source, dto.Reason, dto.ExpiresAt = accessSourceLinking, b.Reason, nullableTimeStr(b.ExpiresAt)
		}
		out = append(out, dto)
	}
	return out
}
