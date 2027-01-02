package auth

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// openAuditFile is a seam to rotate or delete files while they are copied.
var openAuditFile = os.Open

// CopyAuditLog copies the audit files of dataDir into the existing directory
// dst. It is safe while the gateway logs, rotates and deletes expired files.
func CopyAuditLog(dataDir, dst string) error {
	// The active file is opened before the rotated ones are listed: if it is
	// rotated meanwhile, it is recognised in the list and not copied twice.
	active, err := copyAuditFile(filepath.Join(dataDir, activeAuditFile), dst, nil)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("audit: copy: %w", err)
	}
	rotated, err := (&AuditLogger{dir: dataDir}).rotatedFiles()
	if err != nil {
		return err
	}
	for _, path := range rotated {
		if _, err := copyAuditFile(path, dst, active); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("audit: copy: %w", err)
		}
	}
	return nil
}

// copyAuditFile copies path into dir unless it is the file skip describes, and
// returns what it opened. The copy keeps the modification time, which decides
// the retention of the file.
func copyAuditFile(path, dir string, skip os.FileInfo) (os.FileInfo, error) {
	src, err := openAuditFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	opened, err := src.Stat()
	if err != nil || (skip != nil && os.SameFile(opened, skip)) {
		return opened, err
	}
	target := filepath.Join(dir, filepath.Base(path))
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(out, src)
	if err := errors.Join(err, out.Close()); err != nil {
		return nil, err
	}
	// Read after the copy, so it is not older than the last event copied.
	info, err := src.Stat()
	if err != nil {
		return nil, err
	}
	return opened, os.Chtimes(target, info.ModTime(), info.ModTime())
}
