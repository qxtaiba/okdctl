package model

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qxtaiba/okdctl/internal/marker"
)

func TestNewInfraID(t *testing.T) {
	re := regexp.MustCompile(`^lab-[0-9a-f]{6}$`)
	a, b := NewInfraID("lab"), NewInfraID("lab")
	if !re.MatchString(a) || !re.MatchString(b) {
		t.Fatalf("NewInfraID = %q, %q; want %s", a, b, re)
	}
	if a == b {
		t.Errorf("NewInfraID repeated %q", a)
	}
}

func TestRecordRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	want := &Record{
		InfraID: "lab-a1b2c3", Cluster: "lab", Domain: "example.com",
		Created: time.Now().UTC().Truncate(time.Second), Release: "4.20.0",
		InputsHash: strings.Repeat("ab", 32),
		Nodes:      []string{"lab-master0", "lab-master1", "lab-master2", "lab-worker0"},
	}
	if err := SaveRecord(path, want); err != nil {
		t.Fatalf("SaveRecord: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perm = %o; want 600", perm)
	}
	got, err := LoadRecord(path)
	if err != nil {
		t.Fatalf("LoadRecord: %v", err)
	}
	if got.InfraID != want.InfraID || got.Cluster != want.Cluster || got.Domain != want.Domain ||
		got.Release != want.Release || got.InputsHash != want.InputsHash || !got.Created.Equal(want.Created) ||
		!slices.Equal(got.Nodes, want.Nodes) {
		t.Errorf("LoadRecord = %+v; want %+v", got, want)
	}
}

func TestLoadRecord_Errors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seed    string
		wantIs  error
		notIs   []error
		wantMsg string
		notMsg  string
	}{
		{name: "missing file", wantIs: os.ErrNotExist},
		{
			name:    "empty infra id",
			seed:    `{"schema_version":"2","cluster_name":"lab","infra_id":"","cluster":"lab"}`,
			wantIs:  ErrInfraID,
			wantMsg: `infra_id ""`,
		},
		{
			name:   "infra id of another cluster",
			seed:   `{"schema_version":"2","cluster_name":"lab","infra_id":"other-a1b2c3","cluster":"lab"}`,
			wantIs: ErrInfraID,
		},
		{
			name:   "infra id with uppercase hex",
			seed:   `{"schema_version":"2","cluster_name":"lab","infra_id":"lab-A1B2C3","cluster":"lab"}`,
			wantIs: ErrInfraID,
		},
		{
			name:    "cluster name mismatch",
			seed:    `{"schema_version":"2","cluster_name":"other","infra_id":"lab-a1b2c3","cluster":"lab"}`,
			wantIs:  ErrRecordMismatch,
			wantMsg: `(envelope "other", record "lab")`,
		},
		{
			name:    "empty cluster name",
			seed:    `{"schema_version":"2","infra_id":"lab-a1b2c3","cluster":"lab"}`,
			notIs:   []error{os.ErrNotExist, ErrRecordMismatch},
			wantMsg: "record has no cluster name",
			notMsg:  "different cluster",
		},
		{
			name:   "unknown schema version",
			seed:   `{"schema_version":"99","cluster_name":"lab","infra_id":"lab-a1b2c3","cluster":"lab"}`,
			wantIs: marker.ErrSchemaVersion,
			notIs:  []error{os.ErrNotExist, ErrRecordMismatch},
		},
		{
			name:    "corrupt json",
			seed:    `{broken`,
			notIs:   []error{os.ErrNotExist, ErrRecordMismatch},
			wantMsg: "parse cluster record marker",
			notMsg:  "load cluster record",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "record.json")
			if tc.seed != "" {
				if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}
			_, err := LoadRecord(path)
			if err == nil {
				t.Fatal("LoadRecord accepted the record")
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("err = %v; want errors.Is %v", err, tc.wantIs)
			}
			for _, not := range tc.notIs {
				if errors.Is(err, not) {
					t.Errorf("err = %v; must not be %v", err, not)
				}
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("err = %q; want it to contain %q", err, tc.wantMsg)
			}
			if tc.notMsg != "" && strings.Contains(err.Error(), tc.notMsg) {
				t.Errorf("err = %q; must not contain %q", err, tc.notMsg)
			}
		})
	}
}

func TestLoadRecord_RefusesVersion1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	seed := `{"schema_version":"1","cluster_name":"lab","infra_id":"lab-a1b2c3","cluster":"lab","nodes":["lab-master0"]}`
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := LoadRecord(path); !errors.Is(err, marker.ErrSchemaVersion) {
		t.Errorf("LoadRecord = %v; want marker.ErrSchemaVersion", err)
	}
}

func TestSaveRecord_RefusesBadInfraID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	for _, rec := range []Record{
		{InfraID: "", Cluster: "lab"},
		{InfraID: "lab", Cluster: "lab"},
		{InfraID: "lab-abc", Cluster: "lab"},
		{InfraID: "other-a1b2c3", Cluster: "lab"},
		{InfraID: "-a1b2c3", Cluster: ""},
	} {
		err := SaveRecord(path, &rec)
		if !errors.Is(err, ErrInfraID) {
			t.Errorf("SaveRecord(%+v) = %v; want ErrInfraID", rec, err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("SaveRecord(%+v) wrote the file", rec)
		}
	}
}
