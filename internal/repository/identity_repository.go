package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// IdentityRepository persists Account Link 2.0 (docs/ACCOUNT_LINK.md). player_links stays the one
// record of who is who; everything here decides when it may change, and records that it did.
//
// Every change runs in one transaction that first takes the community's identity lock, so two
// members can never both be given one player, and a limit can't be passed by pressing twice. The
// UNIQUE constraints of player_links stand behind that.
type IdentityRepository struct{ pool *pgxpool.Pool }

func NewIdentityRepository(pool *pgxpool.Pool) *IdentityRepository {
	return &IdentityRepository{pool: pool}
}

func (r *IdentityRepository) locked(ctx context.Context, guildID int64, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('champion-identity:' || $1::bigint::text, 0))`, guildID); err != nil {
			return err
		}
		return fn(tx)
	})
}

// --- players and links -------------------------------------------------------------------------------

const identityPlayerSelect = `
SELECT p.id, p.display_name, p.last_seen_at,
 COALESCE((SELECT array_agg(DISTINCT gs.platform) FROM player_server_activity a JOIN game_servers gs ON gs.id=a.server_id
           WHERE a.guild_id=p.guild_id AND a.player_id=p.id AND gs.platform IN ('PLAYSTATION','XBOX')), '{}'),
 COALESCE((SELECT l.discord_user_id FROM player_links l WHERE l.guild_id=p.guild_id AND l.player_id=p.id AND l.status='VERIFIED'), '')
FROM players p `

func scanIdentityPlayer(row pgx.Row) (linking.IdentityPlayer, error) {
	var p linking.IdentityPlayer
	err := row.Scan(&p.PlayerID, &p.Gamertag, &p.LastSeen, &p.Platforms, &p.HolderID)
	return p, err
}

// FindIdentityPlayers matches any of the spellings, ignoring case (idx_players_guild_lower_name).
func (r *IdentityRepository) FindIdentityPlayers(ctx context.Context, guildID int64, names []string) ([]linking.IdentityPlayer, error) {
	rows, err := r.pool.Query(ctx, identityPlayerSelect+`
WHERE p.guild_id=$1 AND LOWER(p.display_name) = ANY(ARRAY(SELECT LOWER(x) FROM unnest($2::text[]) x))
ORDER BY p.last_seen_at DESC NULLS LAST, p.id LIMIT 10`, guildID, names)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (linking.IdentityPlayer, error) { return scanIdentityPlayer(row) })
}

func (r *IdentityRepository) IdentityPlayer(ctx context.Context, guildID, playerID int64) (*linking.IdentityPlayer, error) {
	p, err := scanIdentityPlayer(r.pool.QueryRow(ctx, identityPlayerSelect+`WHERE p.guild_id=$1 AND p.id=$2`, guildID, playerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &p, err
}

func (r *IdentityRepository) IdentityLink(ctx context.Context, guildID int64, discordUserID string) (*linking.IdentityLink, error) {
	var l linking.IdentityLink
	var seen []string
	err := r.pool.QueryRow(ctx, `
SELECT l.player_id, p.display_name, COALESCE(l.link_platform,''), COALESCE(l.verification_method,''), l.verified_at, COALESCE(l.role_sync_status,''),
 COALESCE((SELECT s.status FROM identity_sync_steps s WHERE s.guild_id=l.guild_id AND s.discord_user_id=l.discord_user_id AND s.step='NICKNAME'),''),
 COALESCE((SELECT array_agg(DISTINCT gs.platform) FROM player_server_activity a JOIN game_servers gs ON gs.id=a.server_id
           WHERE a.guild_id=l.guild_id AND a.player_id=l.player_id AND gs.platform IN ('PLAYSTATION','XBOX')), '{}')
FROM player_links l JOIN players p ON p.id=l.player_id
WHERE l.guild_id=$1 AND l.discord_user_id=$2 AND l.status='VERIFIED'`, guildID, discordUserID).
		Scan(&l.PlayerID, &l.Gamertag, &l.Platform, &l.Method, &l.VerifiedAt, &l.RoleSync, &l.Nickname, &seen)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if l.Platform == "" && len(seen) == 1 {
		l.Platform = seen[0]
	}
	return &l, nil
}

// linkTx makes playerID the member's verified player. The caller holds the identity lock and has
// established why this may happen. Another member's verified link is only ever replaced when the
// caller names that member in replaces.
func linkTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID string, playerID int64, platform, method, actorID, replaces string) error {
	var gamertag, dayzID string
	if err := tx.QueryRow(ctx, `SELECT display_name, dayz_player_id FROM players WHERE id=$1 AND guild_id=$2`, playerID, guildID).Scan(&gamertag, &dayzID); errors.Is(err, pgx.ErrNoRows) {
		return linking.ErrPlayerNotFound
	} else if err != nil {
		return err
	}
	holder, err := holderTx(ctx, tx, guildID, playerID)
	if err != nil {
		return err
	}
	if holder != "" && holder != discordUserID {
		if holder != replaces {
			return linking.ErrPlayerClaimed
		}
		if err := releaseTx(ctx, tx, guildID, holder, actorID, "TRANSFERRED"); err != nil {
			return err
		}
	}
	// A request or an ended link of someone else no longer stands for the player.
	if _, err := tx.Exec(ctx, `DELETE FROM player_links WHERE guild_id=$1 AND player_id=$2 AND discord_user_id<>$3`, guildID, playerID, discordUserID); err != nil {
		return err
	}
	var before *int64
	if err := tx.QueryRow(ctx, `SELECT player_id FROM player_links WHERE guild_id=$1 AND discord_user_id=$2 AND status='VERIFIED'`, guildID, discordUserID).Scan(&before); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO player_links(guild_id,player_id,discord_user_id,status,requested_username,verified_at,verification_method,link_platform,role_sync_status)
VALUES($1,$2,$3,'VERIFIED',$4,NOW(),NULLIF($5,''),$6,'PENDING')
ON CONFLICT(guild_id,discord_user_id) DO UPDATE SET player_id=EXCLUDED.player_id, status='VERIFIED', requested_username=EXCLUDED.requested_username,
 verified_at=NOW(), updated_at=NOW(), verification_method=EXCLUDED.verification_method, link_platform=EXCLUDED.link_platform,
 role_sync_status=CASE WHEN player_links.status='VERIFIED' AND player_links.role_sync_status='ASSIGNED' THEN 'ASSIGNED' ELSE 'PENDING' END,
 role_sync_attempts=0, role_sync_last_attempt_at=NULL, role_sync_error=NULL`, guildID, playerID, discordUserID, gamertag, method, platform); err != nil {
		return fmt.Errorf("write link: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE link_verifications SET status='EXPIRED' WHERE guild_id=$1 AND status='PENDING' AND (discord_user_id=$2 OR player_id=$3)`, guildID, discordUserID, playerID); err != nil {
		return err
	}
	if err := factionPlayerTx(ctx, tx, guildID, discordUserID, &playerID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM identity_sync_steps WHERE guild_id=$1 AND discord_user_id=$2`, guildID, discordUserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO identity_sync_steps(guild_id,discord_user_id,step,status) VALUES($1,$2,'NICKNAME','PENDING')`, guildID, discordUserID); err != nil {
		return err
	}
	event := "LINKED"
	switch {
	case before != nil && *before == playerID:
		event = "CONFIRMED"
	case before != nil:
		event = "CHANGED"
	}
	if err := eventTx(ctx, tx, guildID, discordUserID, actorID, &playerID, gamertag, event, method); err != nil {
		return err
	}
	if method == linking.MethodInGame {
		return passportTx(ctx, tx, guildID, discordUserID, platform, dayzID, gamertag)
	}
	return nil
}

func holderTx(ctx context.Context, tx pgx.Tx, guildID, playerID int64) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT discord_user_id FROM player_links WHERE guild_id=$1 AND player_id=$2 AND status='VERIFIED'`, guildID, playerID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// releaseTx ends a member's link. Only the association ends: the player, their statistics, points,
// purchases and the member's faction seat stay.
func releaseTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID, actorID, event string) error {
	var playerID int64
	var gamertag string
	err := tx.QueryRow(ctx, `UPDATE player_links l SET status='UNLINKED', verification_method=NULL, role_sync_status=NULL, updated_at=NOW()
FROM players p WHERE p.id=l.player_id AND l.guild_id=$1 AND l.discord_user_id=$2 AND l.status IN ('VERIFIED','PENDING') RETURNING l.player_id, p.display_name`, guildID, discordUserID).Scan(&playerID, &gamertag)
	if err != nil {
		return err
	}
	if err := factionPlayerTx(ctx, tx, guildID, discordUserID, nil); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE link_verifications SET status='EXPIRED' WHERE guild_id=$1 AND discord_user_id=$2 AND status='PENDING'`, guildID, discordUserID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO identity_sync_steps(guild_id,discord_user_id,step,status) VALUES($1,$2,'ROLE_REMOVE','PENDING')
ON CONFLICT(guild_id,discord_user_id,step) DO UPDATE SET status='PENDING', attempts=0, last_attempt_at=NULL, updated_at=NOW()`, guildID, discordUserID); err != nil {
		return err
	}
	if actorID != discordUserID {
		// Staff ended it, or gave the player to someone else: the member can't walk back in with
		// the proof they gave in this organization earlier.
		if _, err := tx.Exec(ctx, `UPDATE identity_passports pp SET revoked_at=NOW() FROM discord_guild_connections c, players p
WHERE c.guild_id=$1 AND pp.organization_id=c.organization_id AND pp.discord_user_id=$2 AND p.id=$3 AND pp.dayz_player_id=p.dayz_player_id AND pp.revoked_at IS NULL`, guildID, discordUserID, playerID); err != nil {
			return err
		}
	}
	return eventTx(ctx, tx, guildID, discordUserID, actorID, &playerID, gamertag, event, "")
}

// factionPlayerTx keeps the player stored on the member's faction seats equal to their link. The
// live map and territory alerts read it from there.
func factionPlayerTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID string, playerID *int64) error {
	_, err := tx.Exec(ctx, `UPDATE hub_faction_members m SET player_id=$3
FROM installations i, discord_guild_connections c, app_users u
WHERE i.id=m.installation_id AND c.id=i.discord_guild_connection_id AND c.guild_id=$1 AND u.id=m.user_id AND u.discord_user_id=$2 AND m.player_id IS DISTINCT FROM $3`, guildID, discordUserID, playerID)
	return err
}

func eventTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID, actorID string, playerID *int64, gamertag, event, method string) error {
	_, err := tx.Exec(ctx, `INSERT INTO identity_events(guild_id,discord_user_id,actor_discord_id,player_id,gamertag,event,method) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		guildID, discordUserID, actorID, playerID, gamertag, event, method)
	return err
}

// passportTx records that this community's organization saw the member prove the identity. It only
// ever touches the organization's own rows: what another organization attested is not its to change.
func passportTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID, platform, dayzID, gamertag string) error {
	var org int64
	if err := tx.QueryRow(ctx, `SELECT organization_id FROM discord_guild_connections WHERE guild_id=$1`, guildID).Scan(&org); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	// Another community of the same organization may be writing the same identity.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('champion-passport:' || $1::bigint::text, 0))`, org); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE identity_passports SET revoked_at=NOW() WHERE organization_id=$1 AND platform=$2 AND revoked_at IS NULL AND (dayz_player_id=$3 OR discord_user_id=$4)`, org, platform, dayzID, discordUserID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO identity_passports(discord_user_id,platform,dayz_player_id,gamertag,organization_id) VALUES($1,$2,$3,$4,$5)`, discordUserID, platform, dayzID, gamertag, org)
	return err
}

func (r *IdentityRepository) UnlinkIdentity(ctx context.Context, guildID int64, discordUserID, actorID string) (bool, error) {
	done := true
	err := r.locked(ctx, guildID, func(tx pgx.Tx) error {
		if err := closeOpenTx(ctx, tx, guildID, discordUserID); err != nil {
			return err
		}
		err := releaseTx(ctx, tx, guildID, discordUserID, actorID, "UNLINKED")
		if errors.Is(err, pgx.ErrNoRows) {
			done = false
			return nil
		}
		return err
	})
	return done && err == nil, err
}

func (r *IdentityRepository) LinkedGuilds(ctx context.Context, discordUserID string) ([]int64, error) {
	rows, err := r.pool.Query(ctx, `SELECT guild_id FROM player_links WHERE discord_user_id=$1 AND status IN ('VERIFIED','PENDING')`, discordUserID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

func (r *IdentityRepository) IdentityEvents(ctx context.Context, guildID int64, discordUserID string, limit int) ([]linking.IdentityEvent, error) {
	rows, err := r.pool.Query(ctx, `SELECT event, method, gamertag, actor_discord_id<>discord_user_id, created_at FROM identity_events WHERE guild_id=$1 AND discord_user_id=$2 ORDER BY created_at DESC, id DESC LIMIT $3`, guildID, discordUserID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (linking.IdentityEvent, error) {
		var e linking.IdentityEvent
		err := row.Scan(&e.Event, &e.Method, &e.Gamertag, &e.ByStaff, &e.At)
		return e, err
	})
}

// LinkPlayed links a member to a player nobody else holds. The caller has checked the playtime. A
// link they already have to that player stays as it is, with the proof it has.
func (r *IdentityRepository) LinkPlayed(ctx context.Context, guildID int64, discordUserID string, playerID int64, platform string) error {
	return r.locked(ctx, guildID, func(tx pgx.Tx) error {
		var mine, waiting bool
		var changes int
		if err := tx.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM player_links WHERE guild_id=$1 AND discord_user_id=$2 AND player_id=$3 AND status='VERIFIED'),
 EXISTS(SELECT 1 FROM identity_reviews WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'),
 (SELECT COUNT(DISTINCT player_id) FROM identity_events WHERE guild_id=$1 AND discord_user_id=$2 AND event IN ('LINKED','CHANGED') AND player_id<>$3 AND created_at > NOW() - INTERVAL '24 hours')`,
			guildID, discordUserID, playerID).Scan(&mine, &waiting, &changes); err != nil {
			return err
		}
		switch {
		case mine:
			return nil
		case waiting:
			return linking.ErrReviewOpen
		case changes >= linking.ChangesPerDay:
			return linking.ErrTooManyChanges
		}
		if err := closeOpenTx(ctx, tx, guildID, discordUserID); err != nil {
			return err
		}
		return linkTx(ctx, tx, guildID, discordUserID, playerID, platform, "", discordUserID, "")
	})
}

// --- the in-game check ----------------------------------------------------------------------------------

const challengeSelect = `SELECT c.id, c.guild_id, c.discord_user_id, c.player_id, p.display_name, c.platform, c.steps, c.step_index, c.wrong_count, c.status, c.created_at, c.expires_at, c.last_step_at
FROM identity_challenges c JOIN players p ON p.id=c.player_id `

func scanChallenge(row pgx.Row) (*linking.Challenge, error) {
	var c linking.Challenge
	err := row.Scan(&c.ID, &c.GuildID, &c.DiscordUserID, &c.PlayerID, &c.Gamertag, &c.Platform, &c.Steps, &c.StepIndex, &c.Wrong, &c.Status, &c.CreatedAt, &c.ExpiresAt, &c.LastStepAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (r *IdentityRepository) LatestChallenge(ctx context.Context, guildID int64, discordUserID string) (*linking.Challenge, error) {
	return scanChallenge(r.pool.QueryRow(ctx, challengeSelect+`WHERE c.guild_id=$1 AND c.discord_user_id=$2 ORDER BY c.created_at DESC, c.id DESC LIMIT 1`, guildID, discordUserID))
}

func (r *IdentityRepository) StartChallenge(ctx context.Context, c linking.Challenge) (*linking.Challenge, error) {
	var out *linking.Challenge
	err := r.locked(ctx, c.GuildID, func(tx pgx.Tx) error {
		var exists, waiting, strong bool
		var hour, onPlayer, changes int
		if err := tx.QueryRow(ctx, `SELECT
 EXISTS(SELECT 1 FROM players WHERE id=$3 AND guild_id=$1),
 EXISTS(SELECT 1 FROM identity_reviews WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'),
 EXISTS(SELECT 1 FROM player_links WHERE guild_id=$1 AND discord_user_id=$2 AND player_id=$3 AND status='VERIFIED' AND verification_method IS NOT NULL),
 (SELECT COUNT(*) FROM identity_challenges WHERE guild_id=$1 AND discord_user_id=$2 AND created_at > $4::timestamptz - INTERVAL '1 hour'),
 (SELECT COUNT(*) FROM identity_challenges WHERE player_id=$3 AND discord_user_id=$2 AND created_at > $4::timestamptz - INTERVAL '24 hours'),
 (SELECT COUNT(DISTINCT player_id) FROM identity_events WHERE guild_id=$1 AND discord_user_id=$2 AND event IN ('LINKED','CHANGED') AND player_id<>$3 AND created_at > $4::timestamptz - INTERVAL '24 hours')`,
			c.GuildID, c.DiscordUserID, c.PlayerID, c.CreatedAt).Scan(&exists, &waiting, &strong, &hour, &onPlayer, &changes); err != nil {
			return err
		}
		switch {
		case !exists:
			return linking.ErrPlayerNotFound
		case waiting:
			return linking.ErrReviewOpen
		case strong:
			return linking.ErrAlreadyLinked
		case hour >= linking.ChallengesPerHour || onPlayer >= linking.ChallengesPerPlayer:
			return linking.ErrTooManyTries
		case changes >= linking.ChangesPerDay:
			return linking.ErrTooManyChanges
		}
		if err := closeOpenTx(ctx, tx, c.GuildID, c.DiscordUserID); err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO identity_challenges(guild_id,discord_user_id,player_id,platform,steps,created_at,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			c.GuildID, c.DiscordUserID, c.PlayerID, c.Platform, c.Steps, c.CreatedAt, c.ExpiresAt).Scan(&id); err != nil {
			return err
		}
		var err error
		out, err = scanChallenge(tx.QueryRow(ctx, challengeSelect+`WHERE c.id=$1`, id))
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// closeOpenTx ends whatever the member had open: a new check or an unlink replaces it.
func closeOpenTx(ctx context.Context, tx pgx.Tx, guildID int64, discordUserID string) error {
	if _, err := tx.Exec(ctx, `UPDATE identity_challenges SET status=CASE WHEN expires_at < NOW() THEN 'EXPIRED' ELSE 'CANCELLED' END, finished_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'`, guildID, discordUserID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE identity_reviews SET status='CANCELLED', decided_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'`, guildID, discordUserID)
	return err
}

func (r *IdentityRepository) CancelChallenge(ctx context.Context, guildID int64, discordUserID string) error {
	_, err := r.pool.Exec(ctx, `UPDATE identity_challenges SET status='CANCELLED', finished_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'`, guildID, discordUserID)
	return err
}

// ApplyEmote gives a logged gesture to every open check on the player who made it. The usual gesture
// belongs to nobody's check and costs one indexed read.
func (r *IdentityRepository) ApplyEmote(ctx context.Context, guildID, serverID int64, dayzID, emote string, at time.Time) ([]linking.EmoteOutcome, error) {
	rows, err := r.pool.Query(ctx, `SELECT c.id FROM players p JOIN identity_challenges c ON c.player_id=p.id AND c.status='OPEN'
WHERE p.guild_id=$1 AND p.dayz_player_id=$2 AND c.expires_at > NOW() - make_interval(secs => $4)
 AND EXISTS(SELECT 1 FROM game_servers gs WHERE gs.id=$3 AND gs.guild_id=$1 AND COALESCE(gs.platform, c.platform)=c.platform)
ORDER BY c.id`, guildID, dayzID, serverID, linking.LogGrace.Seconds())
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var out []linking.EmoteOutcome
	for _, id := range ids {
		var o *linking.EmoteOutcome
		oneErr := r.locked(ctx, guildID, func(tx pgx.Tx) error {
			c, err := scanChallenge(tx.QueryRow(ctx, challengeSelect+`WHERE c.id=$1 FOR UPDATE OF c`, id))
			if err != nil || c == nil || !c.Advance(emote, at) {
				return err
			}
			o = &linking.EmoteOutcome{Challenge: *c}
			if _, err := tx.Exec(ctx, `UPDATE identity_challenges SET step_index=$2, wrong_count=$3, status=$4, last_step_at=$5, finished_at=CASE WHEN $4='OPEN' THEN NULL ELSE NOW() END WHERE id=$1`,
				id, c.StepIndex, c.Wrong, c.Status, c.LastStepAt); err != nil {
				return err
			}
			if c.Status != linking.ChallengePassed {
				return nil
			}
			holder, err := holderTx(ctx, tx, guildID, c.PlayerID)
			if err != nil {
				return err
			}
			if holder != "" && holder != c.DiscordUserID {
				o.Review, err = reviewTx(ctx, tx, linking.Review{GuildID: guildID, ServerID: serverID, DiscordUserID: c.DiscordUserID, PlayerID: c.PlayerID, Platform: c.Platform, Proven: true, HolderID: holder})
				return err
			}
			o.Linked = true
			return linkTx(ctx, tx, guildID, c.DiscordUserID, c.PlayerID, c.Platform, linking.MethodInGame, c.DiscordUserID, "")
		})
		if oneErr != nil {
			err = errors.Join(err, oneErr)
			continue
		}
		if o != nil {
			out = append(out, *o)
		}
	}
	return out, err
}

func (r *IdentityRepository) NoteEmoteLog(ctx context.Context, serverID int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE game_servers SET emote_log_seen_at=NOW() WHERE id=$1 AND emote_log_seen_at IS NULL`, serverID)
	return err
}

// --- staff requests --------------------------------------------------------------------------------------

const reviewSelect = `SELECT v.id, v.guild_id, v.server_id, v.discord_user_id, v.player_id, p.display_name, v.platform, v.kind, v.proven, v.holder_discord_user_id, v.status, v.decided_by_discord_id, v.created_at
FROM identity_reviews v JOIN players p ON p.id=v.player_id `

func scanReview(row pgx.Row) (*linking.Review, error) {
	var v linking.Review
	err := row.Scan(&v.ID, &v.GuildID, &v.ServerID, &v.DiscordUserID, &v.PlayerID, &v.Gamertag, &v.Platform, &v.Kind, &v.Proven, &v.HolderID, &v.Status, &v.DecidedBy, &v.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

func (r *IdentityRepository) OpenReview(ctx context.Context, guildID int64, discordUserID string) (*linking.Review, error) {
	return scanReview(r.pool.QueryRow(ctx, reviewSelect+`WHERE v.guild_id=$1 AND v.discord_user_id=$2 AND v.status='OPEN'`, guildID, discordUserID))
}

func reviewTx(ctx context.Context, tx pgx.Tx, v linking.Review) (*linking.Review, error) {
	if _, err := tx.Exec(ctx, `UPDATE identity_reviews SET status='CANCELLED', decided_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'`, v.GuildID, v.DiscordUserID); err != nil {
		return nil, err
	}
	kind := linking.ReviewVerify
	if v.HolderID != "" {
		kind = linking.ReviewRecover
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO identity_reviews(guild_id,server_id,discord_user_id,player_id,platform,kind,proven,holder_discord_user_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
		v.GuildID, v.ServerID, v.DiscordUserID, v.PlayerID, v.Platform, kind, v.Proven, v.HolderID).Scan(&id); err != nil {
		return nil, err
	}
	out, err := scanReview(tx.QueryRow(ctx, reviewSelect+`WHERE v.id=$1`, id))
	if err != nil {
		return nil, err
	}
	return out, eventTx(ctx, tx, v.GuildID, v.DiscordUserID, v.DiscordUserID, &v.PlayerID, out.Gamertag, "ASKED_STAFF", "")
}

func (r *IdentityRepository) CreateReview(ctx context.Context, v linking.Review) (*linking.Review, error) {
	var out *linking.Review
	err := r.locked(ctx, v.GuildID, func(tx pgx.Tx) error {
		var player, server, waiting, strong bool
		var day int
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM players WHERE id=$3 AND guild_id=$1),
 EXISTS(SELECT 1 FROM game_servers WHERE id=$4 AND guild_id=$1),
 EXISTS(SELECT 1 FROM identity_reviews WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'),
 EXISTS(SELECT 1 FROM player_links WHERE guild_id=$1 AND discord_user_id=$2 AND player_id=$3 AND status='VERIFIED' AND verification_method IS NOT NULL),
 (SELECT COUNT(*) FROM identity_reviews WHERE guild_id=$1 AND discord_user_id=$2 AND created_at > NOW() - INTERVAL '24 hours')`,
			v.GuildID, v.DiscordUserID, v.PlayerID, v.ServerID).Scan(&player, &server, &waiting, &strong, &day); err != nil {
			return err
		}
		switch {
		case !player || !server:
			return linking.ErrPlayerNotFound
		case waiting:
			return linking.ErrReviewOpen
		case strong:
			return linking.ErrAlreadyLinked
		case day >= 3:
			return linking.ErrTooManyTries
		}
		holder, err := holderTx(ctx, tx, v.GuildID, v.PlayerID)
		if err != nil {
			return err
		}
		v.HolderID, v.Proven = "", false
		if holder != v.DiscordUserID {
			v.HolderID = holder
		}
		if err := closeOpenTx(ctx, tx, v.GuildID, v.DiscordUserID); err != nil {
			return err
		}
		out, err = reviewTx(ctx, tx, v)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *IdentityRepository) CancelReview(ctx context.Context, guildID int64, discordUserID string) error {
	_, err := r.pool.Exec(ctx, `UPDATE identity_reviews SET status='CANCELLED', decided_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND status='OPEN'`, guildID, discordUserID)
	return err
}

// DecideReview answers a request once. An approval replaces only the holder the request named: if
// the player has moved to someone else since, it is refused and staff start over.
func (r *IdentityRepository) DecideReview(ctx context.Context, guildID, reviewID int64, staffID string, approve bool) (*linking.Review, error) {
	var out *linking.Review
	err := r.locked(ctx, guildID, func(tx pgx.Tx) error {
		v, err := scanReview(tx.QueryRow(ctx, reviewSelect+`WHERE v.id=$1 AND v.guild_id=$2 FOR UPDATE OF v`, reviewID, guildID))
		switch {
		case err != nil:
			return err
		case v == nil || v.Status != linking.ReviewOpen:
			return linking.ErrReviewClosed
		case staffID == "" || staffID == v.DiscordUserID:
			return linking.ErrOwnReview
		}
		v.Status, v.DecidedBy = linking.ReviewDenied, staffID
		if approve {
			v.Status = linking.ReviewApproved
			holder, err := holderTx(ctx, tx, guildID, v.PlayerID)
			if err != nil {
				return err
			}
			method := linking.MethodStaff
			if v.Proven {
				method = linking.MethodInGame
			}
			if err := linkTx(ctx, tx, guildID, v.DiscordUserID, v.PlayerID, v.Platform, method, staffID, v.HolderID); err != nil {
				return err
			}
			if holder == "" || holder == v.DiscordUserID {
				v.HolderID = "" // nobody lost the player
			}
		} else if err := eventTx(ctx, tx, guildID, v.DiscordUserID, staffID, &v.PlayerID, v.Gamertag, "STAFF_DENIED", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE identity_reviews SET status=$2, decided_by_discord_id=$3, decided_at=NOW() WHERE id=$1`, reviewID, v.Status, staffID); err != nil {
			return err
		}
		out = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// --- passports -------------------------------------------------------------------------------------------

// PassportsHere lists the member's own passports on platforms this community plays on, with the
// matching player of this community. One whose player here belongs to someone else is left out.
func (r *IdentityRepository) PassportsHere(ctx context.Context, guildID int64, discordUserID string) ([]linking.Passport, int64, error) {
	var org int64
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE((SELECT organization_id FROM discord_guild_connections WHERE guild_id=$1),0)`, guildID).Scan(&org); err != nil {
		return nil, 0, err
	}
	rows, err := r.pool.Query(ctx, `SELECT pp.id, pp.platform, pp.gamertag, pp.organization_id, pp.verified_at, COALESCE(p.id,0)
FROM identity_passports pp LEFT JOIN players p ON p.guild_id=$1 AND p.dayz_player_id=pp.dayz_player_id
WHERE pp.discord_user_id=$2 AND pp.revoked_at IS NULL
 AND EXISTS(SELECT 1 FROM game_servers gs WHERE gs.guild_id=$1 AND gs.active AND gs.platform=pp.platform)
 AND NOT EXISTS(SELECT 1 FROM player_links l WHERE l.guild_id=$1 AND l.player_id=p.id AND l.status='VERIFIED' AND l.discord_user_id<>$2)
ORDER BY pp.verified_at DESC, pp.id DESC LIMIT 20`, guildID, discordUserID)
	if err != nil {
		return nil, 0, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (linking.Passport, error) {
		var p linking.Passport
		err := row.Scan(&p.ID, &p.Platform, &p.Gamertag, &p.OrganizationID, &p.VerifiedAt, &p.PlayerID)
		return p, err
	})
	return list, org, err
}

func (r *IdentityRepository) UsePassport(ctx context.Context, guildID int64, discordUserID string, p linking.Passport) error {
	return r.locked(ctx, guildID, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM identity_passports pp JOIN players pl ON pl.id=$3 AND pl.guild_id=$4 AND pl.dayz_player_id=pp.dayz_player_id WHERE pp.id=$1 AND pp.discord_user_id=$2 AND pp.revoked_at IS NULL)`, p.ID, discordUserID, p.PlayerID, guildID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return linking.ErrPassportNotUsable
		}
		if err := closeOpenTx(ctx, tx, guildID, discordUserID); err != nil {
			return err
		}
		return linkTx(ctx, tx, guildID, discordUserID, p.PlayerID, p.Platform, linking.MethodPassport, discordUserID, "")
	})
}

func (r *IdentityRepository) RevokePassports(ctx context.Context, discordUserID string) error {
	_, err := r.pool.Exec(ctx, `UPDATE identity_passports SET revoked_at=NOW() WHERE discord_user_id=$1 AND revoked_at IS NULL`, discordUserID)
	return err
}

// --- follow-up work --------------------------------------------------------------------------------------

// QueueSync brings what is stored in step with the member's link and asks for the Discord part again.
func (r *IdentityRepository) QueueSync(ctx context.Context, guildID int64, discordUserID string) error {
	return r.locked(ctx, guildID, func(tx pgx.Tx) error {
		var playerID int64
		err := tx.QueryRow(ctx, `UPDATE player_links l SET requested_username=p.display_name, role_sync_status='PENDING', role_sync_attempts=0, role_sync_last_attempt_at=NULL, role_sync_error=NULL, updated_at=NOW()
FROM players p WHERE p.id=l.player_id AND l.guild_id=$1 AND l.discord_user_id=$2 AND l.status='VERIFIED' RETURNING l.player_id`, guildID, discordUserID).Scan(&playerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return linking.ErrPlayerNotLinked
		}
		if err != nil {
			return err
		}
		if err := factionPlayerTx(ctx, tx, guildID, discordUserID, &playerID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO identity_sync_steps(guild_id,discord_user_id,step,status) VALUES($1,$2,'NICKNAME','PENDING')
ON CONFLICT(guild_id,discord_user_id,step) DO UPDATE SET status='PENDING', attempts=0, last_attempt_at=NULL, updated_at=NOW()`, guildID, discordUserID)
		return err
	})
}

func (r *IdentityRepository) SyncDue(ctx context.Context, guildID int64, attempts int, every time.Duration, limit int) ([]linking.SyncJob, error) {
	rows, err := r.pool.Query(ctx, `SELECT discord_user_id, step FROM identity_sync_steps
WHERE guild_id=$1 AND status IN ('PENDING','FAILED') AND attempts < $2 AND (last_attempt_at IS NULL OR last_attempt_at < NOW() - make_interval(secs => $3)) AND updated_at < NOW() - INTERVAL '30 seconds'
ORDER BY last_attempt_at NULLS FIRST LIMIT $4`, guildID, attempts, every.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (linking.SyncJob, error) {
		var j linking.SyncJob
		err := row.Scan(&j.DiscordUserID, &j.Step)
		return j, err
	})
}

func (r *IdentityRepository) MarkSync(ctx context.Context, guildID int64, discordUserID, step, status string) error {
	_, err := r.pool.Exec(ctx, `UPDATE identity_sync_steps SET status=$4, attempts=attempts+1, last_attempt_at=NOW(), updated_at=NOW() WHERE guild_id=$1 AND discord_user_id=$2 AND step=$3`, guildID, discordUserID, step, status)
	return err
}

// --- what the screens show ------------------------------------------------------------------------------

// IdentityServer is one DayZ server of a community, as the link screens need it.
type IdentityServer struct {
	InstallationID, ServerID int64
	Name, Platform           string
	EmotesSeen               bool // its log is known to record gestures
}

// IdentityCommunity is a Discord server and its connected DayZ servers.
type IdentityCommunity struct {
	GuildRowID     int64
	DiscordGuildID string
	Name           string
	Servers        []IdentityServer
}

// Community reads a Discord server by its Discord ID; nil when Champion doesn't know it.
func (r *IdentityRepository) Community(ctx context.Context, discordGuildID string) (*IdentityCommunity, error) {
	rows, err := r.pool.Query(ctx, `SELECT g.id, COALESCE(NULLIF(c.guild_name,''),''), COALESCE(i.id,0), COALESCE(gs.id,0), COALESCE(gs.display_name,''), COALESCE(gs.platform,''), gs.emote_log_seen_at IS NOT NULL
FROM guilds g LEFT JOIN discord_guild_connections c ON c.guild_id=g.id
LEFT JOIN game_servers gs ON gs.guild_id=g.id AND gs.active
LEFT JOIN installations i ON i.game_server_id=gs.id AND i.discord_guild_connection_id=c.id
WHERE g.discord_guild_id=$1 ORDER BY gs.id`, discordGuildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out *IdentityCommunity
	for rows.Next() {
		var s IdentityServer
		c := IdentityCommunity{DiscordGuildID: discordGuildID}
		if err := rows.Scan(&c.GuildRowID, &c.Name, &s.InstallationID, &s.ServerID, &s.Name, &s.Platform, &s.EmotesSeen); err != nil {
			return nil, err
		}
		if out == nil {
			out = &c
		}
		if s.ServerID > 0 {
			out.Servers = append(out.Servers, s)
		}
	}
	return out, rows.Err()
}

// GuildInstallations maps every community to its installations, for the rollout switch.
func (r *IdentityRepository) GuildInstallations(ctx context.Context) (map[int64][]int64, error) {
	rows, err := r.pool.Query(ctx, `SELECT c.guild_id, i.id FROM installations i JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id WHERE i.game_server_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var g, i int64
		if err := rows.Scan(&g, &i); err != nil {
			return nil, err
		}
		out[g] = append(out[g], i)
	}
	return out, rows.Err()
}

// IdentityServices is what Champion really holds for a linked player on one server.
type IdentityServices struct {
	SeenHere      bool // sessions, kills or deaths on this server
	Kills, Deaths int
	Playtime      time.Duration
	HasPoints     bool // a wallet or bank account exists
	Faction, Tag  string
}

func (r *IdentityRepository) Services(ctx context.Context, guildID, serverID, playerID int64, discordUserID string) (IdentityServices, error) {
	var s IdentityServices
	var seconds int64
	err := r.pool.QueryRow(ctx, `SELECT
 (SELECT COUNT(*) FROM kills WHERE guild_id=$1 AND server_id=$2 AND killer_player_id=$3),
 (SELECT COUNT(*) FROM deaths WHERE guild_id=$1 AND server_id=$2 AND player_id=$3),
 COALESCE((SELECT total_observed_seconds FROM player_server_activity WHERE guild_id=$1 AND server_id=$2 AND player_id=$3),-1),
 EXISTS(SELECT 1 FROM player_points WHERE guild_id=$1 AND player_id=$3) OR EXISTS(SELECT 1 FROM bank_accounts WHERE guild_id=$1 AND player_id=$3),
 COALESCE(f.name,''), COALESCE(f.tag,'')
FROM (SELECT 1) one LEFT JOIN LATERAL (SELECT f.name, f.tag FROM hub_faction_members m JOIN hub_factions f ON f.id=m.faction_id JOIN installations i ON i.id=m.installation_id JOIN app_users u ON u.id=m.user_id
 WHERE i.game_server_id=$2 AND u.discord_user_id=$4 LIMIT 1) f ON TRUE`, guildID, serverID, playerID, discordUserID).
		Scan(&s.Kills, &s.Deaths, &seconds, &s.HasPoints, &s.Faction, &s.Tag)
	s.SeenHere = seconds >= 0 || s.Kills > 0 || s.Deaths > 0
	if seconds > 0 {
		s.Playtime = time.Duration(seconds) * time.Second
	}
	return s, err
}

// Review reads one request of a community.
func (r *IdentityRepository) Review(ctx context.Context, guildID, reviewID int64) (*linking.Review, error) {
	return scanReview(r.pool.QueryRow(ctx, reviewSelect+`WHERE v.guild_id=$1 AND v.id=$2`, guildID, reviewID))
}

// MyCommunities names the communities a member is linked in. It is only ever shown to that member.
func (r *IdentityRepository) MyCommunities(ctx context.Context, discordUserID string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT COALESCE(NULLIF(c.guild_name,''),'A Champion community') FROM player_links l JOIN discord_guild_connections c ON c.guild_id=l.guild_id
WHERE l.discord_user_id=$1 AND l.status='VERIFIED' ORDER BY l.verified_at DESC NULLS LAST LIMIT 15`, discordUserID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
