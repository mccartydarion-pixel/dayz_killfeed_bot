package database

// The tables behind the official channels (docs/CHANNEL_MODULES.md). Every one is new; no existing
// table, column or row is changed, so a bot from before these migrations runs unaffected.
//
//   - 0154 factions: registrations waiting for staff, territory claims, player raid reports, and
//     the few history facts no other table keeps (a disbanded faction, a new number one).
//   - 0155 recruitment: looking-for-faction posts, opt-in free agents, direct invitations.
//   - 0156 economy: a Discord server's transfer and bounty limits, player transfers, who paid for
//     a bounty (so an unclaimed one is paid back), and who stays off the rich list.

const FactionChannelsSQL = `
CREATE TABLE IF NOT EXISTS installation_faction_settings (
    installation_id BIGINT PRIMARY KEY REFERENCES installations(id) ON DELETE CASCADE,
    registration_approval BOOLEAN NOT NULL DEFAULT FALSE,
    ranking_metric TEXT NOT NULL DEFAULT 'KILLS',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS faction_registration_requests (
    id BIGSERIAL PRIMARY KEY,
    organization_id BIGINT NOT NULL,
    installation_id BIGINT NOT NULL,
    user_id BIGINT NOT NULL REFERENCES app_users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    tag TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    recruitment_status TEXT NOT NULL DEFAULT 'CLOSED' CHECK (recruitment_status IN ('OPEN','INVITE_ONLY','CLOSED')),
    status TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','APPROVED','REJECTED','WITHDRAWN')),
    faction_id BIGINT REFERENCES hub_factions(id) ON DELETE SET NULL,
    reviewed_by_discord_user_id TEXT NOT NULL DEFAULT '',
    reviewed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (installation_id, organization_id) REFERENCES installations(id, organization_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_faction_registration_user ON faction_registration_requests(installation_id, user_id) WHERE status = 'PENDING';
CREATE UNIQUE INDEX IF NOT EXISTS uq_faction_registration_name ON faction_registration_requests(installation_id, LOWER(name)) WHERE status = 'PENDING';
CREATE UNIQUE INDEX IF NOT EXISTS uq_faction_registration_tag ON faction_registration_requests(installation_id, LOWER(tag)) WHERE status = 'PENDING';

CREATE TABLE IF NOT EXISTS faction_milestones (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    faction_id BIGINT REFERENCES hub_factions(id) ON DELETE SET NULL,
    faction_label TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('DISBANDED','REACHED_FIRST')),
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_faction_milestones_installation ON faction_milestones(installation_id, occurred_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS faction_rank_days (
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    metric TEXT NOT NULL,
    day DATE NOT NULL,
    ranks JSONB NOT NULL,
    PRIMARY KEY (installation_id, metric, day)
);

CREATE TABLE IF NOT EXISTS territory_claims (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    server_id BIGINT NOT NULL REFERENCES game_servers(id) ON DELETE CASCADE,
    zone_key TEXT NOT NULL,
    faction_id BIGINT NOT NULL REFERENCES hub_factions(id) ON DELETE CASCADE,
    requested_by_user_id BIGINT REFERENCES app_users(id) ON DELETE SET NULL,
    status TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','APPROVED','REJECTED')),
    reviewed_by_discord_user_id TEXT NOT NULL DEFAULT '',
    reviewed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_territory_claims_pending ON territory_claims(server_id, zone_key, faction_id) WHERE status = 'PENDING';

CREATE TABLE IF NOT EXISTS raid_reports (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    reporter_user_id BIGINT REFERENCES app_users(id) ON DELETE SET NULL,
    attacker_faction_id BIGINT REFERENCES hub_factions(id) ON DELETE SET NULL,
    attacker_label TEXT NOT NULL,
    defender_faction_id BIGINT REFERENCES hub_factions(id) ON DELETE SET NULL,
    defender_label TEXT NOT NULL,
    location TEXT NOT NULL,
    raided_on DATE NOT NULL,
    evidence TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT 'UNKNOWN' CHECK (outcome IN ('UNKNOWN','SUCCESS','FAILED')),
    status TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','VERIFIED','REJECTED')),
    reviewed_by_discord_user_id TEXT NOT NULL DEFAULT '',
    reviewed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_raid_reports_installation ON raid_reports(installation_id, status, id DESC);`

const RecruitmentChannelsSQL = `
CREATE TABLE IF NOT EXISTS faction_seekers (
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES app_users(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('LFF','FREE_AGENT')),
    experience TEXT NOT NULL DEFAULT '',
    playstyle TEXT NOT NULL DEFAULT '',
    availability TEXT NOT NULL DEFAULT '',
    faction_type TEXT NOT NULL DEFAULT '',
    contact TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (installation_id, kind, user_id)
);

CREATE TABLE IF NOT EXISTS hub_faction_invites (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL,
    faction_id BIGINT NOT NULL,
    user_id BIGINT NOT NULL REFERENCES app_users(id) ON DELETE CASCADE,
    invited_by_user_id BIGINT REFERENCES app_users(id) ON DELETE SET NULL,
    status TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','ACCEPTED','DECLINED','CANCELLED')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    responded_at TIMESTAMPTZ,
    FOREIGN KEY (faction_id, installation_id) REFERENCES hub_factions(id, installation_id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_hub_faction_invites_pending ON hub_faction_invites(faction_id, user_id) WHERE status = 'PENDING';
CREATE INDEX IF NOT EXISTS idx_hub_faction_invites_user ON hub_faction_invites(installation_id, user_id) WHERE status = 'PENDING';`

const EconomyChannelsSQL = `
CREATE TABLE IF NOT EXISTS guild_economy_settings (
    guild_id BIGINT PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    transfer_min BIGINT NOT NULL DEFAULT 1 CHECK (transfer_min >= 1),
    transfer_max BIGINT NOT NULL DEFAULT 0 CHECK (transfer_max >= 0),
    transfer_daily_limit BIGINT NOT NULL DEFAULT 0 CHECK (transfer_daily_limit >= 0),
    player_bounties BOOLEAN NOT NULL DEFAULT TRUE,
    bounty_min BIGINT NOT NULL DEFAULT 100 CHECK (bounty_min >= 1),
    bounty_max BIGINT NOT NULL DEFAULT 0 CHECK (bounty_max >= 0),
    bounty_days INTEGER NOT NULL DEFAULT 7 CHECK (bounty_days BETWEEN 1 AND 90),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS point_transfers (
    id BIGSERIAL PRIMARY KEY,
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    server_id BIGINT REFERENCES game_servers(id) ON DELETE SET NULL,
    sender_player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    recipient_player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    amount BIGINT NOT NULL CHECK (amount > 0),
    request_key TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (sender_player_id <> recipient_player_id),
    UNIQUE (guild_id, sender_player_id, request_key)
);
CREATE INDEX IF NOT EXISTS idx_point_transfers_sender ON point_transfers(guild_id, sender_player_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_point_transfers_recipient ON point_transfers(guild_id, recipient_player_id, created_at DESC);

CREATE TABLE IF NOT EXISTS bounty_funding (
    bounty_id BIGINT PRIMARY KEY REFERENCES bounties(id) ON DELETE CASCADE,
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    amount BIGINT NOT NULL CHECK (amount > 0),
    request_key TEXT NOT NULL,
    refunded_at TIMESTAMPTZ,
    UNIQUE (guild_id, player_id, request_key)
);
CREATE INDEX IF NOT EXISTS idx_bounty_funding_open ON bounty_funding(bounty_id) WHERE refunded_at IS NULL;

CREATE TABLE IF NOT EXISTS rich_list_optouts (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, player_id)
);`

// PlayerBankSQL (migration 0157, docs/BANKING.md). bank_accounts holds what a player put in the
// bank; bank_movements is its append-only record, one row per deposit or withdrawal, tied to the
// ledger row that took the points from (or gave them back to) the wallet.
const PlayerBankSQL = `
CREATE TABLE IF NOT EXISTS bank_accounts (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    balance BIGINT NOT NULL DEFAULT 0 CHECK (balance >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, player_id)
);

CREATE TABLE IF NOT EXISTS bank_movements (
    id BIGSERIAL PRIMARY KEY,
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    player_id BIGINT NOT NULL REFERENCES players(id) ON DELETE CASCADE,
    ledger_id BIGINT NOT NULL UNIQUE REFERENCES point_transactions(id) ON DELETE CASCADE,
    amount BIGINT NOT NULL CHECK (amount <> 0),
    bank_after BIGINT NOT NULL CHECK (bank_after >= 0),
    request_key TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (guild_id, player_id, request_key)
);

CREATE OR REPLACE FUNCTION bank_movements_append_only() RETURNS trigger AS $fn$
BEGIN
    -- Removing a whole guild or player cascades here from inside a foreign key trigger.
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'bank_movements is append-only';
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_bank_movements_append_only ON bank_movements;
CREATE TRIGGER trg_bank_movements_append_only BEFORE UPDATE OR DELETE ON bank_movements FOR EACH ROW EXECUTE FUNCTION bank_movements_append_only();

ALTER TABLE guild_economy_settings ADD COLUMN IF NOT EXISTS player_transfers BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE guild_economy_settings ADD COLUMN IF NOT EXISTS bank_name TEXT NOT NULL DEFAULT '';
ALTER TABLE guild_economy_settings ADD COLUMN IF NOT EXISTS bank_deposits BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE guild_economy_settings ADD COLUMN IF NOT EXISTS bank_move_max BIGINT NOT NULL DEFAULT 0 CHECK (bank_move_max >= 0);
ALTER TABLE guild_economy_settings ADD COLUMN IF NOT EXISTS bank_shortcuts BIGINT[] NOT NULL DEFAULT '{1000,5000,10000}';`
