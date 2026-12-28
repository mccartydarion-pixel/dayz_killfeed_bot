package database

// MemberOnboardingSQL (migration 0164, docs/MEMBER_ONBOARDING.md): the steps a new Discord member
// finishes before Champion gives them the community's member role. Two new tables; nothing that
// exists is changed. Whether a member is linked is never stored here: player_links is the only
// answer to that.
const MemberOnboardingSQL = `
CREATE TABLE IF NOT EXISTS guild_onboarding (
    guild_id BIGINT PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    mode TEXT NOT NULL DEFAULT 'OFF' CHECK (mode IN ('OFF','WATCH','ON')),
    member_role_id TEXT NOT NULL DEFAULT '' CHECK (char_length(member_role_id) <= 32),
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (mode = 'OFF' OR member_role_id <> '')
);
CREATE TABLE IF NOT EXISTS onboarding_members (
    guild_id BIGINT NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    discord_user_id TEXT NOT NULL CHECK (char_length(discord_user_id) BETWEEN 1 AND 32),
    rules_accepted_at TIMESTAMPTZ,
    rules_version TEXT NOT NULL DEFAULT '',
    confirmed_at TIMESTAMPTZ,
    answers JSONB NOT NULL DEFAULT '{}'::jsonb,
    answered_at TIMESTAMPTZ,
    granted BOOLEAN NOT NULL DEFAULT FALSE,
    checked_at TIMESTAMPTZ,
    retry_at TIMESTAMPTZ,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, discord_user_id)
);
`
