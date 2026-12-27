package repository

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCaseEvidenceGaps(t *testing.T) {
	r := func(from, to int64, build bool) CaseEvidenceRange {
		return CaseEvidenceRange{FromOffset: from, ToOffset: to, BuildLines: build}
	}
	for name, tt := range map[string]struct {
		ranges        []CaseEvidenceRange
		from, through int64
		build         bool
		want          []CaseEvidenceRange
		inner         int
	}{
		"nothing recorded is all unproven": {nil, 0, 100, false, []CaseEvidenceRange{r(0, 100, false)}, 0},
		"complete":                         {[]CaseEvidenceRange{r(0, 100, false)}, 0, 100, false, nil, 0},
		"ends before the checkpoint":       {[]CaseEvidenceRange{r(0, 60, false)}, 0, 100, false, []CaseEvidenceRange{r(60, 100, false)}, 0},
		"started late":                     {[]CaseEvidenceRange{r(40, 100, false)}, 0, 100, false, []CaseEvidenceRange{r(0, 40, false)}, 0},
		"inner hole":                       {[]CaseEvidenceRange{r(0, 40, false), r(60, 100, false)}, 0, 100, false, []CaseEvidenceRange{r(40, 60, false)}, 1},
		"overlap and contained":            {[]CaseEvidenceRange{r(0, 80, false), r(10, 20, true), r(70, 100, true)}, 0, 100, false, nil, 0},
		"build lines need their own proof": {[]CaseEvidenceRange{r(0, 80, false), r(70, 100, true)}, 0, 100, true, []CaseEvidenceRange{r(0, 70, false)}, 0},
		"only the asked part":              {[]CaseEvidenceRange{r(0, 40, false), r(60, 100, false)}, 60, 90, false, nil, 1},
	} {
		if got := CaseEvidenceGaps(tt.ranges, tt.from, tt.through, tt.build); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tt.want)
		}
		if got := caseEvidenceInnerHoles(tt.ranges); got != tt.inner {
			t.Errorf("%s: %d inner holes, want %d", name, got, tt.inner)
		}
	}
}

func TestCaseEvidencePermanentOnlyForRefusedValues(t *testing.T) {
	pg := func(code, constraint string) error {
		return fmt.Errorf("x: %w", &pgconn.PgError{Code: code, ConstraintName: constraint})
	}
	for _, err := range []error{pg("22021", ""), pg("23514", "case_build_action_valid"), pg("23503", "case_evidence_events_server_id_fkey"), ErrCaseEvidenceBatchInvalid} {
		if !CaseEvidencePermanent(err) {
			t.Errorf("%v must not be retried", err)
		}
	}
	for _, err := range []error{nil, errors.New("connection reset"), pg("40P01", ""), pg("57014", ""), pg("53300", ""), pg("42P01", ""), pg("23503", "case_evidence_events_actor_player_id_fkey")} {
		if CaseEvidencePermanent(err) {
			t.Errorf("%v must be retried", err)
		}
	}
}
