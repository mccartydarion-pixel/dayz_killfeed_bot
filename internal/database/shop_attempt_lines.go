package database

// ShopAttemptLinesSQL (migration 0168, docs/SHOP_CONSTRUCTION_DELIVERY.md) lets ONE delivery attempt
// stage a cart order: several classes at the attempt's single position. It belongs to the attempt
// ledger (0054) and is named like its migrations.
//
//   - shop_delivery_attempt_lines: one row per class of a cart attempt (line number, class,
//     quantity). An attempt without rows is the ordinary single-class attempt and behaves exactly
//     as before. Rows are written once, together with the attempt while it is PLAN_CREATED, and are
//     never changed or removed afterwards (SA422): the exact file an attempt stages can always be
//     rebuilt from the ledger. The attempt's own class_name and quantity hold the first line's class
//     and the total number of units.
//   - trg_shop_delivery_attempt_lines_check: an attempt leaves PLAN_CREATED for FILE_PREPARED only
//     when its lines (if any) add up to its quantity, start with its class and are exactly the
//     classes and quantities of the order's items; an attempt for a pickup order must have lines.
//   - shop_delivery_attempt_guard is REPLACED by a copy of the 0054 function with one rule widened:
//     a new attempt is accepted for a MANUAL_COORDINATE delivery (as before) or for the
//     MANUAL_PICKUP delivery of a department order. Every other line of the function is the 0054
//     text (TestAttemptGuard0168IsThe0054GuardWithOneRuleWidened). This is the only existing object
//     the migration replaces; no table is altered and no row is rewritten.
//
// Nothing creates a cart attempt while the department switch (0169) is off, which is the default.
const ShopAttemptLinesSQL = `
CREATE TABLE IF NOT EXISTS shop_delivery_attempt_lines (
    attempt_row_id BIGINT NOT NULL REFERENCES shop_delivery_attempts(id) ON DELETE CASCADE,
    line_no INT NOT NULL CHECK (line_no BETWEEN 1 AND 10),
    class_name TEXT NOT NULL CHECK (class_name ~ '^[A-Za-z][A-Za-z0-9_]{1,63}$'),
    quantity INT NOT NULL CHECK (quantity BETWEEN 1 AND 10),
    PRIMARY KEY (attempt_row_id, line_no),
    CONSTRAINT uq_shop_delivery_attempt_lines_class UNIQUE (attempt_row_id, class_name)
);

-- Lines are written with the attempt and never afterwards.
CREATE OR REPLACE FUNCTION shop_delivery_attempt_lines_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
    a_state TEXT;
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT a.state INTO a_state FROM shop_delivery_attempts a WHERE a.id = NEW.attempt_row_id FOR UPDATE;
        IF NOT FOUND OR a_state <> 'PLAN_CREATED' THEN
            RAISE EXCEPTION 'attempt lines are written only while the attempt is PLAN_CREATED' USING ERRCODE = 'SA422';
        END IF;
        IF NEW.line_no <> (SELECT COUNT(*) + 1 FROM shop_delivery_attempt_lines l WHERE l.attempt_row_id = NEW.attempt_row_id) THEN
            RAISE EXCEPTION 'attempt lines are numbered 1, 2, 3 ...' USING ERRCODE = 'SA422';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE' THEN
        -- Only the cascade from a deleted attempt removes lines (the attempt row is gone by then).
        IF EXISTS (SELECT 1 FROM shop_delivery_attempts a WHERE a.id = OLD.attempt_row_id) THEN
            RAISE EXCEPTION 'attempt lines are immutable' USING ERRCODE = 'SA422';
        END IF;
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'attempt lines are immutable' USING ERRCODE = 'SA422';
END
$fn$;
DROP TRIGGER IF EXISTS trg_shop_delivery_attempt_lines_guard ON shop_delivery_attempt_lines;
CREATE TRIGGER trg_shop_delivery_attempt_lines_guard BEFORE INSERT OR UPDATE OR DELETE ON shop_delivery_attempt_lines
    FOR EACH ROW EXECUTE FUNCTION shop_delivery_attempt_lines_guard();

-- An attempt is prepared only with lines that are exactly the order.
CREATE OR REPLACE FUNCTION shop_delivery_attempt_lines_check() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
    n INT; total INT; first_class TEXT; d_policy TEXT; d_purchase BIGINT;
BEGIN
    IF NOT (OLD.state = 'PLAN_CREATED' AND NEW.state = 'FILE_PREPARED') THEN
        RETURN NEW;
    END IF;
    SELECT COUNT(*), COALESCE(SUM(l.quantity), 0), MIN(l.class_name) FILTER (WHERE l.line_no = 1) INTO n, total, first_class
      FROM shop_delivery_attempt_lines l WHERE l.attempt_row_id = NEW.id;
    SELECT sd.delivery_policy, sd.purchase_id INTO d_policy, d_purchase FROM shop_deliveries sd WHERE sd.id = NEW.delivery_id;
    IF n = 0 THEN
        IF d_policy IS DISTINCT FROM 'MANUAL_COORDINATE' THEN
            RAISE EXCEPTION 'an attempt for a pickup order needs its lines' USING ERRCODE = 'SA422';
        END IF;
        RETURN NEW;
    END IF;
    IF total <> NEW.quantity OR first_class IS DISTINCT FROM NEW.class_name THEN
        RAISE EXCEPTION 'the attempt lines do not add up to the attempt' USING ERRCODE = 'SA422';
    END IF;
    IF EXISTS (
        (SELECT l.class_name, SUM(l.quantity)::bigint FROM shop_delivery_attempt_lines l WHERE l.attempt_row_id = NEW.id GROUP BY l.class_name
         EXCEPT
         SELECT i.class_name, SUM(i.quantity)::bigint FROM shop_purchase_items i WHERE i.purchase_id = d_purchase GROUP BY i.class_name)
        UNION ALL
        (SELECT i.class_name, SUM(i.quantity)::bigint FROM shop_purchase_items i WHERE i.purchase_id = d_purchase GROUP BY i.class_name
         EXCEPT
         SELECT l.class_name, SUM(l.quantity)::bigint FROM shop_delivery_attempt_lines l WHERE l.attempt_row_id = NEW.id GROUP BY l.class_name)) THEN
        RAISE EXCEPTION 'the attempt lines are not the order''s items' USING ERRCODE = 'SA422';
    END IF;
    RETURN NEW;
END
$fn$;
DROP TRIGGER IF EXISTS trg_shop_delivery_attempt_lines_check ON shop_delivery_attempts;
CREATE TRIGGER trg_shop_delivery_attempt_lines_check BEFORE UPDATE OF state ON shop_delivery_attempts
    FOR EACH ROW EXECUTE FUNCTION shop_delivery_attempt_lines_check();

-- The 0054 guard with one rule widened (see the comment above this migration).
CREATE OR REPLACE FUNCTION shop_delivery_attempt_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE
    d_status TEXT; d_policy TEXT; p_status TEXT; p_department TEXT; actor TEXT; note TEXT;
BEGIN
    actor := COALESCE(current_setting('champion.actor', true), '');
    note := left(COALESCE(current_setting('champion.evidence', true), ''), 1024);
    IF actor = '' THEN
        RAISE EXCEPTION 'shop attempt change without champion.actor' USING ERRCODE = 'SA422';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'PLAN_CREATED' THEN
            RAISE EXCEPTION 'a shop attempt starts at PLAN_CREATED' USING ERRCODE = 'SA422';
        END IF;
        SELECT sd.status, sd.delivery_policy, sp.status, sp.department INTO d_status, d_policy, p_status, p_department
          FROM shop_deliveries sd JOIN shop_purchases sp ON sp.id = sd.purchase_id AND sp.installation_id = sd.installation_id
         WHERE sd.id = NEW.delivery_id AND sd.organization_id = NEW.organization_id AND sd.installation_id = NEW.installation_id
         FOR UPDATE OF sd;
        IF NOT FOUND OR d_status <> 'MANUAL_READY' OR NOT (d_policy = 'MANUAL_COORDINATE' OR (d_policy = 'MANUAL_PICKUP' AND p_department IS NOT NULL)) OR p_status <> 'PENDING_FULFILLMENT' THEN
            RAISE EXCEPTION 'the delivery is not open for an automatic attempt' USING ERRCODE = 'SA411';
        END IF;
        IF EXISTS (SELECT 1 FROM shop_delivery_attempts a WHERE a.delivery_id = NEW.delivery_id AND a.state NOT IN ('ABANDONED','UNSTAGED')) THEN
            RAISE EXCEPTION 'an earlier attempt is open, fulfilled or under review' USING ERRCODE = 'SA410';
        END IF;
        IF NEW.attempt <> (SELECT COUNT(*) + 1 FROM shop_delivery_attempts a WHERE a.delivery_id = NEW.delivery_id) THEN
            RAISE EXCEPTION 'the attempt number does not follow the delivery history' USING ERRCODE = 'SA412';
        END IF;
        IF NEW.before_sha256 IS NOT NULL OR NEW.staged_sha256 IS NOT NULL OR NEW.staged_at IS NOT NULL OR NEW.unstage_verified_at IS NOT NULL
           OR NEW.fulfilled_at IS NOT NULL OR NEW.review_resolution IS NOT NULL THEN
            RAISE EXCEPTION 'a new shop attempt carries no evidence' USING ERRCODE = 'SA422';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.id <> OLD.id OR NEW.organization_id <> OLD.organization_id OR NEW.installation_id <> OLD.installation_id OR NEW.delivery_id <> OLD.delivery_id
       OR NEW.attempt <> OLD.attempt OR NEW.attempt_id <> OLD.attempt_id OR NEW.fingerprint <> OLD.fingerprint
       OR NEW.artifact_path <> OLD.artifact_path OR NEW.class_name <> OLD.class_name OR NEW.quantity <> OLD.quantity
       OR NEW.pos_x <> OLD.pos_x OR NEW.pos_y <> OLD.pos_y OR NEW.pos_z <> OLD.pos_z
       OR NEW.drop_source_file <> OLD.drop_source_file OR NEW.drop_source_offset <> OLD.drop_source_offset
       OR NEW.created_at <> OLD.created_at THEN
        RAISE EXCEPTION 'a shop attempt identity is immutable' USING ERRCODE = 'SA422';
    END IF;
    -- Evidence is write-once: a recorded digest, boot or observation is never changed.
    IF (OLD.before_sha256 IS NOT NULL AND NEW.before_sha256 IS DISTINCT FROM OLD.before_sha256)
       OR (OLD.staged_sha256 IS NOT NULL AND NEW.staged_sha256 IS DISTINCT FROM OLD.staged_sha256)
       OR (OLD.unstaged_sha256 IS NOT NULL AND NEW.unstaged_sha256 IS DISTINCT FROM OLD.unstaged_sha256)
       OR (OLD.staged_at IS NOT NULL AND NEW.staged_at IS DISTINCT FROM OLD.staged_at)
       OR (OLD.staged_boot_file IS NOT NULL AND NEW.staged_boot_file IS DISTINCT FROM OLD.staged_boot_file)
       OR (OLD.restart_boot_file IS NOT NULL AND NEW.restart_boot_file IS DISTINCT FROM OLD.restart_boot_file)
       OR (OLD.restart_observed_at IS NOT NULL AND NEW.restart_observed_at IS DISTINCT FROM OLD.restart_observed_at)
       OR (OLD.unstage_verified_at IS NOT NULL AND NEW.unstage_verified_at IS DISTINCT FROM OLD.unstage_verified_at)
       OR (OLD.item_observed_at IS NOT NULL AND NEW.item_observed_at IS DISTINCT FROM OLD.item_observed_at)
       OR (OLD.pickup_observed_at IS NOT NULL AND NEW.pickup_observed_at IS DISTINCT FROM OLD.pickup_observed_at)
       OR (OLD.second_boot_file IS NOT NULL AND NEW.second_boot_file IS DISTINCT FROM OLD.second_boot_file)
       OR (OLD.second_boot_started_at IS NOT NULL AND NEW.second_boot_started_at IS DISTINCT FROM OLD.second_boot_started_at)
       OR (OLD.no_respawn_checked_at IS NOT NULL AND NEW.no_respawn_checked_at IS DISTINCT FROM OLD.no_respawn_checked_at)
       OR (OLD.failure_reason IS NOT NULL AND NEW.failure_reason IS DISTINCT FROM OLD.failure_reason) THEN
        RAISE EXCEPTION 'shop attempt evidence is write-once' USING ERRCODE = 'SA422';
    END IF;
    IF NEW.state = OLD.state THEN
        -- The only change to a terminal attempt: resolving a FAILED_REVIEW once.
        IF OLD.state = 'FAILED_REVIEW' AND OLD.review_resolution IS NULL AND NEW.review_resolution IS NOT NULL THEN
            INSERT INTO shop_delivery_attempt_events(attempt_row_id, from_state, to_state, actor, evidence)
            VALUES (OLD.id, OLD.state, NEW.state, actor, left('review resolved: ' || NEW.review_resolution || CASE WHEN note <> '' THEN ' - ' || note ELSE '' END, 1024));
            NEW.updated_at := NOW();
            RETURN NEW;
        END IF;
        IF OLD.state IN ('FULFILLED','ABANDONED','UNSTAGED','FAILED_REVIEW') OR NEW.review_resolution IS DISTINCT FROM OLD.review_resolution
           OR NEW.review_resolved_by IS DISTINCT FROM OLD.review_resolved_by OR NEW.review_resolved_at IS DISTINCT FROM OLD.review_resolved_at THEN
            RAISE EXCEPTION 'a terminal shop attempt is immutable' USING ERRCODE = 'SA422';
        END IF;
        NEW.updated_at := NOW();
        RETURN NEW;
    END IF;
    IF (OLD.state, NEW.state) NOT IN (
        ('PLAN_CREATED','FILE_PREPARED'), ('PLAN_CREATED','ABANDONED'),
        ('FILE_PREPARED','FILE_STAGED'), ('FILE_PREPARED','ABANDONED'),
        ('FILE_STAGED','AWAITING_RESTART'), ('FILE_STAGED','UNSTAGED'), ('FILE_STAGED','FAILED_REVIEW'),
        ('AWAITING_RESTART','RESTART_OBSERVED'), ('AWAITING_RESTART','UNSTAGED'), ('AWAITING_RESTART','FAILED_REVIEW'),
        ('RESTART_OBSERVED','UNSTAGE_REQUIRED'), ('RESTART_OBSERVED','FAILED_REVIEW'),
        ('UNSTAGE_REQUIRED','VERIFICATION_REQUIRED'), ('UNSTAGE_REQUIRED','FAILED_REVIEW'),
        ('VERIFICATION_REQUIRED','FULFILLED'), ('VERIFICATION_REQUIRED','FAILED_REVIEW')) THEN
        RAISE EXCEPTION 'invalid shop attempt transition % -> %', OLD.state, NEW.state USING ERRCODE = 'SA422';
    END IF;
    IF NEW.review_resolution IS NOT NULL THEN
        RAISE EXCEPTION 'a review is resolved only after FAILED_REVIEW' USING ERRCODE = 'SA422';
    END IF;
    IF NEW.state = 'FILE_PREPARED' THEN
        SELECT sd.status, sp.status INTO d_status, p_status
          FROM shop_deliveries sd JOIN shop_purchases sp ON sp.id = sd.purchase_id AND sp.installation_id = sd.installation_id
         WHERE sd.id = NEW.delivery_id FOR UPDATE OF sd;
        IF d_status <> 'MANUAL_READY' OR p_status <> 'PENDING_FULFILLMENT' THEN
            RAISE EXCEPTION 'the delivery was refunded or closed: abandon this attempt' USING ERRCODE = 'SA411';
        END IF;
    END IF;
    INSERT INTO shop_delivery_attempt_events(attempt_row_id, from_state, to_state, actor, evidence)
    VALUES (OLD.id, OLD.state, NEW.state, actor, note);
    NEW.updated_at := NOW();
    RETURN NEW;
END
$fn$;
`

// ShopConstructionRestartDeliverySQL (migration 0169, docs/SHOP_CONSTRUCTION_DELIVERY.md) is what
// restart delivery of department orders needs outside the ledger. Additive only: three columns, no
// existing row rewritten, no existing object replaced.
//
//   - shop_auto_delivery_settings.construction_restart_delivery: the owner's per-installation
//     switch for cart orders of the construction department. FALSE for every installation: nothing
//     changes until a person switches it on, and even then the worker lock, the installation switch
//     and the construction_shop flag must all be on as well.
//   - shop_deliveries.restart_delivery_note / restart_delivery_noted_at: why the worker has not
//     placed a queued cart order yet (a short code such as NO_POSITION), shown to the buyer and to
//     staff. It is information only: no attempt exists because of it and no rule reads it.
const ShopConstructionRestartDeliverySQL = `
ALTER TABLE shop_auto_delivery_settings
    ADD COLUMN IF NOT EXISTS construction_restart_delivery BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE shop_deliveries
    ADD COLUMN IF NOT EXISTS restart_delivery_note TEXT CHECK (restart_delivery_note IS NULL OR restart_delivery_note ~ '^[A-Z][A-Z0-9_]{1,39}$'),
    ADD COLUMN IF NOT EXISTS restart_delivery_noted_at TIMESTAMPTZ;
`

// ShopDeliveryPreferenceSQL (migration 0170, docs/SHOP_CONSTRUCTION_DELIVERY.md) stores where the
// buyer of a department cart order asked for it to be placed. Additive: eight nullable columns on
// shop_deliveries, one guard trigger of its own, no existing row rewritten (every existing delivery
// keeps NULL, which is read as LOGOUT_POSITION - the behaviour before this migration).
//
//   - delivery_preference: PURCHASE_POSITION or LOGOUT_POSITION, written once with the delivery.
//   - purchase_pos_*: for PURCHASE_POSITION, the buyer's logged position at checkout (with the
//     altitude and the ADM line it came from). All six or none, and only with PURCHASE_POSITION.
//   - restart_position_source: which kind of position the worker planned the newest attempt at
//     (PURCHASE, LOGOUT or LAST_SEEN). Information only; the worker writes it.
//
// The preference and the purchase position never change after the delivery is written
// (shop_delivery_preference_guard).
const ShopDeliveryPreferenceSQL = `
ALTER TABLE shop_deliveries
    ADD COLUMN IF NOT EXISTS delivery_preference TEXT CHECK (delivery_preference IS NULL OR delivery_preference IN ('PURCHASE_POSITION','LOGOUT_POSITION')),
    ADD COLUMN IF NOT EXISTS purchase_pos_x DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS purchase_pos_z DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS purchase_pos_y DOUBLE PRECISION,
    ADD COLUMN IF NOT EXISTS purchase_pos_observed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS purchase_pos_source_file TEXT,
    ADD COLUMN IF NOT EXISTS purchase_pos_source_offset BIGINT CHECK (purchase_pos_source_offset IS NULL OR purchase_pos_source_offset > 0),
    ADD COLUMN IF NOT EXISTS restart_position_source TEXT CHECK (restart_position_source IS NULL OR restart_position_source IN ('PURCHASE','LOGOUT','LAST_SEEN'));

CREATE OR REPLACE FUNCTION shop_delivery_preference_guard() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
    IF TG_OP = 'UPDATE' AND (NEW.delivery_preference IS DISTINCT FROM OLD.delivery_preference
        OR NEW.purchase_pos_x IS DISTINCT FROM OLD.purchase_pos_x OR NEW.purchase_pos_z IS DISTINCT FROM OLD.purchase_pos_z
        OR NEW.purchase_pos_y IS DISTINCT FROM OLD.purchase_pos_y OR NEW.purchase_pos_observed_at IS DISTINCT FROM OLD.purchase_pos_observed_at
        OR NEW.purchase_pos_source_file IS DISTINCT FROM OLD.purchase_pos_source_file
        OR NEW.purchase_pos_source_offset IS DISTINCT FROM OLD.purchase_pos_source_offset) THEN
        RAISE EXCEPTION 'the delivery preference of an order is fixed at checkout';
    END IF;
    IF (NEW.purchase_pos_x IS NULL) <> (NEW.purchase_pos_z IS NULL) OR (NEW.purchase_pos_x IS NULL) <> (NEW.purchase_pos_y IS NULL)
        OR (NEW.purchase_pos_x IS NULL) <> (NEW.purchase_pos_observed_at IS NULL) OR (NEW.purchase_pos_x IS NULL) <> (NEW.purchase_pos_source_file IS NULL)
        OR (NEW.purchase_pos_x IS NULL) <> (NEW.purchase_pos_source_offset IS NULL) THEN
        RAISE EXCEPTION 'a purchase position is stored whole or not at all';
    END IF;
    IF NEW.purchase_pos_x IS NOT NULL AND NEW.delivery_preference IS DISTINCT FROM 'PURCHASE_POSITION' THEN
        RAISE EXCEPTION 'a purchase position belongs to a PURCHASE_POSITION order only';
    END IF;
    RETURN NEW;
END $fn$;
DROP TRIGGER IF EXISTS trg_shop_delivery_preference_guard ON shop_deliveries;
CREATE TRIGGER trg_shop_delivery_preference_guard BEFORE INSERT OR UPDATE ON shop_deliveries
    FOR EACH ROW EXECUTE FUNCTION shop_delivery_preference_guard();
`
