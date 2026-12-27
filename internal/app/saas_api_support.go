package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/yourname/dayz-killfeed/internal/repository"
	"github.com/yourname/dayz-killfeed/internal/support"
)

// Player support tickets (docs/SUPPORT_TICKETS.md).
//
//	Player (their own tickets only; anybody else's is "not found"):
//	  GET  /api/saas/player/servers/{installationID}/support/tickets?before=<id>&limit=
//	  POST /api/saas/player/servers/{installationID}/support/tickets            {"category","subject","message","clientKey"}
//	  GET  /api/saas/player/servers/{installationID}/support/tickets/{ticketID}?after=<id>&limit=
//	  POST /api/saas/player/servers/{installationID}/support/tickets/{ticketID}/messages   {"message","clientKey"}
//	  POST /api/saas/player/servers/{installationID}/support/tickets/{ticketID}/close
//	Staff (the same gate as the Shop's order tickets): the list, one ticket, messages and close under
//	  /api/saas/organizations/{organizationID}/installations/{installationID}/support/admin/tickets
//
// The player routes use the player API's proof: service auth, acting user, a VERIFIED link in the
// installation's Discord server, and activity on its own game server.
const (
	codeSupportForbidden      = "SUPPORT_FORBIDDEN"
	codeSupportOff            = "SUPPORT_TICKETS_OFF"
	codeSupportTicketNotFound = "SUPPORT_TICKET_NOT_FOUND"
	codeSupportTicketClosed   = "SUPPORT_TICKET_CLOSED"
	codeSupportOrderTicket    = "SUPPORT_ORDER_TICKET"
	codeSupportTicketFull     = "SUPPORT_TICKET_FULL"
	codeSupportTooManyOpen    = "SUPPORT_TOO_MANY_OPEN"
	codeSupportTooManyNew     = "SUPPORT_DAILY_LIMIT"
	codeSupportTooFast        = "SUPPORT_MESSAGE_LIMIT"
	codeSupportSuspended      = "SUPPORT_SUSPENDED"
)

func init() {
	httpStatusForCode[codeSupportForbidden] = http.StatusForbidden
	httpStatusForCode[codeSupportOff] = http.StatusConflict
	httpStatusForCode[codeSupportTicketNotFound] = http.StatusNotFound
	httpStatusForCode[codeSupportTicketClosed] = http.StatusConflict
	httpStatusForCode[codeSupportOrderTicket] = http.StatusConflict
	httpStatusForCode[codeSupportTicketFull] = http.StatusConflict
	httpStatusForCode[codeSupportTooManyOpen] = http.StatusConflict
	httpStatusForCode[codeSupportTooManyNew] = http.StatusTooManyRequests
	httpStatusForCode[codeSupportTooFast] = http.StatusTooManyRequests
	httpStatusForCode[codeSupportSuspended] = http.StatusConflict
}

const supportMessagePage = 50

func (a *App) registerSupportRoutes() {
	if a.saasSupportLimiter == nil {
		a.saasSupportLimiter = newSaaSRateLimiter(time.Minute, 30)
	}
	h := a.HTTPServer.Handle
	const player = "/api/saas/player/servers/{installationID}/support/tickets"
	h("GET "+player, a.handleSupportMine)
	h("POST "+player, a.handleSupportOpen)
	h("GET "+player+"/{ticketID}", a.handleSupportMyTicket)
	h("POST "+player+"/{ticketID}/messages", a.handleSupportMyReply)
	h("POST "+player+"/{ticketID}/close", a.handleSupportMyClose)
	const staff = "/api/saas/organizations/{organizationID}/installations/{installationID}/support/admin/tickets"
	h("GET "+staff, a.handleSupportStaffList)
	h("GET "+staff+"/{ticketID}", a.handleSupportStaffTicket)
	h("POST "+staff+"/{ticketID}/messages", a.handleSupportStaffReply)
	h("POST "+staff+"/{ticketID}/close", a.handleSupportStaffClose)
}

// supportTicketDTO is the player's view: no staff identity, no Discord ids.
type supportTicketDTO struct {
	ID                 int64      `json:"id"`
	Kind               string     `json:"kind"`
	PurchaseID         *int64     `json:"purchaseId"`
	Category           *string    `json:"category"`
	Subject            *string    `json:"subject"`
	Status             string     `json:"status"`
	OpeningMessage     string     `json:"openingMessage"`
	Resolution         *string    `json:"resolution"`
	OpenedAt           time.Time  `json:"openedAt"`
	LastMessageAt      time.Time  `json:"lastMessageAt"`
	LastStaffMessageAt *time.Time `json:"lastStaffMessageAt"`
	ClosedAt           *time.Time `json:"closedAt"`
	CanReply           bool       `json:"canReply"`
	CanClose           bool       `json:"canClose"`
}

type staffSupportTicketDTO struct {
	supportTicketDTO
	PlayerID          int64   `json:"playerId"`
	PlayerName        string  `json:"playerName"`
	OpenedByDiscordID string  `json:"openedByDiscordId"`
	DiscordChannelID  *string `json:"discordChannelId"`
}

type supportMessageDTO struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author"`
	Via       string    `json:"via"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"createdAt"`
}

type staffSupportMessageDTO struct {
	supportMessageDTO
	AuthorDiscordID string `json:"authorDiscordId"`
}

func supportTicketView(t repository.SupportTicket) supportTicketDTO {
	last := t.OpenedAt
	if t.LastMessageAt != nil {
		last = *t.LastMessageAt
	}
	open := t.Kind == repository.TicketKindGeneral && t.Status != repository.SupportClosed
	return supportTicketDTO{ID: t.ID, Kind: t.Kind, PurchaseID: t.PurchaseID, Category: t.Category, Subject: t.Subject, Status: t.Status,
		OpeningMessage: t.OpeningMessage, Resolution: t.Resolution, OpenedAt: t.OpenedAt, LastMessageAt: last,
		LastStaffMessageAt: t.LastStaffMessageAt, ClosedAt: t.ClosedAt, CanReply: open, CanClose: open}
}

func supportMessageView(m repository.SupportMessage) supportMessageDTO {
	return supportMessageDTO{ID: m.ID, Author: m.AuthorRole, Via: m.Via, Message: m.Body, CreatedAt: m.CreatedAt}
}

func staffSupportTicketView(t repository.SupportTicket) any {
	return staffSupportTicketDTO{supportTicketDTO: supportTicketView(t), PlayerID: t.PlayerID, PlayerName: t.PlayerName,
		OpenedByDiscordID: t.OpenedByDiscordID, DiscordChannelID: t.DiscordChannelID}
}

func staffSupportMessageView(m repository.SupportMessage) any {
	return staffSupportMessageDTO{supportMessageDTO: supportMessageView(m), AuthorDiscordID: m.AuthorDiscordID}
}

// supportCall is a resolved caller: player set for a player route, nil for staff.
type supportCall struct {
	scope    repository.SupportScope
	player   *repository.SupportPlayer
	serverID int64
	actor    support.Actor
	userID   int64
}

func (c supportCall) ticket(t repository.SupportTicket) any {
	if c.player == nil {
		return staffSupportTicketView(t)
	}
	return supportTicketView(t)
}

func (c supportCall) message(m repository.SupportMessage) any {
	if c.player == nil {
		return staffSupportMessageView(m)
	}
	return supportMessageView(m)
}

func (c supportCall) audit(event string, t repository.SupportTicket) {
	who := "player"
	if c.player == nil {
		who = "staff"
	}
	slog.Info("component=support", "event", event, "organization_id", c.scope.OrganizationID, "installation_id", c.scope.InstallationID,
		"ticket_id", t.ID, "by", who, "acting_user_id", c.userID, "via", c.actor.Via)
}

// supportPlayerCall proves the acting player. Their Discord account comes from the acting user, never
// from the request.
func (a *App) supportPlayerCall(w http.ResponseWriter, r *http.Request, write bool) (supportCall, context.Context, context.CancelFunc, bool) {
	if a.Support == nil {
		writeSaaSError(w, codeInternalError, "support tickets unavailable")
		return supportCall{}, nil, nil, false
	}
	if !a.requireSaaSServiceAuth(w, r) {
		return supportCall{}, nil, nil, false
	}
	user := a.resolveActingUser(w, r)
	if user == nil {
		return supportCall{}, nil, nil, false
	}
	if write && !enforceRateLimit(w, a.saasSupportLimiter, rateLimitKey(r)) {
		return supportCall{}, nil, nil, false
	}
	installationID, ok := pathInt64(w, r, "installationID")
	if !ok {
		return supportCall{}, nil, nil, false
	}
	if a.SaaSPlayer == nil {
		writeSaaSError(w, codeInternalError, "player service unavailable")
		return supportCall{}, nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), playerTimeout)
	scope, ok := a.observedPlayerInstallation(ctx, w, installationID, user.DiscordUserID)
	if !ok {
		cancel()
		return supportCall{}, nil, nil, false
	}
	player := &repository.SupportPlayer{PlayerID: scope.PlayerID, DiscordID: user.DiscordUserID}
	return supportCall{scope: repository.SupportScope{OrganizationID: scope.OrganizationID, InstallationID: scope.InstallationID}, player: player,
		serverID: scope.ServerID, userID: user.ID, actor: support.Actor{DiscordID: user.DiscordUserID, Player: player, Via: support.ViaSite}}, ctx, cancel, true
}

func (a *App) supportStaffCall(w http.ResponseWriter, r *http.Request, write bool) (supportCall, context.Context, context.CancelFunc, bool) {
	if a.Support == nil {
		writeSaaSError(w, codeInternalError, "support tickets unavailable")
		return supportCall{}, nil, nil, false
	}
	er, ok := a.scopedContext(w, r, codeSupportForbidden)
	if !ok || (write && !enforceRateLimit(w, a.saasSupportLimiter, rateLimitKey(r))) {
		return supportCall{}, nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), economyTimeout)
	return supportCall{scope: repository.SupportScope{OrganizationID: er.scope.OrganizationID, InstallationID: er.scope.InstallationID},
		serverID: er.scope.ServerID, userID: er.user.ID, actor: support.Actor{DiscordID: er.user.DiscordUserID, Via: support.ViaSite}}, ctx, cancel, true
}

func supportFailed(w http.ResponseWriter, what string, err error) {
	var invalid support.InvalidError
	switch {
	case errors.As(err, &invalid):
		writeSaaSError(w, codeInvalidRequest, invalid.Error())
	case errors.Is(err, support.ErrDisabled):
		writeSaaSError(w, codeSupportOff, "this server does not take support tickets here")
	case errors.Is(err, repository.ErrSupportTicketNotFound):
		writeSaaSError(w, codeSupportTicketNotFound, "ticket not found")
	case errors.Is(err, repository.ErrSupportTicketClosed):
		writeSaaSError(w, codeSupportTicketClosed, "this ticket is closed")
	case errors.Is(err, repository.ErrSupportOrderTicket):
		writeSaaSError(w, codeSupportOrderTicket, "order tickets are answered in their Discord channel")
	case errors.Is(err, repository.ErrSupportTicketFull):
		writeSaaSError(w, codeSupportTicketFull, "this ticket has reached its message limit")
	case errors.Is(err, repository.ErrSupportTooManyOpen):
		writeSaaSError(w, codeSupportTooManyOpen, "you already have 2 open tickets; close one first")
	case errors.Is(err, repository.ErrSupportTooManyNew):
		writeSaaSError(w, codeSupportTooManyNew, "you can open 3 tickets in 24 hours")
	case errors.Is(err, repository.ErrSupportTooFast):
		writeSaaSError(w, codeSupportTooFast, "you are sending messages too fast; try again later")
	case errors.Is(err, repository.ErrSupportSuspended):
		writeSaaSError(w, codeSupportSuspended, "this server is suspended")
	default:
		slog.Warn("component=support", "event", "request_failed", "what", what, "err", err.Error())
		writeSaaSError(w, codeInternalError, "could not "+what)
	}
}

// supportOn reports whether the server takes new tickets. A failed read counts as off.
func (a *App) supportOn(ctx context.Context, serverID int64) bool {
	if a.Upgrades == nil {
		return false
	}
	s, err := a.Upgrades.Settings(ctx, serverID)
	return err == nil && s.SupportTickets
}

type supportCallResolver func(http.ResponseWriter, *http.Request, bool) (supportCall, context.Context, context.CancelFunc, bool)

func supportNextID(tickets []repository.SupportTicket, limit int) *int64 {
	if len(tickets) < limit || limit == 0 {
		return nil
	}
	id := tickets[len(tickets)-1].ID
	return &id
}

func (a *App) supportList(w http.ResponseWriter, r *http.Request, resolve supportCallResolver) {
	c, ctx, cancel, ok := resolve(w, r, false)
	if !ok {
		return
	}
	defer cancel()
	q, ok := shopQuery(w, r)
	if !ok {
		return
	}
	limit, ok := factionLimit(w, r, 25, 100)
	if !ok {
		return
	}
	before, ok := optionalID(w, q, "before")
	if !ok {
		return
	}
	var list []repository.SupportTicket
	var err error
	if c.player != nil {
		list, err = a.Support.Mine(ctx, c.scope, *c.player, before, limit)
	} else {
		list, err = a.Support.Staff(ctx, c.scope, strings.ToUpper(strings.TrimSpace(q.Get("status"))), before, limit)
	}
	if err != nil {
		supportFailed(w, "load tickets", err)
		return
	}
	items := make([]any, 0, len(list))
	for _, t := range list {
		items = append(items, c.ticket(t))
	}
	writeSaaSJSON(w, http.StatusOK, struct {
		Enabled    bool   `json:"enabled"`
		Items      []any  `json:"items"`
		NextBefore *int64 `json:"nextBefore"`
	}{a.supportOn(ctx, c.serverID), items, supportNextID(list, limit)})
}

func (a *App) supportThread(w http.ResponseWriter, r *http.Request, resolve supportCallResolver) {
	c, ctx, cancel, ok := resolve(w, r, false)
	if !ok {
		return
	}
	defer cancel()
	id, ok := pathInt64(w, r, "ticketID")
	if !ok {
		return
	}
	q, ok := shopQuery(w, r)
	if !ok {
		return
	}
	limit, ok := factionLimit(w, r, supportMessagePage, 100)
	if !ok {
		return
	}
	after, ok := optionalID(w, q, "after")
	if !ok {
		return
	}
	t, messages, err := a.Support.Thread(ctx, c.scope, c.player, id, after, limit)
	if err != nil {
		supportFailed(w, "load the ticket", err)
		return
	}
	items := make([]any, 0, len(messages))
	for _, m := range messages {
		items = append(items, c.message(m))
	}
	var next *int64
	if len(messages) == limit {
		next = &messages[len(messages)-1].ID
	}
	writeSaaSJSON(w, http.StatusOK, struct {
		Ticket    any    `json:"ticket"`
		Messages  []any  `json:"messages"`
		NextAfter *int64 `json:"nextAfter"`
	}{c.ticket(t), items, next})
}

type supportReplyBody struct {
	Message   string `json:"message"`
	ClientKey string `json:"clientKey"`
}

func (a *App) supportReply(w http.ResponseWriter, r *http.Request, resolve supportCallResolver) {
	c, ctx, cancel, ok := resolve(w, r, true)
	if !ok {
		return
	}
	defer cancel()
	id, ok := pathInt64(w, r, "ticketID")
	if !ok {
		return
	}
	var body supportReplyBody
	if !decodeFactionBody(w, r, &body) {
		return
	}
	t, m, created, err := a.Support.Reply(ctx, c.scope, c.actor, id, body.Message, body.ClientKey)
	if err != nil {
		supportFailed(w, "send the message", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		c.audit("support_ticket_replied", t)
		a.supportDesk.Load().wake()
	}
	writeSaaSJSON(w, status, struct {
		Ticket  any `json:"ticket"`
		Message any `json:"message"`
	}{c.ticket(t), c.message(m)})
}

func (a *App) supportClose(w http.ResponseWriter, r *http.Request, resolve supportCallResolver) {
	c, ctx, cancel, ok := resolve(w, r, true)
	if !ok {
		return
	}
	defer cancel()
	id, ok := pathInt64(w, r, "ticketID")
	if !ok {
		return
	}
	t, err := a.Support.Close(ctx, c.scope, c.actor, id)
	if err != nil {
		supportFailed(w, "close the ticket", err)
		return
	}
	c.audit("support_ticket_closed", t)
	a.supportDesk.Load().wake()
	writeSaaSJSON(w, http.StatusOK, struct {
		Ticket any `json:"ticket"`
	}{c.ticket(t)})
}

type supportOpenBody struct {
	Category  string `json:"category"`
	Subject   string `json:"subject"`
	Message   string `json:"message"`
	ClientKey string `json:"clientKey"`
}

func (a *App) handleSupportOpen(w http.ResponseWriter, r *http.Request) {
	c, ctx, cancel, ok := a.supportPlayerCall(w, r, true)
	if !ok {
		return
	}
	defer cancel()
	var body supportOpenBody
	if !decodeFactionBody(w, r, &body) {
		return
	}
	t, created, err := a.Support.Open(ctx, c.scope, *c.player, a.supportOn(ctx, c.serverID),
		support.OpenRequest{Category: body.Category, Subject: body.Subject, Message: body.Message, Via: support.ViaSite, ClientKey: body.ClientKey})
	if err != nil {
		supportFailed(w, "open the ticket", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		c.audit("support_ticket_opened", t)
		a.supportDesk.Load().wake()
	}
	writeSaaSJSON(w, status, struct {
		Ticket any `json:"ticket"`
	}{c.ticket(t)})
}

func (a *App) handleSupportMine(w http.ResponseWriter, r *http.Request) {
	a.supportList(w, r, a.supportPlayerCall)
}
func (a *App) handleSupportMyTicket(w http.ResponseWriter, r *http.Request) {
	a.supportThread(w, r, a.supportPlayerCall)
}
func (a *App) handleSupportMyReply(w http.ResponseWriter, r *http.Request) {
	a.supportReply(w, r, a.supportPlayerCall)
}
func (a *App) handleSupportMyClose(w http.ResponseWriter, r *http.Request) {
	a.supportClose(w, r, a.supportPlayerCall)
}
func (a *App) handleSupportStaffList(w http.ResponseWriter, r *http.Request) {
	a.supportList(w, r, a.supportStaffCall)
}
func (a *App) handleSupportStaffTicket(w http.ResponseWriter, r *http.Request) {
	a.supportThread(w, r, a.supportStaffCall)
}
func (a *App) handleSupportStaffReply(w http.ResponseWriter, r *http.Request) {
	a.supportReply(w, r, a.supportStaffCall)
}
func (a *App) handleSupportStaffClose(w http.ResponseWriter, r *http.Request) {
	a.supportClose(w, r, a.supportStaffCall)
}
