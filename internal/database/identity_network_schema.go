package database

// IdentityNetworkSQL is Account Link 2.0 (docs/ACCOUNT_LINK.md). Additive only: player_links stays
// the one record of who is who, and nothing in it is rewritten. Links made before this keep
// verification_method NULL ("verified the old way") and stay valid.
//
//   - identity_challenges: one in-game ownership check. The steps are gestures the player performs
//     on the server; the server's own log answers them. A separate table from link_verifications,
//     so the older reconnect code can never complete one.
//   - identity_reviews: a request for staff, either to verify a member or to move a player that is
//     linked to someone else. Nothing changes until staff approve it.
//   - identity_passports: a member's proven gaming identity, as attested by one organization.
//     Several organizations can attest the same identity; none can alter another's row.
//   - identity_events: append-only history of link changes.
//   - identity_sync_steps: follow-up work outside the database (nickname, taking a role away) that
//     is retried on its own.
//   - game_servers.emote_log_seen_at: when this server's log was first seen to record a gesture.
const IdentityNetworkSQL = `
ALTER TABLE player_links ADD COLUMN IF NOT EXISTS verification_method TEXT;
ALTER TABLE player_links ADD COLUMN IF NOT EXISTS link_platform TEXT;
ALTER TABLE game_servers ADD COLUMN IF NOT EXISTS emote_log_seen_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS identity_challenges (
 id BIGSERIAL PRIMARY KEY,
 guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
 discord_user_id TEXT NOT NULL,
 player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
 platform TEXT NOT NULL CHECK (platform IN ('PLAYSTATION','XBOX')),
 steps TEXT[] NOT NULL CHECK (cardinality(steps) >= 3),
 step_index INTEGER NOT NULL DEFAULT 0,
 wrong_count INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','PASSED','FAILED','EXPIRED','CANCELLED')),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 expires_at TIMESTAMPTZ NOT NULL,
 last_step_at TIMESTAMPTZ,
 finished_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_identity_challenges_open ON identity_challenges(guild_id, discord_user_id) WHERE status = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_identity_challenges_player_open ON identity_challenges(player_id) WHERE status = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_identity_challenges_user ON identity_challenges(guild_id, discord_user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_identity_challenges_player ON identity_challenges(player_id, created_at DESC);

CREATE TABLE IF NOT EXISTS identity_reviews (
 id BIGSERIAL PRIMARY KEY,
 guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
 server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
 discord_user_id TEXT NOT NULL,
 player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
 platform TEXT NOT NULL CHECK (platform IN ('PLAYSTATION','XBOX')),
 kind TEXT NOT NULL CHECK (kind IN ('VERIFY','RECOVER')),
 proven BOOLEAN NOT NULL DEFAULT FALSE,
 holder_discord_user_id TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','APPROVED','DENIED','CANCELLED')),
 decided_by_discord_id TEXT NOT NULL DEFAULT '',
 decided_at TIMESTAMPTZ,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_identity_reviews_open ON identity_reviews(guild_id, discord_user_id) WHERE status = 'OPEN';
CREATE INDEX IF NOT EXISTS idx_identity_reviews_player ON identity_reviews(player_id);

CREATE TABLE IF NOT EXISTS identity_passports (
 id BIGSERIAL PRIMARY KEY,
 discord_user_id TEXT NOT NULL,
 platform TEXT NOT NULL CHECK (platform IN ('PLAYSTATION','XBOX')),
 dayz_player_id TEXT NOT NULL CHECK (dayz_player_id <> ''),
 gamertag TEXT NOT NULL,
 organization_id BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
 verified_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 revoked_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_identity_passports_identity ON identity_passports(organization_id, platform, dayz_player_id) WHERE revoked_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_identity_passports_user ON identity_passports(discord_user_id, platform, organization_id) WHERE revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS identity_events (
 id BIGSERIAL PRIMARY KEY,
 guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
 discord_user_id TEXT NOT NULL,
 actor_discord_id TEXT NOT NULL DEFAULT '',
 player_id BIGINT REFERENCES players(id) ON DELETE SET NULL,
 gamertag TEXT NOT NULL DEFAULT '',
 event TEXT NOT NULL,
 method TEXT NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_identity_events_user ON identity_events(guild_id, discord_user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_identity_events_player ON identity_events(player_id);

CREATE TABLE IF NOT EXISTS identity_sync_steps (
 guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
 discord_user_id TEXT NOT NULL,
 step TEXT NOT NULL CHECK (step IN ('NICKNAME','ROLE_REMOVE')),
 status TEXT NOT NULL CHECK (status IN ('PENDING','DONE','FAILED','SKIPPED')),
 attempts INTEGER NOT NULL DEFAULT 0,
 last_attempt_at TIMESTAMPTZ,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY (guild_id, discord_user_id, step)
);
CREATE INDEX IF NOT EXISTS idx_identity_sync_due ON identity_sync_steps(guild_id, last_attempt_at) WHERE status IN ('PENDING','FAILED');
`
