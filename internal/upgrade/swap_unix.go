//go:build !windows

package upgrade

import (
	"errors"
	"os"

	"github.com/dkmnx/recollect/internal/fsatomic"
)

// swap preserves the installed mode and renames the new binary over the
// running executable. The running process keeps its old inode.
func swap(executable, newBinary string) error {
	mode := os.FileMode(0o755)
	if info, err := os.Stat(executable); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Chmod(newBinary, mode); err != nil {
		return err
	}
	return fsatomic.Replace(newBinary, executable)
}

// sweepStaleBackups is a no-op on systems that replace the executable in one
// rename.
func sweepStaleBackups(string) {}
