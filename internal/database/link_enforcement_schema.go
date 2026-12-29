package database

// LinkEnforcementSQL (migration 0165, docs/LINK_ENFORCEMENT.md) adds account-linking enforcement:
//
//   - link_enforcement_settings: one row per game server that has opened the feature. mode starts
//     OFF. ban_check_at is when the owner confirmed that a ban starts and ends on this server
//     without a restart; ENFORCE is impossible without it (the CHECK stands behind the API).
//   - link_enforcement_players: gameplay time proven by the game log, per player and server.
//   - link_enforcement_bans: every ban this feature decided on, also the ones it only would have
//     made (WATCHED). A row is written before Nitrado is asked to do anything.
//
// New tables only: nothing that exists is changed.
const LinkEnforcementSQL = `
CREATE TABLE IF NOT EXISTS link_enforcement_settings (
 server_id BIGINT PRIMARY KEY REFERENCES game_servers(id) ON DELETE CASCADE,
 installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
 mode TEXT NOT NULL DEFAULT 'OFF' CHECK (mode IN ('OFF','WATCH','ENFORCE')),
 grace_minutes INTEGER NOT NULL DEFAULT 60 CHECK (grace_minutes BETWEEN 10 AND 1440),
 ban_minutes INTEGER NOT NULL DEFAULT 30 CHECK (ban_minutes BETWEEN 5 AND 1440),
 repeat_minutes INTEGER NOT NULL DEFAULT 10 CHECK (repeat_minutes BETWEEN 5 AND 1440),
 invite_url TEXT NOT NULL DEFAULT '',
 ban_reason TEXT NOT NULL DEFAULT '',
 notify_bans BOOLEAN NOT NULL DEFAULT TRUE,
 notify_lifts BOOLEAN NOT NULL DEFAULT TRUE,
 ban_check_at TIMESTAMPTZ,
 ban_check_by TEXT NOT NULL DEFAULT '',
 last_evidence_at TIMESTAMPTZ,
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 CHECK (mode <> 'ENFORCE' OR ban_check_at IS NOT NULL)
);

CREATE TABLE IF NOT EXISTS link_enforcement_players (
 server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
 player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
 counted_seconds BIGINT NOT NULL DEFAULT 0 CHECK (counted_seconds >= 0),
 due_seconds BIGINT,
 session_open BOOLEAN NOT NULL DEFAULT FALSE,
 last_evidence_at TIMESTAMPTZ NOT NULL,
 linked_seen BOOLEAN NOT NULL DEFAULT FALSE,
 relink_grace_used BOOLEAN NOT NULL DEFAULT FALSE,
 exempt BOOLEAN NOT NULL DEFAULT FALSE,
 hold_until TIMESTAMPTZ,
 review_reminded_at TIMESTAMPTZ,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY (server_id, player_id)
);
CREATE INDEX IF NOT EXISTS idx_link_enforcement_players_player ON link_enforcement_players(player_id);
CREATE INDEX IF NOT EXISTS idx_link_enforcement_players_open ON link_enforcement_players(server_id, last_evidence_at) WHERE session_open;

CREATE TABLE IF NOT EXISTS link_enforcement_bans (
 id BIGSERIAL PRIMARY KEY,
 server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
 player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
 player_name TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('WATCHED','PENDING','ACTIVE','ENDED','CANCELLED','SKIPPED','FAILED')),
 manual BOOLEAN NOT NULL DEFAULT FALSE,
 actor TEXT NOT NULL DEFAULT '',
 reason TEXT NOT NULL DEFAULT '',
 counted_seconds BIGINT NOT NULL,
 ban_minutes INTEGER NOT NULL,
 created_at TIMESTAMPTZ NOT NULL,
 write_started_at TIMESTAMPTZ,
 applied_at TIMESTAMPTZ,
 expires_at TIMESTAMPTZ,
 lift_requested_at TIMESTAMPTZ,
 seen_playing_at TIMESTAMPTZ,
 ended_at TIMESTAMPTZ,
 outcome TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0,
 next_attempt_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_link_enforcement_bans_open ON link_enforcement_bans(server_id, player_id) WHERE status IN ('PENDING','ACTIVE');
CREATE INDEX IF NOT EXISTS idx_link_enforcement_bans_history ON link_enforcement_bans(server_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_link_enforcement_bans_player ON link_enforcement_bans(player_id);
`
