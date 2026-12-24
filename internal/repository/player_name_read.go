package repository

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// playerNameInGuild returns a player's display name if the player belongs to guildID: the tenant
// check behind BountyRepository.PlayerName and EconomyRepository.PlayerName. A player that does
// not exist, or belongs to another guild, is found=false with no error.
func playerNameInGuild(ctx context.Context, pool *pgxpool.Pool, guildID, playerID int64) (string, bool, error) {
	var name string
	err := pool.QueryRow(ctx, `SELECT display_name FROM players WHERE id=$1 AND guild_id=$2`, playerID, guildID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}
