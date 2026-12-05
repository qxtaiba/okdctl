package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qxtaiba/okdctl/internal/workspace"
)

const fakeWatcherToken = "fake-watcher-token-for-tests-only"

func writeRendezvousWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := workspace.ClusterDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rendezvousIP"), []byte("192.168.227.101\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := `{"*gencrypto.AuthConfig":{"AgentAuthToken":"other","UserAuthToken":"other","WatcherAuthToken":"` + fakeWatcherToken + `"},"*password.KubeadminPassword":{"Password":"x"}}`
	if err := os.WriteFile(workspace.StateFilePath(root), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func serveRendezvous(t *testing.T, status int, body []byte) (r *Rendezvous, gotHeader *atomic.Pointer[string]) {
	t.Helper()
	gotHeader = new(atomic.Pointer[string])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h := req.Header.Get("Watcher-Authorization")
		gotHeader.Store(&h)
		if req.URL.Path != "/clusters" {
			t.Errorf("path = %q, want /clusters", req.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	r, err := OpenRendezvous(writeRendezvousWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	r.BaseURL = srv.URL
	return r, gotHeader
}

func TestOpenRendezvous_BaseURLFromIPFile(t *testing.T) {
	r, err := OpenRendezvous(writeRendezvousWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := "http://192.168.227.101:8090/api/assisted-install/v2"; r.BaseURL != want {
		t.Errorf("BaseURL = %q, want %q", r.BaseURL, want)
	}
	if r.HTTP == nil || r.HTTP.Timeout != rendezvousTimeout {
		t.Errorf("HTTP = %+v, want timeout %v", r.HTTP, rendezvousTimeout)
	}
}

func TestRendezvous_FormattingCarriesNoToken(t *testing.T) {
	r, err := OpenRendezvous(writeRendezvousWorkspace(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"%+v":       fmt.Sprintf("%+v", r),
		"%#v":       fmt.Sprintf("%#v", r),
		"%+v value": fmt.Sprintf("%+v", *r),
		"Redacted":  fmt.Sprint(r.Redacted()),
	} {
		if strings.Contains(s, fakeWatcherToken) {
			t.Errorf("%s leaks the token: %s", name, s)
		}
		if !strings.Contains(s, r.BaseURL) {
			t.Errorf("%s = %q, want it to carry the BaseURL", name, s)
		}
	}
}

func TestOpenRendezvous_MissingIPFileNamesPath(t *testing.T) {
	root := writeRendezvousWorkspace(t)
	ipPath := filepath.Join(workspace.ClusterDir(root), "rendezvousIP")
	if err := os.Remove(ipPath); err != nil {
		t.Fatal(err)
	}
	_, err := OpenRendezvous(root)
	if err == nil || !strings.Contains(err.Error(), ipPath) {
		t.Fatalf("err = %v, want one naming %s", err, ipPath)
	}
}

func TestOpenRendezvous_StateWithoutWatcherToken(t *testing.T) {
	root := writeRendezvousWorkspace(t)
	if err := os.WriteFile(workspace.StateFilePath(root), []byte(`{"*gencrypto.AuthConfig":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRendezvous(root); err == nil {
		t.Fatal("want error for empty WatcherAuthToken")
	}
}

func TestRendezvous_ClusterMapsFixture(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "rendezvous", "cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, gotHeader := serveRendezvous(t, http.StatusOK, body)
	got, err := r.Cluster(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h := gotHeader.Load(); h == nil || *h != fakeWatcherToken {
		t.Errorf("Watcher-Authorization = %v, want the state file token", h)
	}
	want := ClusterStatus{
		ID:         "4f2c6d1e-9a0b-4c3d-8e7f-0123456789ab",
		Status:     "installing",
		StatusInfo: "Installation in progress",
		Hosts: []HostStatus{
			{Name: "okd-master-0", Status: "installing-in-progress", StatusInfo: "Writing image to disk", Stage: "Writing image to disk", Percent: 42, Bootstrap: true, MACs: []string{"bc:24:11:aa:00:01"}},
			{Name: "okd-master-1", Status: "installing-in-progress", StatusInfo: "Rebooting", Stage: "Rebooting", Percent: 70, MACs: []string{"bc:24:11:aa:00:02", "bc:24:11:aa:00:12"}},
			{Name: "okd-worker-0", Status: "known", StatusInfo: "Host is ready to be installed"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Cluster() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestRendezvous_ErrorsCarryNoToken(t *testing.T) {
	r, _ := serveRendezvous(t, http.StatusUnauthorized, []byte(`{"code":"401","reason":"token `+fakeWatcherToken+` rejected"}`))
	_, err := r.Cluster(context.Background())
	if err == nil {
		t.Fatal("want error on 401")
	}
	if strings.Contains(err.Error(), fakeWatcherToken) {
		t.Errorf("error leaks the token: %v", err)
	}
	if want := "rendezvous: GET /clusters: status 401"; err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestRendezvous_ClusterCountMustBeOne(t *testing.T) {
	for name, body := range map[string]string{"zero": `[]`, "two": `[{"id":"a"},{"id":"b"}]`} {
		t.Run(name, func(t *testing.T) {
			r, _ := serveRendezvous(t, http.StatusOK, []byte(body))
			if _, err := r.Cluster(context.Background()); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
