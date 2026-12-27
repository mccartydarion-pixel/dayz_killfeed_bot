// Package support is the player support ticket service (docs/SUPPORT_TICKETS.md). The website routes
// and the Discord buttons both go through it, so validation, ownership and limits are the same on
// either side. Limits are enforced by the store inside its transaction.
package support

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// Text limits, in characters.
const (
	MinSubject = 4
	MaxSubject = 100
	// MaxOpeningMessage bounds the first message, which is stored on the ticket itself.
	MaxOpeningMessage = 1000
	MaxMessage        = 1500
)

// Surfaces a message can come from.
const (
	ViaSite    = "SITE"
	ViaDiscord = "DISCORD"
)

// Categories maps a category to its label.
var Categories = map[string]string{
	"ACCOUNT": "Account", "POINTS": "Points", "GAMEPLAY": "Gameplay",
	"REPORT_PLAYER": "Report a player", "BUG": "Bug", "OTHER": "Something else",
}

// InvalidError is a request the caller can fix; its text is safe to show.
type InvalidError string

func (e InvalidError) Error() string { return string(e) }

// ErrDisabled: the server does not take support tickets.
var ErrDisabled = errors.New("support tickets are off for this server")

// Store is the persistence the service needs (*repository.SupportTicketRepository).
type Store interface {
	ListForPlayer(ctx context.Context, s repository.SupportScope, p repository.SupportPlayer, beforeID int64, limit int) ([]repository.SupportTicket, error)
	ListForStaff(ctx context.Context, s repository.SupportScope, status string, beforeID int64, limit int) ([]repository.SupportTicket, error)
	Get(ctx context.Context, s repository.SupportScope, p *repository.SupportPlayer, id int64) (repository.SupportTicket, error)
	Messages(ctx context.Context, s repository.SupportScope, ticketID, afterID int64, limit int) ([]repository.SupportMessage, error)
	Open(ctx context.Context, in repository.NewSupportTicket) (repository.SupportTicket, bool, error)
	Reply(ctx context.Context, in repository.SupportReply) (repository.SupportTicket, repository.SupportMessage, bool, error)
	Close(ctx context.Context, s repository.SupportScope, player *repository.SupportPlayer, ticketID int64, actorDiscordID, via string) (repository.SupportTicket, error)
}

// Service validates requests and applies them.
type Service struct{ store Store }

func New(store Store) *Service { return &Service{store: store} }

// Actor is who acts on a ticket. Player is nil for staff; the caller has checked staff rights.
type Actor struct {
	DiscordID string
	Player    *repository.SupportPlayer
	Via       string
}

var clientKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,64}$`)

// clean drops control characters (keeping line breaks and tabs when multiline) and outer spaces.
func clean(text string, multiline bool) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if multiline && (r == '\n' || r == '\t') {
			return r
		}
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, text))
}

func checkKey(key string) error {
	if !clientKey.MatchString(key) {
		return InvalidError("clientKey must be 8 to 64 letters, digits, dots, dashes, colons or underscores")
	}
	return nil
}

// OpenRequest is a player's new ticket. Via is the surface it comes from.
type OpenRequest struct{ Category, Subject, Message, Via, ClientKey string }

// Open creates a general ticket for the player. created is false when the client key already did.
func (s *Service) Open(ctx context.Context, scope repository.SupportScope, player repository.SupportPlayer, enabled bool, in OpenRequest) (repository.SupportTicket, bool, error) {
	category := strings.ToUpper(strings.TrimSpace(in.Category))
	subject, message := clean(in.Subject, false), clean(in.Message, true)
	var none repository.SupportTicket
	if !enabled {
		return none, false, ErrDisabled
	}
	if _, ok := Categories[category]; !ok {
		return none, false, InvalidError("category must be ACCOUNT, POINTS, GAMEPLAY, REPORT_PLAYER, BUG or OTHER")
	}
	if n := utf8.RuneCountInString(subject); n < MinSubject || n > MaxSubject {
		return none, false, InvalidError("subject must be 4 to 100 characters")
	}
	if n := utf8.RuneCountInString(message); n < 1 || n > MaxOpeningMessage {
		return none, false, InvalidError("message must be 1 to 1000 characters")
	}
	if err := checkKey(in.ClientKey); err != nil {
		return none, false, err
	}
	return s.store.Open(ctx, repository.NewSupportTicket{Scope: scope, Player: player, Category: category, Subject: subject, Message: message, Via: in.Via, ClientKey: in.ClientKey})
}

// Reply adds a message from the actor. created is false when the client key already did.
func (s *Service) Reply(ctx context.Context, scope repository.SupportScope, actor Actor, ticketID int64, body, key string) (repository.SupportTicket, repository.SupportMessage, bool, error) {
	body = clean(body, true)
	fail := func(err error) (repository.SupportTicket, repository.SupportMessage, bool, error) {
		return repository.SupportTicket{}, repository.SupportMessage{}, false, err
	}
	if n := utf8.RuneCountInString(body); n < 1 || n > MaxMessage {
		return fail(InvalidError("message must be 1 to 1500 characters"))
	}
	if err := checkKey(key); err != nil {
		return fail(err)
	}
	return s.store.Reply(ctx, repository.SupportReply{Scope: scope, Player: actor.Player, TicketID: ticketID, AuthorDiscordID: actor.DiscordID, Via: actor.Via, Body: body, ClientKey: key})
}

// Close ends a ticket.
func (s *Service) Close(ctx context.Context, scope repository.SupportScope, actor Actor, ticketID int64) (repository.SupportTicket, error) {
	return s.store.Close(ctx, scope, actor.Player, ticketID, actor.DiscordID, actor.Via)
}

// Mine lists the player's own tickets of both kinds, newest first.
func (s *Service) Mine(ctx context.Context, scope repository.SupportScope, player repository.SupportPlayer, before int64, limit int) ([]repository.SupportTicket, error) {
	return s.store.ListForPlayer(ctx, scope, player, before, limit)
}

// Staff lists the installation's general tickets, newest first.
func (s *Service) Staff(ctx context.Context, scope repository.SupportScope, status string, before int64, limit int) ([]repository.SupportTicket, error) {
	switch status {
	case "", repository.SupportWaitingStaff, repository.SupportWaitingPlayer, repository.SupportClosed:
	default:
		return nil, InvalidError("status must be WAITING_STAFF, WAITING_PLAYER or CLOSED")
	}
	return s.store.ListForStaff(ctx, scope, status, before, limit)
}

// Thread reads a ticket and a page of its replies, oldest first. player is nil for staff.
func (s *Service) Thread(ctx context.Context, scope repository.SupportScope, player *repository.SupportPlayer, ticketID, after int64, limit int) (repository.SupportTicket, []repository.SupportMessage, error) {
	t, err := s.store.Get(ctx, scope, player, ticketID)
	if err != nil {
		return t, nil, err
	}
	m, err := s.store.Messages(ctx, scope, t.ID, after, limit)
	return t, m, err
}
