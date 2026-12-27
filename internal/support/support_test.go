package support

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/repository"
)

// recorder stores what reached the store; the unimplemented reads are never called here.
type recorder struct {
	Store
	opened  []repository.NewSupportTicket
	replies []repository.SupportReply
}

func (r *recorder) Open(_ context.Context, in repository.NewSupportTicket) (repository.SupportTicket, bool, error) {
	r.opened = append(r.opened, in)
	return repository.SupportTicket{ID: 1}, true, nil
}
func (r *recorder) Reply(_ context.Context, in repository.SupportReply) (repository.SupportTicket, repository.SupportMessage, bool, error) {
	r.replies = append(r.replies, in)
	return repository.SupportTicket{}, repository.SupportMessage{}, true, nil
}

func TestOpenValidatesAndCleans(t *testing.T) {
	good := OpenRequest{Category: "bug", Subject: "Door stuck", Message: "It will not open", Via: ViaDiscord, ClientKey: "key-12345"}
	with := func(f func(*OpenRequest)) OpenRequest { r := good; f(&r); return r }
	for name, in := range map[string]OpenRequest{
		"unknown category": with(func(r *OpenRequest) { r.Category = "ORDER" }),
		"short subject":    with(func(r *OpenRequest) { r.Subject = " abc " }),
		"long subject":     with(func(r *OpenRequest) { r.Subject = strings.Repeat("é", MaxSubject+1) }),
		"blank message":    with(func(r *OpenRequest) { r.Message = " \n\x00 " }),
		"long message":     with(func(r *OpenRequest) { r.Message = strings.Repeat("a", MaxOpeningMessage+1) }),
		"no key":           with(func(r *OpenRequest) { r.ClientKey = "" }),
	} {
		rec := &recorder{}
		_, _, err := New(rec).Open(context.Background(), repository.SupportScope{}, repository.SupportPlayer{}, true, in)
		var invalid InvalidError
		if !errors.As(err, &invalid) || len(rec.opened) != 0 {
			t.Errorf("%s: err=%v stored=%d", name, err, len(rec.opened))
		}
	}
	rec := &recorder{}
	if _, _, err := New(rec).Open(context.Background(), repository.SupportScope{}, repository.SupportPlayer{}, false, good); !errors.Is(err, ErrDisabled) {
		t.Fatalf("switched off: %v", err)
	}
	in := with(func(r *OpenRequest) { r.Subject = "Door\nstuck\x07"; r.Message = "one\r\ntwo\x00 " })
	if _, _, err := New(rec).Open(context.Background(), repository.SupportScope{}, repository.SupportPlayer{}, true, in); err != nil {
		t.Fatal(err)
	}
	if got := rec.opened[0]; got.Category != "BUG" || got.Subject != "Doorstuck" || got.Message != "one\ntwo" || got.Via != ViaDiscord {
		t.Fatalf("stored %+v", got)
	}
}

func TestReplyLengthIsCountedInCharacters(t *testing.T) {
	rec := &recorder{}
	s := New(rec)
	actor := Actor{DiscordID: "1", Via: ViaDiscord}
	if _, _, _, err := s.Reply(context.Background(), repository.SupportScope{}, actor, 1, strings.Repeat("é", MaxMessage), "key-12345"); err != nil {
		t.Fatal(err)
	}
	var invalid InvalidError
	if _, _, _, err := s.Reply(context.Background(), repository.SupportScope{}, actor, 1, strings.Repeat("é", MaxMessage+1), "key-12345"); !errors.As(err, &invalid) {
		t.Fatalf("too long: %v", err)
	}
	if len(rec.replies) != 1 || rec.replies[0].Player != nil {
		t.Fatalf("stored %+v", rec.replies)
	}
}
