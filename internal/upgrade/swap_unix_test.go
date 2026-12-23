//go:build !windows

package upgrade

// audit: behavior - the Unix swap preserves the installed mode and replaces the binary atomically.
// audit: regression - a swap that ignored the mode or replaced a failed source would leave an unusable install.
// audit: coverage gap - the Windows backup and rollback path is covered by the windows-tagged test instead.
// audit: seam - real files in a temporary directory with the platform swap helper.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSwapPreservesModeAndReplacesContents(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "recollect")
	newBinary := filepath.Join(dir, "recollect.new")
	if err := os.WriteFile(executable, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newBinary, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := swap(executable, newBinary); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "new" {
		t.Fatalf("contents = %q, %v", raw, err)
	}
	info, err := os.Stat(executable)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %v, want 0700", info.Mode().Perm())
	}
}

func TestSwapFailedSourceKeepsOldBinary(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "recollect")
	if err := os.WriteFile(executable, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := swap(executable, filepath.Join(dir, "missing")); err == nil {
		t.Fatal("swap accepted a missing source")
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "old" {
		t.Fatalf("contents = %q, %v", raw, err)
	}
}

func TestRunFailedSwapKeepsOldBinary(t *testing.T) {
	dir := t.TempDir()
	_, binary, err := AssetName("v0.0.0", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(dir, binary)
	if err := os.Mkdir(executable, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	if _, err := Run(opts); err == nil {
		t.Fatal("swap onto a directory succeeded")
	}
	info, statErr := os.Stat(executable)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("old install path changed: %v, %v", info, statErr)
	}
}

func TestRunReadOnlyInstallFailsBeforeDownload(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "cannot write to the install directory") {
		t.Fatalf("error = %v", err)
	}
	if fixture.requests() != 0 {
		t.Fatalf("read-only install contacted the host %d times", fixture.requests())
	}
}
