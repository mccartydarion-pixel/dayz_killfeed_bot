package database

// AutopilotSQL stores CHAMPIONS Autopilot (docs/AUTOPILOT.md). Additive: six new tables, nothing
// existing is altered. Every row belongs to one installation and goes with it.
//
// The policy is its own versioned record on purpose: the automations document (upgrade_settings)
// is replaced whole by PUT /upgrades, so anything stored there would be erased by an older client.
const AutopilotSQL = `
-- The platform-wide emergency stop: one row. No row, or an unreadable row, means "unknown", and
-- unknown denies every Autopilot effect.
CREATE TABLE IF NOT EXISTS autopilot_global (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    stopped BOOLEAN NOT NULL DEFAULT FALSE,
    reason TEXT NOT NULL DEFAULT '',
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
INSERT INTO autopilot_global (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

-- One row per installation that ever opened Autopilot. No row means OFF.
CREATE TABLE IF NOT EXISTS autopilot_policies (
    installation_id BIGINT PRIMARY KEY REFERENCES installations(id) ON DELETE CASCADE,
    mode TEXT NOT NULL DEFAULT 'OFF',
    paused BOOLEAN NOT NULL DEFAULT FALSE,
    paused_by TEXT NOT NULL DEFAULT '',
    paused_at TIMESTAMPTZ,
    policy JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- version goes up on every policy save; approvals and saves name the version they saw.
    version BIGINT NOT NULL DEFAULT 1,
    -- enabled_at: when Autopilot last started acting (switched on, or resumed). Nothing due
    -- before it is ever run, so switching on or resuming never replays missed work.
    enabled_at TIMESTAMPTZ,
    last_evaluated_at TIMESTAMPTZ,
    last_error TEXT NOT NULL DEFAULT '',
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_autopilot_policies_active ON autopilot_policies (installation_id) WHERE mode <> 'OFF';

-- A specific action offered for approval. One per logical effect (business_key).
CREATE TABLE IF NOT EXISTS autopilot_proposals (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    action TEXT NOT NULL,
    business_key TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    fingerprint TEXT NOT NULL,
    policy_version BIGINT NOT NULL,
    status TEXT NOT NULL DEFAULT 'PROPOSED',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TIMESTAMPTZ,
    decision_reason TEXT NOT NULL DEFAULT '',
    UNIQUE (installation_id, action, business_key)
);
CREATE INDEX IF NOT EXISTS idx_autopilot_proposals_open ON autopilot_proposals (installation_id, created_at DESC) WHERE status = 'PROPOSED';

-- The durable claim and the outcome of one effect. The primary key is the business key:
-- installation, action and the logical event or local period. Two replicas, a retry, a restart
-- or a manual and an automatic trigger all meet on this row, and only one of them inserts it.
CREATE TABLE IF NOT EXISTS autopilot_effects (
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    action TEXT NOT NULL,
    business_key TEXT NOT NULL,
    -- CLAIMED (in flight) | DONE | RETRY (proven not sent) | FAILED | REVIEW (outcome unknown)
    -- | CANCELLED | SKIPPED
    status TEXT NOT NULL DEFAULT 'CLAIMED',
    origin TEXT NOT NULL DEFAULT 'AUTOPILOT',
    proposal_id BIGINT,
    attempts INT NOT NULL DEFAULT 1,
    next_attempt_at TIMESTAMPTZ,
    external_ref TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    claimed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (installation_id, action, business_key)
);
CREATE INDEX IF NOT EXISTS idx_autopilot_effects_open ON autopilot_effects (installation_id, updated_at) WHERE status IN ('CLAIMED', 'RETRY', 'REVIEW');

-- What Autopilot decided and what happened, for the timeline. Decisions (kind DECISION) and
-- outcomes (kind OUTCOME) are separate rows. dedupe keeps a repeated decision to one row.
CREATE TABLE IF NOT EXISTS autopilot_activity (
    id BIGSERIAL PRIMARY KEY,
    installation_id BIGINT NOT NULL REFERENCES installations(id) ON DELETE CASCADE,
    at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    kind TEXT NOT NULL,
    action TEXT NOT NULL DEFAULT '',
    business_key TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL DEFAULT 'system',
    dedupe TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_autopilot_activity_dedupe ON autopilot_activity (installation_id, dedupe) WHERE dedupe IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_autopilot_activity_recent ON autopilot_activity (installation_id, at DESC);

-- The one private control panel of an installation. generation counts confirmed losses of the
-- message, so each posting has its own business key.
CREATE TABLE IF NOT EXISTS autopilot_panels (
    installation_id BIGINT PRIMARY KEY REFERENCES installations(id) ON DELETE CASCADE,
    channel_id TEXT NOT NULL DEFAULT '',
    message_id TEXT NOT NULL DEFAULT '',
    generation INT NOT NULL DEFAULT 0,
    content_hash TEXT NOT NULL DEFAULT '',
    -- NONE | POSTED | MISSING (confirmed deleted) | BLOCKED (privacy or permission) | UNKNOWN
    status TEXT NOT NULL DEFAULT 'NONE',
    last_error TEXT NOT NULL DEFAULT '',
    last_edited_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`

// AutopilotEffectDestinationSQL adds autopilot_effects.destination: the Discord channel an effect
// was sent to, written before the send. A send whose answer was lost is then looked for in that
// channel, whatever the settings point at afterwards. Additive; existing rows read as ”.
const AutopilotEffectDestinationSQL = `
ALTER TABLE autopilot_effects ADD COLUMN IF NOT EXISTS destination TEXT NOT NULL DEFAULT '';
`
