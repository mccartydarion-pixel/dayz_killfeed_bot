package app

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/yourname/dayz-killfeed/internal/adminrepo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

// TestInstallationHealthLabels pins, label by label, the health the customer portal
// (installationHealth) and the admin API (adminrepo.HealthForStatus) derive from an installation
// status (L04). The labels are part of both API contracts and must not change by a byte.
func TestInstallationHealthLabels(t *testing.T) {
	cases := []struct{ status, want string }{
		{repository.InstallationNotStarted, "SETTING_UP"},
		{repository.InstallationDiscordConnected, "SETTING_UP"},
		{repository.InstallationNitradoConnected, "SETTING_UP"},
		{repository.InstallationConfiguring, "SETTING_UP"},
		{repository.InstallationReady, "HEALTHY"},
		{repository.InstallationDegraded, "DEGRADED"},
		{repository.InstallationDisconnected, "OFFLINE"},
		{repository.InstallationSuspended, "OFFLINE"},
		// Anything that is not a known status reads as still setting up; matching is exact.
		{"", "SETTING_UP"},
		{"ready", "SETTING_UP"},
		{" READY", "SETTING_UP"},
		{"HEALTHY", "SETTING_UP"},
		{"ARCHIVED", "SETTING_UP"},
	}
	covered := map[string]bool{}
	labels := map[string]bool{}
	for _, tc := range cases {
		covered[tc.status] = true
		labels[tc.want] = true
		portal, admin := installationHealth(tc.status), adminrepo.HealthForStatus(tc.status)
		t.Logf("status %-20q portal=%s admin=%s", tc.status, portal, admin)
		if portal != tc.want || admin != tc.want {
			t.Errorf("status %q: portal=%q admin=%q, want %q", tc.status, portal, admin, tc.want)
		}
	}
	// A new installation status must be given its label here.
	for _, s := range adminrepo.InstallationStatuses {
		if !covered[s] {
			t.Errorf("installation status %q has no pinned health label", s)
		}
	}
	// The labels are exactly the admin API's health filter values.
	var got []string
	for l := range labels {
		got = append(got, l)
	}
	want := append([]string(nil), adminrepo.HealthValues...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") || strings.Join(got, ",") != "DEGRADED,HEALTHY,OFFLINE,SETTING_UP" {
		t.Errorf("health labels = %v, admin filter values = %v", got, want)
	}
	// The portal sends the label as the "health" field of an installation.
	body, err := json.Marshal(InstallationSummary{Status: repository.InstallationReady, Health: installationHealth(repository.InstallationReady)})
	if err != nil || !strings.Contains(string(body), `"status":"READY"`) || !strings.Contains(string(body), `"health":"HEALTHY"`) {
		t.Errorf("portal installation JSON = %s err=%v", body, err)
	}
}
