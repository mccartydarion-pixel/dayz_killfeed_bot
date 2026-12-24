package app

import (
	"testing"

	"github.com/yourname/dayz-killfeed/internal/permissions"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// mayManageZone must answer exactly as the expression the three zone handlers each carried.
func TestMayManageZoneMatchesTheInlineRule(t *testing.T) {
	levels := []permissions.Level{permissions.LevelNone, permissions.LevelGatekeeper, permissions.LevelModerator, permissions.LevelAdministrator, permissions.LevelOwner}
	types := []string{repository.ZoneTypeSafezone, repository.ZoneTypeUAV, repository.ZoneTypeBaseRadar, "PVP", "RESTRICTED", "EVENT", "CUSTOM", "", "NOT_A_TYPE"}
	for _, level := range levels {
		for _, zoneType := range types {
			denied := !permissions.Allows(level, permissions.CapZoneManage) || (repository.IsUAVOrRadar(zoneType) && !permissions.Allows(level, permissions.CapUAVManage))
			if got := mayManageZone(level, zoneType); got != !denied {
				t.Errorf("level %d, zone type %q: mayManageZone = %v, the inline rule allowed = %v", level, zoneType, got, !denied)
			}
		}
	}
	// Today's table: a moderator manages no zone, an administrator every type.
	if mayManageZone(permissions.LevelModerator, repository.ZoneTypeSafezone) || !mayManageZone(permissions.LevelAdministrator, repository.ZoneTypeUAV) {
		t.Fatal("the zone rule no longer matches the level table")
	}
}
