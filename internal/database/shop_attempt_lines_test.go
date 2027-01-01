package database

import (
	"strings"
	"testing"
)

func guardFunctionText(t *testing.T, sql string) string {
	t.Helper()
	start := strings.Index(sql, "CREATE OR REPLACE FUNCTION shop_delivery_attempt_guard()")
	if start < 0 {
		t.Fatal("no shop_delivery_attempt_guard in the migration")
	}
	end := strings.Index(sql[start:], "$fn$;")
	if end < 0 {
		t.Fatal("the guard function does not end")
	}
	return sql[start : start+end+len("$fn$;")]
}

// Migration 0168 replaces the ledger's attempt guard. The replacement is the 0054 function with
// exactly one rule widened - a new attempt is also accepted for the pickup delivery of a department
// order - and nothing else: every other creation rule, the immutable identity, the write-once
// evidence and the state machine are the 0054 text, character for character.
func TestAttemptGuard0168IsThe0054GuardWithOneRuleWidened(t *testing.T) {
	want := guardFunctionText(t, ShopDeliveryAttemptsSQL)
	for _, r := range [][2]string{
		{"d_status TEXT; d_policy TEXT; p_status TEXT; actor TEXT; note TEXT;", "d_status TEXT; d_policy TEXT; p_status TEXT; p_department TEXT; actor TEXT; note TEXT;"},
		{"SELECT sd.status, sd.delivery_policy, sp.status INTO d_status, d_policy, p_status\n", "SELECT sd.status, sd.delivery_policy, sp.status, sp.department INTO d_status, d_policy, p_status, p_department\n"},
		{"d_policy <> 'MANUAL_COORDINATE' OR", "NOT (d_policy = 'MANUAL_COORDINATE' OR (d_policy = 'MANUAL_PICKUP' AND p_department IS NOT NULL)) OR"},
	} {
		if strings.Count(want, r[0]) != 1 {
			t.Fatalf("the 0054 guard no longer contains %q exactly once", r[0])
		}
		want = strings.Replace(want, r[0], r[1], 1)
	}
	if got := guardFunctionText(t, ShopAttemptLinesSQL); got != want {
		t.Fatalf("the 0168 guard differs from the 0054 guard by more than the one widened rule:\n%s", got)
	}
	if strings.Count(ShopAttemptLinesSQL, "CREATE OR REPLACE FUNCTION shop_delivery_attempt_guard()") != 1 {
		t.Fatal("the guard is defined more than once")
	}
}

// 0168 and 0169 drop nothing, alter no ledger table and rewrite no row; the department switch and
// the note are plain additive columns and the switch is off for every installation.
func TestRestartDeliveryMigrationsAreAdditive(t *testing.T) {
	for name, sql := range map[string]string{"0168": ShopAttemptLinesSQL, "0169": ShopConstructionRestartDeliverySQL, "0170": ShopDeliveryPreferenceSQL} {
		flat := strings.Join(strings.Fields(sql), " ")
		for _, forbidden := range []string{"DROP TABLE", "DROP COLUMN", "DROP CONSTRAINT", "DROP INDEX", "TRUNCATE", "ALTER TABLE shop_delivery_attempts", "UPDATE shop_", "DELETE FROM", "ALTER COLUMN"} {
			if strings.Contains(flat, forbidden) {
				t.Errorf("%s contains %q", name, forbidden)
			}
		}
	}
	flat := strings.Join(strings.Fields(ShopConstructionRestartDeliverySQL), " ")
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS construction_restart_delivery BOOLEAN NOT NULL DEFAULT FALSE",
		"ADD COLUMN IF NOT EXISTS restart_delivery_note TEXT CHECK",
		"ADD COLUMN IF NOT EXISTS restart_delivery_noted_at TIMESTAMPTZ",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("0169 lacks %q", want)
		}
	}
	if strings.Contains(flat, "CREATE ") {
		t.Error("0169 creates an object")
	}
	// 0170: nullable columns without defaults (no existing row gets a value) and its own guard only.
	flat = strings.Join(strings.Fields(ShopDeliveryPreferenceSQL), " ")
	for _, column := range []string{"delivery_preference TEXT", "purchase_pos_x DOUBLE PRECISION", "purchase_pos_z DOUBLE PRECISION", "purchase_pos_y DOUBLE PRECISION",
		"purchase_pos_observed_at TIMESTAMPTZ", "purchase_pos_source_file TEXT", "purchase_pos_source_offset BIGINT", "restart_position_source TEXT"} {
		if !strings.Contains(flat, "ADD COLUMN IF NOT EXISTS "+column) {
			t.Errorf("0170 lacks the column %q", column)
		}
	}
	if strings.Contains(flat, "DEFAULT") || strings.Contains(flat, "NOT NULL,") || strings.Count(flat, "ALTER TABLE") != 1 || !strings.Contains(flat, "ALTER TABLE shop_deliveries ADD COLUMN") {
		t.Error("0170 does more to existing tables than add nullable columns to shop_deliveries")
	}
	if created := sqlObjects(createdObjectRe, ShopDeliveryPreferenceSQL); len(created) != 2 || !created["shop_delivery_preference_guard"] || !created["trg_shop_delivery_preference_guard"] {
		t.Errorf("0170 creates %v", created)
	}
}
