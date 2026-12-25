package linking

import (
	"context"
	"errors"
	"testing"
)

// p2NamesakeRepo answers GetByPlayer per player, so two players can share a name.
type p2NamesakeRepo struct {
	*linkTestRepository
	links map[int64]*LinkRecord
}

func (r *p2NamesakeRepo) GetByPlayer(_ context.Context, _ int64, playerID int64) (*LinkRecord, error) {
	return r.links[playerID], nil
}

// Production hardening phase 2, section 4: /setup unlink-player on a name two players carry.
// The command removes a link, which the member cannot get back by themselves, so it acts only
// when the name leaves one possible link: none is "not linked" (it was answered as "no such
// player has been seen"), one is that link, and two change nothing and say why.
func TestP2UnlinkPlayerOnASharedName(t *testing.T) {
	ctx := context.Background()
	namesakes := []PlayerCandidate{{ID: 10, DayZID: "fixture-a", DisplayName: "Shared"}, {ID: 11, DayZID: "fixture-b", DisplayName: "shared"}}
	run := func(links map[int64]*LinkRecord) (string, error, []string) {
		repo := &p2NamesakeRepo{linkTestRepository: &linkTestRepository{players: namesakes}, links: links}
		who, err := NewService(repo, nil, nil).UnlinkPlayer(ctx, 1, "Shared")
		return who, err, repo.unlinked
	}

	if who, err, unlinked := run(nil); !errors.Is(err, ErrPlayerNotLinked) || who != "" || len(unlinked) != 0 {
		t.Fatalf("two namesakes, neither linked: %q %v %v; want not linked, nothing changed", who, err, unlinked)
	}
	one := map[int64]*LinkRecord{11: {DiscordUserID: "member-b", PlayerID: 11, Status: StatusVerified}}
	if who, err, unlinked := run(one); err != nil || who != "member-b" || len(unlinked) != 1 || unlinked[0] != "member-b" {
		t.Fatalf("two namesakes, one linked: %q %v %v; want the only link of that name removed", who, err, unlinked)
	}
	both := map[int64]*LinkRecord{
		10: {DiscordUserID: "member-a", PlayerID: 10, Status: StatusVerified},
		11: {DiscordUserID: "member-b", PlayerID: 11, Status: StatusPending},
	}
	if who, err, unlinked := run(both); !errors.Is(err, ErrAmbiguousPlayer) || who != "" || len(unlinked) != 0 {
		t.Fatalf("two namesakes, both linked: %q %v %v; want ambiguous and nothing changed", who, err, unlinked)
	}
	// A link that is neither pending nor verified is not a link to remove.
	stale := map[int64]*LinkRecord{10: {DiscordUserID: "member-a", PlayerID: 10, Status: "REJECTED"}, 11: one[11]}
	if who, err, unlinked := run(stale); err != nil || who != "member-b" || len(unlinked) != 1 {
		t.Fatalf("one live link beside a dead one: %q %v %v", who, err, unlinked)
	}
}
