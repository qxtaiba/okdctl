package agent

import (
	"strings"
	"time"
)

// stallGrace is added to every stage timeout so okdctl acts after
// assisted-service has had its chance to flag the host.
const stallGrace = 5 * time.Minute

const defaultStageTimeout = 60 * time.Minute

// stageTimeouts mirrors assisted-service's HOST_STAGE_*_TIMEOUT defaults, with
// the 90m the ABI ISO sets for the control plane wait.
var stageTimeouts = map[string]time.Duration{
	"Starting installation":     30 * time.Minute,
	"Waiting for control plane": 90 * time.Minute,
	"Waiting for controller":    60 * time.Minute,
	"Waiting for bootkube":      60 * time.Minute,
	"Installing":                60 * time.Minute,
	"Joined":                    60 * time.Minute,
	"Writing image to disk":     30 * time.Minute,
	"Copying registry data":     90 * time.Minute,
	"Rebooting":                 40 * time.Minute,
	"Configuring":               60 * time.Minute,
	"Waiting for ignition":      24 * time.Hour,
}

func stageTimeout(stage string) time.Duration {
	if d, ok := stageTimeouts[stage]; ok {
		return d
	}
	return defaultStageTimeout
}

// stalled reports whether h needs a reset: assisted-service flagged its stage
// as overrun, it waits on the console to boot from disk, or an in-progress
// install has sat in its stage longer than the table entry plus stallGrace.
func stalled(h *HostStatus, stageSince, now time.Time) bool {
	switch h.Status {
	case "error":
		return strings.Contains(h.StatusInfo, "took longer than expected")
	case "installing-pending-user-action":
		return strings.Contains(h.StatusInfo, "boots from the OpenShift installation disk")
	case "installing-in-progress":
		return now.Sub(stageSince) > stageTimeout(h.Stage)+stallGrace
	}
	return false
}
