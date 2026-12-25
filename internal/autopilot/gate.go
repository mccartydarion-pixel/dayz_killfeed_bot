package autopilot

// The gate is the single place that decides whether an effect may be dispatched. It is asked
// twice for every effect: when the work is found, and again immediately before the send. Every
// input it does not positively know is a denial.

// Tri is a fact that may be unknown. The zero value is Unknown, so a field nobody filled in
// can never read as "yes".
type Tri int

const (
	Unknown Tri = iota
	Yes
	No
)

// TriOf turns a known boolean into a Tri.
func TriOf(b bool) Tri {
	if b {
		return Yes
	}
	return No
}

// Denial codes. They are stable: the website and the activity log show them.
const (
	DenyGlobalStop      = "GLOBAL_STOP"
	DenyStopUnknown     = "GLOBAL_STOP_UNKNOWN"
	DenyFlagOff         = "FEATURE_OFF"
	DenyModeUnknown     = "MODE_UNKNOWN"
	DenyModeOff         = "MODE_OFF"
	DenyObserve         = "OBSERVE_ONLY"
	DenyPaused          = "PAUSED"
	DenyUnknownAction   = "ACTION_UNKNOWN"
	DenyAdvisory        = "ADVISORY_ONLY"
	DenyActionOff       = "ACTION_OFF"
	DenyNeedsApproval   = "NEEDS_APPROVAL"
	DenyPolicyChanged   = "POLICY_CHANGED"
	DenyNotOperational  = "INSTALLATION_NOT_READY"
	DenyServicePaused   = "SERVICE_PAUSED"
	DenyNoServer        = "NO_SERVER"
	DenyPrivacyUnknown  = "PRIVACY_UNKNOWN"
	DenyNotPrivate      = "DESTINATION_NOT_PRIVATE"
	DenyNoDestination   = "NO_DESTINATION"
	DenyMaintenance     = "MAINTENANCE"
	DenyMaintenanceUnkn = "MAINTENANCE_UNKNOWN"
	// The codes below are only given after the claim, when what was read again no longer
	// matches what the effect was planned and authorized on.
	DenyInstallationChanged = "INSTALLATION_CHANGED"
	DenyApprovalUnknown     = "APPROVAL_UNKNOWN"
	DenyApprovalWithdrawn   = "APPROVAL_WITHDRAWN"
	DenyApproverNotAllowed  = "APPROVER_NOT_ALLOWED"
	DenyApproverUnknown     = "APPROVER_UNKNOWN"
	DenyDestinationChanged  = "DESTINATION_CHANGED"
)

// GateInput is everything the gate needs, gathered fresh by the caller.
type GateInput struct {
	// GlobalStop is the platform-wide emergency stop. Unknown (it could not be read) denies.
	GlobalStop Tri
	// FlagEnabled is the installation's autopilot feature flag.
	FlagEnabled bool
	// ModeText is the stored mode exactly as read; an unknown word denies.
	ModeText string
	Paused   bool

	Action Action
	// Enabled and Unattended are the owner's switches for this action (Policy.ActionEnabled).
	Enabled    bool
	Unattended bool
	// Approved is true only when a valid, unconsumed approval for exactly this effect is being
	// used. PolicyCurrent is false when the policy changed since the work was planned.
	Approved      bool
	PolicyCurrent bool

	// Operational: the installation is READY or DEGRADED. ServerLinked: it has a DayZ server.
	Operational  bool
	ServerLinked bool
	// ServicePaused: the organization's service is paused for billing, or that could not be
	// read. The caller passes true for unknown.
	ServicePaused bool

	// DestinationSet and DestinationPrivate describe where a private action would post.
	DestinationSet     bool
	DestinationPrivate Tri
	// Maintenance matters for public actions only.
	Maintenance Tri
}

// Decision is the gate's answer.
type Decision struct {
	Allow  bool   `json:"allow"`
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func deny(code, reason string) Decision { return Decision{Code: code, Reason: reason} }

// Authorize decides whether the effect may be dispatched now.
func Authorize(in GateInput) Decision {
	switch in.GlobalStop {
	case Yes:
		return deny(DenyGlobalStop, "CHAMPIONS stopped Autopilot for every server.")
	case Unknown:
		return deny(DenyStopUnknown, "The emergency stop could not be read, so nothing runs.")
	}
	if !in.FlagEnabled {
		return deny(DenyFlagOff, "Autopilot is not available for this server.")
	}
	mode, ok := ParseMode(in.ModeText)
	if !ok {
		return deny(DenyModeUnknown, "The saved mode is not one Autopilot knows, so nothing runs.")
	}
	switch mode {
	case ModeOff:
		return deny(DenyModeOff, "Autopilot is off.")
	case ModeObserve:
		return deny(DenyObserve, "Observe only watches and explains.")
	}
	if in.Paused {
		return deny(DenyPaused, "Autopilot is paused.")
	}
	info, ok := Info(in.Action)
	if !ok {
		return deny(DenyUnknownAction, "This is not something Autopilot does.")
	}
	if info.Risk != RiskLow {
		return deny(DenyAdvisory, "Staff do this by hand; Autopilot only prepares the checks.")
	}
	if !in.Enabled {
		return deny(DenyActionOff, "This action is switched off.")
	}
	if !in.PolicyCurrent {
		return deny(DenyPolicyChanged, "The settings changed after this was planned.")
	}
	if !in.Approved && !(mode == ModeAutopilot && in.Unattended) {
		return deny(DenyNeedsApproval, "This needs an approval.")
	}
	if !in.Operational {
		return deny(DenyNotOperational, "This installation is not active.")
	}
	if in.ServicePaused {
		return deny(DenyServicePaused, "Service for this server is paused for billing.")
	}
	if !in.ServerLinked {
		return deny(DenyNoServer, "No DayZ server is linked.")
	}
	switch info.Visibility {
	case VisibilityPrivate:
		if !in.DestinationSet {
			return deny(DenyNoDestination, "No private channel is chosen.")
		}
		switch in.DestinationPrivate {
		case Unknown:
			return deny(DenyPrivacyUnknown, "The channel's visibility could not be confirmed, so nothing was sent.")
		case No:
			return deny(DenyNotPrivate, "The chosen channel is visible to members, so nothing was sent.")
		}
	case VisibilityPublic:
		switch in.Maintenance {
		case Unknown:
			return deny(DenyMaintenanceUnkn, "Maintenance mode could not be read.")
		case Yes:
			return deny(DenyMaintenance, "The server is in maintenance mode.")
		}
	}
	return Decision{Allow: true}
}

// ModeChange checks a requested mode change. Leaving OFF or OBSERVE for a mode that can act
// needs the exact confirmation word, so a stray click cannot enable anything.
func ModeChange(current Mode, requested string, confirm string, flagEnabled bool, globalStop Tri) (Mode, Decision) {
	next, ok := ParseMode(requested)
	if !ok {
		return current, deny(DenyModeUnknown, "Choose Off, Observe, Assisted or Autopilot.")
	}
	if next == ModeOff {
		return next, Decision{Allow: true} // switching off is always allowed
	}
	if !flagEnabled {
		return current, deny(DenyFlagOff, "Autopilot is not available for this server.")
	}
	switch globalStop {
	case Yes:
		return current, deny(DenyGlobalStop, "CHAMPIONS stopped Autopilot for every server.")
	case Unknown:
		return current, deny(DenyStopUnknown, "The emergency stop could not be read.")
	}
	if (next == ModeAssisted || next == ModeAutopilot) && confirm != string(next) {
		return current, deny("CONFIRM_REQUIRED", "Type "+string(next)+" to confirm.")
	}
	return next, Decision{Allow: true}
}
