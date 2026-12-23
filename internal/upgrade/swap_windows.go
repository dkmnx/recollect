//go:build windows

package upgrade

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dkmnx/recollect/internal/fsatomic"
)

// swap moves the running image to a unique backup, installs the new binary,
// and restores the backup if the install fails. Windows permits renaming the
// running image even though it blocks overwriting it.
func swap(executable, newBinary string) error {
	sweepBackups(executable)
	backup := uniqueBackupPath(executable)
	if err := fsatomic.Replace(executable, backup); err != nil {
		return fmt.Errorf("cannot move the running binary aside: %w", err)
	}
	if err := fsatomic.Replace(newBinary, executable); err != nil {
		if restoreErr := fsatomic.Replace(backup, executable); restoreErr != nil {
			return fmt.Errorf("cannot install the new binary (%v) and cannot restore the backup at %s: %v", err, backup, restoreErr)
		}
		return fmt.Errorf("cannot install the new binary: %w", err)
	}
	_ = os.Remove(backup)
	return nil
}

func uniqueBackupPath(executable string) string {
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		nonce = []byte{0, 0, 0, 0}
	}
	return fmt.Sprintf("%s.%d.%s.old", executable, os.Getpid(), hex.EncodeToString(nonce))
}

func sweepStaleBackups(executable string) {
	sweepBackups(executable)
}

// sweepBackups removes backups left by earlier sessions. A backup still held
// by a running image cannot be deleted, so every failure is ignored.
func sweepBackups(executable string) {
	dir := filepath.Dir(executable)
	prefix := filepath.Base(executable) + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".old") {
			continue
		}
		middle := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".old")
		if _, err := strconv.ParseUint(strings.SplitN(middle, ".", 2)[0], 10, 64); err != nil {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
}
