package discord

import (
	"errors"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/linking"
)

// Phase 2.2, section 5: what a refused Verified-role assignment means. A deleted role, a role
// Champion may not assign and a member who left are different situations with different owner
// actions; a transient failure is none of them.
func TestP22RefusedVerifiedRoleIsNamedForWhatItIs(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error // nil = a plain, per-link retryable failure
	}{
		{"role deleted", restErr(404, 10011, ""), linking.ErrRoleMissing},
		{"missing Manage Roles or role above the bot", restErr(403, 50013, ""), linking.ErrRoleNotAssignable},
		{"missing access", restErr(403, 50001, ""), linking.ErrRoleNotAssignable},
		{"member left", restErr(404, 10007, ""), linking.ErrMemberNotInGuild},
		{"Discord 503", restErr(503, 0, ""), nil},
		{"rate limited", restErr(429, 0, ""), nil},
		{"network", errors.New("dial tcp: timeout"), nil},
	}
	sentinels := []error{linking.ErrRoleMissing, linking.ErrRoleNotAssignable, linking.ErrMemberNotInGuild, linking.ErrRoleNotConfigured}
	for _, tc := range cases {
		got := verifiedRoleError(tc.err)
		for _, s := range sentinels {
			if errors.Is(got, s) != (tc.want == s) {
				t.Errorf("%s: errors.Is(%v) = %v", tc.name, s, errors.Is(got, s))
			}
		}
	}
}
