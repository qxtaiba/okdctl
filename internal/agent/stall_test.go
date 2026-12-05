package agent

import (
	"testing"
	"time"
)

func TestStalled(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	inProgress := func(stage string) *HostStatus {
		return &HostStatus{Name: "okd-master-0", Status: "installing-in-progress", StatusInfo: stage, Stage: stage}
	}
	cases := []struct {
		name  string
		host  *HostStatus
		since time.Duration
		want  bool
	}{
		{"error after stage timeout", &HostStatus{Status: "error", StatusInfo: "Host failed to install because its installation stage Installing took longer than expected 1h0m0s"}, time.Minute, true},
		{"error for another reason", &HostStatus{Status: "error", StatusInfo: "Host failed to install due to timeout while connecting to host during the installation phase."}, time.Minute, false},
		{"pending user action on reboot", &HostStatus{Status: "installing-pending-user-action", StatusInfo: "Host timed out when pulling the configuration files. Verify in the host console that the host boots from the OpenShift installation disk /dev/sda"}, time.Minute, true},
		{"pending user action for another reason", &HostStatus{Status: "installing-pending-user-action", StatusInfo: "Host is pending user action"}, time.Minute, false},
		{"rebooting within its 40m", inProgress("Rebooting"), 40 * time.Minute, false},
		{"rebooting within the 5m grace", inProgress("Rebooting"), 45 * time.Minute, false},
		{"rebooting past the grace", inProgress("Rebooting"), 45*time.Minute + time.Second, true},
		{"starting installation 30m", inProgress("Starting installation"), 36 * time.Minute, true},
		{"writing image to disk 30m", inProgress("Writing image to disk"), 34 * time.Minute, false},
		{"waiting for control plane 90m", inProgress("Waiting for control plane"), 94 * time.Minute, false},
		{"waiting for control plane past 95m", inProgress("Waiting for control plane"), 96 * time.Minute, true},
		{"waiting for controller 60m", inProgress("Waiting for controller"), 66 * time.Minute, true},
		{"waiting for bootkube 60m", inProgress("Waiting for bootkube"), 64 * time.Minute, false},
		{"installing 60m", inProgress("Installing"), 66 * time.Minute, true},
		{"joined 60m", inProgress("Joined"), 66 * time.Minute, true},
		{"configuring 60m", inProgress("Configuring"), 64 * time.Minute, false},
		{"copying registry data 90m", inProgress("Copying registry data"), 94 * time.Minute, false},
		{"copying registry data past 95m", inProgress("Copying registry data"), 96 * time.Minute, true},
		{"waiting for ignition 24h", inProgress("Waiting for ignition"), 24 * time.Hour, false},
		{"waiting for ignition past 24h5m", inProgress("Waiting for ignition"), 24*time.Hour + 6*time.Minute, true},
		{"unknown stage uses 60m", inProgress("Frobnicating"), 66 * time.Minute, true},
		{"unknown stage within 60m", inProgress("Frobnicating"), 64 * time.Minute, false},
		{"installed host never stalls", &HostStatus{Status: "installed", StatusInfo: "Done", Stage: "Done", Percent: 100}, 48 * time.Hour, false},
		{"known host before install never stalls", &HostStatus{Status: "known", StatusInfo: "Host is ready to be installed"}, 48 * time.Hour, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stalled(tc.host, t0, t0.Add(tc.since)); got != tc.want {
				t.Errorf("stalled(%+v, +%v) = %v, want %v", *tc.host, tc.since, got, tc.want)
			}
		})
	}
}
