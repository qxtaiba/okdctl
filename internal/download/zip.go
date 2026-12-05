package download

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ExtractZip extracts archivePath into destDir through an os.Root so an entry
// cannot escape it; symlinks and other non-regular entries are skipped.
func ExtractZip(ctx context.Context, archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return fmt.Errorf("open archive %s: %w", archivePath, err)
	}
	defer func() { _ = zr.Close() }()

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create destination directory: %w", err)
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return fmt.Errorf("open destination root %s: %w", destDir, err)
	}
	defer func() { _ = root.Close() }()

	for _, f := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := processZipEntry(ctx, root, f); err != nil {
			return err
		}
	}
	return nil
}

func processZipEntry(ctx context.Context, root *os.Root, f *zip.File) error {
	clean, err := entryPath(f.Name)
	if err != nil {
		return err
	}
	mode := f.Mode()
	switch {
	case mode.IsDir():
		if err := root.MkdirAll(clean, mode.Perm()&0o755); err != nil {
			return fmt.Errorf("create directory %s: %w", f.Name, err)
		}
		return nil
	case !mode.IsRegular():
		return nil
	}

	if parent := filepath.Dir(clean); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create parent directory for %s: %w", f.Name, err)
		}
	}
	src, err := f.Open()
	if err != nil {
		return fmt.Errorf("open entry %s: %w", f.Name, err)
	}
	defer func() { _ = src.Close() }()

	out, err := root.OpenFile(clean, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()&0o755)
	if err != nil {
		return fmt.Errorf("create file %s: %w", f.Name, err)
	}
	if _, err := io.Copy(out, &ctxReader{ctx: ctx, r: src}); err != nil {
		_ = out.Close()
		return fmt.Errorf("write file %s: %w", f.Name, err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close extracted file %s: %w", f.Name, err)
	}
	return nil
}
