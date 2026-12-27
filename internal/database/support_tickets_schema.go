package database

// SupportTicketsSQL (migration 0159, docs/SUPPORT_TICKETS.md): general player support tickets in the
// ticket store the Shop already has.
//
// Additive and forward-only. Every existing row of shop_order_tickets becomes kind ORDER through the
// column default and keeps its status, resolution and channel; no row is rewritten by hand.
//
//   - shop_order_tickets.kind: ORDER (about one purchase, as before) or GENERAL (no purchase, a
//     category and a subject). purchase_id is optional only for GENERAL.
//   - GENERAL uses its own statuses (WAITING_STAFF, WAITING_PLAYER, CLOSED). A bot from before this
//     migration claims and filters tickets by OPEN and RESOLVED, so it never picks one up.
//   - general_channel_*: retries of a general ticket's private channel. channel_delete_after is when
//     a closed general ticket's channel is removed; an ORDER ticket's channel is never removed.
//   - support_ticket_messages: the replies of general tickets (the first message is
//     shop_order_tickets.reason). post_* is the delivery of each one into the Discord channel.
//   - shop_ticket_discord_setup.support_category_id: general channels get their own category, because
//     Discord allows 50 channels in one and ORDER channels are never removed from theirs.
const SupportTicketsSQL = `
ALTER TABLE shop_order_tickets ALTER COLUMN purchase_id DROP NOT NULL;
ALTER TABLE shop_order_tickets
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'ORDER' CHECK (kind IN ('ORDER','GENERAL')),
    ADD COLUMN IF NOT EXISTS category TEXT CHECK (category IS NULL OR category IN ('ACCOUNT','POINTS','GAMEPLAY','REPORT_PLAYER','BUG','OTHER')),
    ADD COLUMN IF NOT EXISTS subject TEXT CHECK (subject IS NULL OR char_length(subject) BETWEEN 4 AND 100),
    ADD COLUMN IF NOT EXISTS client_key TEXT CHECK (client_key IS NULL OR char_length(client_key) BETWEEN 8 AND 64),
    ADD COLUMN IF NOT EXISTS last_message_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_staff_message_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS general_channel_attempts INTEGER NOT NULL DEFAULT 0 CHECK (general_channel_attempts >= 0),
    ADD COLUMN IF NOT EXISTS general_channel_after TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ADD COLUMN IF NOT EXISTS channel_delete_after TIMESTAMPTZ;

DO $$
DECLARE c RECORD;
BEGIN
    FOR c IN
        SELECT con.conname FROM pg_constraint con
         WHERE con.conrelid = 'shop_order_tickets'::regclass AND con.contype = 'c'
           AND pg_get_constraintdef(con.oid) LIKE '%status%'
    LOOP
        EXECUTE format('ALTER TABLE shop_order_tickets DROP CONSTRAINT %I', c.conname);
    END LOOP;
END $$;
ALTER TABLE shop_order_tickets
    ADD CONSTRAINT shop_order_tickets_kind_status CHECK (
        (kind = 'ORDER' AND status IN ('OPEN','RESOLVED')) OR
        (kind = 'GENERAL' AND status IN ('WAITING_STAFF','WAITING_PLAYER','CLOSED'))),
    ADD CONSTRAINT shop_order_tickets_kind_resolved CHECK (
        (kind = 'ORDER' AND (status = 'RESOLVED') = (resolved_at IS NOT NULL AND resolution IS NOT NULL)) OR
        (kind = 'GENERAL' AND (status = 'CLOSED') = (resolved_at IS NOT NULL) AND resolution IS NULL)),
    ADD CONSTRAINT shop_order_tickets_kind_fields CHECK (
        (kind = 'ORDER' AND purchase_id IS NOT NULL AND category IS NULL AND subject IS NULL AND channel_delete_after IS NULL) OR
        (kind = 'GENERAL' AND purchase_id IS NULL AND category IS NOT NULL AND subject IS NOT NULL
             AND client_key IS NOT NULL AND last_message_at IS NOT NULL));

CREATE UNIQUE INDEX IF NOT EXISTS uq_shop_order_tickets_client_key
    ON shop_order_tickets (installation_id, opened_by_discord_id, client_key) WHERE client_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_shop_order_tickets_player
    ON shop_order_tickets (installation_id, player_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_shop_order_tickets_general_channel
    ON shop_order_tickets (id) WHERE kind = 'GENERAL' AND status <> 'CLOSED' AND discord_channel_id IS NULL;
CREATE INDEX IF NOT EXISTS idx_shop_order_tickets_channel_delete
    ON shop_order_tickets (channel_delete_after) WHERE channel_delete_after IS NOT NULL;

CREATE TABLE IF NOT EXISTS support_ticket_messages (
    id BIGSERIAL PRIMARY KEY,
    ticket_id BIGINT NOT NULL REFERENCES shop_order_tickets(id) ON DELETE CASCADE,
    organization_id BIGINT NOT NULL,
    installation_id BIGINT NOT NULL,
    author_role TEXT NOT NULL CHECK (author_role IN ('PLAYER','STAFF','SYSTEM')),
    author_discord_id TEXT NOT NULL CHECK (char_length(author_discord_id) BETWEEN 1 AND 32),
    via TEXT NOT NULL CHECK (via IN ('SITE','DISCORD')),
    body TEXT NOT NULL CHECK (char_length(body) BETWEEN 1 AND 1500),
    client_key TEXT CHECK (client_key IS NULL OR char_length(client_key) BETWEEN 8 AND 64),
    post_state TEXT NOT NULL DEFAULT 'PENDING' CHECK (post_state IN ('PENDING','POSTED','FAILED')),
    post_attempts INTEGER NOT NULL DEFAULT 0 CHECK (post_attempts >= 0),
    post_after TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    discord_message_id TEXT CHECK (discord_message_id IS NULL OR char_length(discord_message_id) BETWEEN 1 AND 32),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (installation_id, organization_id) REFERENCES installations(id, organization_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_support_ticket_messages_ticket ON support_ticket_messages (ticket_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_support_ticket_messages_client_key
    ON support_ticket_messages (ticket_id, author_discord_id, client_key) WHERE client_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_support_ticket_messages_author
    ON support_ticket_messages (installation_id, author_discord_id, created_at) WHERE author_role = 'PLAYER';
CREATE INDEX IF NOT EXISTS idx_support_ticket_messages_pending
    ON support_ticket_messages (ticket_id, id) WHERE post_state = 'PENDING';

ALTER TABLE shop_ticket_discord_setup
    ADD COLUMN IF NOT EXISTS support_category_id TEXT CHECK (support_category_id IS NULL OR char_length(support_category_id) BETWEEN 1 AND 32);
`
