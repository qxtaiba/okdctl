package download

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func buildZip(t *testing.T, name string, data []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractZip_HappyPath(t *testing.T) {
	archive := buildZip(t, "dir/nmstatectl", []byte("#!/bin/sh\n"))
	dest := realTempDir(t)
	if err := ExtractZip(context.Background(), archive, dest); err != nil {
		t.Fatalf("extract: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(dest, "dir", "nmstatectl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "#!/bin/sh\n" {
		t.Errorf("body = %q", body)
	}
}

func TestExtractZip_EscapeRejected(t *testing.T) {
	for _, name := range []string{"../x", "/x"} {
		t.Run(name, func(t *testing.T) {
			archive := buildZip(t, name, []byte("bad"))
			dest := realTempDir(t)
			if err := ExtractZip(context.Background(), archive, dest); err == nil {
				t.Fatal("expected rejection")
			}
			for _, p := range []string{filepath.Join(filepath.Dir(dest), "x"), "/x", filepath.Join(dest, "x")} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("entry %q materialized at %s (stat err %v)", name, p, err)
				}
			}
		})
	}
}
