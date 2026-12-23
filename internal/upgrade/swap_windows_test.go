//go:build windows

package upgrade

// audit: behavior - the Windows swap renames a running image, rolls back on failure, and replaces backups per attempt.
// audit: regression - a fixed backup name or a non-retrying move would block a second upgrade or lose the old binary.
// audit: coverage gap - Windows backup sweeping and the running-image rename cannot run on other platforms.
// audit: seam - a copied test binary runs the swap helper as a subprocess against real files.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

const (
	swapHelperEnv = "RECOLLECT_UPGRADE_SWAP_HELPER"
	swapExeEnv    = "RECOLLECT_UPGRADE_SWAP_EXE"
	swapNewEnv    = "RECOLLECT_UPGRADE_SWAP_NEW"
)

func TestWindowsSwapHelperProcess(t *testing.T) {
	if os.Getenv(swapHelperEnv) != "1" {
		t.Skip("helper process")
	}
	if err := swap(os.Getenv(swapExeEnv), os.Getenv(swapNewEnv)); err != nil {
		t.Fatalf("helper swap: %v", err)
	}
}

func TestSwapRollbackRestoresOldBinary(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "recollect.exe")
	if err := os.WriteFile(executable, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := swap(executable, filepath.Join(dir, "missing.exe"))
	if err == nil {
		t.Fatal("swap accepted a missing source")
	}
	raw, readErr := os.ReadFile(executable)
	if readErr != nil || string(raw) != "old" {
		t.Fatalf("rollback did not restore the old binary: %q, %v", raw, readErr)
	}
}

func TestSwapSweepsOnlyNumberedBackups(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "recollect.exe")
	newBinary := filepath.Join(dir, "new.exe")
	if err := os.WriteFile(executable, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newBinary, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	unrelated := executable + ".notes.old"
	stale := executable + ".4242.deadbeef.old"
	for _, path := range []string{unrelated, stale} {
		if err := os.WriteFile(path, []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := swap(executable, newBinary); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("sweep removed an unrelated .old file: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("sweep kept a stale numbered backup: %v", err)
	}
}

func TestRunNoOpSweepsBackups(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	stale := executable + ".4242.deadbeef.old"
	if err := os.WriteFile(stale, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.5.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != UpToDate {
		t.Fatalf("outcome = %v", result.Outcome)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("no-op kept a stale backup: %v", err)
	}
}

func TestSwapRunningImageAndSecondAttempt(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	executable := filepath.Join(dir, "recollect-test.exe")
	first := filepath.Join(dir, "first.exe")
	second := filepath.Join(dir, "second.exe")
	copyExecutable(t, self, executable)
	copyExecutable(t, self, first)
	copyExecutable(t, self, second)

	runSwapHelper(t, executable, first)
	assertSameContents(t, executable, self)
	firstBackups := backupsOf(t, executable)
	if len(firstBackups) != 1 {
		t.Fatalf("first swap left %d backups: %v", len(firstBackups), firstBackups)
	}
	if !strings.HasSuffix(firstBackups[0], ".old") {
		t.Fatalf("backup name = %q", firstBackups[0])
	}

	runSwapHelper(t, executable, second)
	assertSameContents(t, executable, self)
	secondBackups := backupsOf(t, executable)
	if len(secondBackups) != 1 {
		t.Fatalf("second swap was blocked or left stale backups: %v", secondBackups)
	}
	if secondBackups[0] == firstBackups[0] {
		t.Fatalf("backup name reused across attempts: %q", secondBackups[0])
	}
}

func TestRunFailedSwapKeepsOldBinary(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	release := holdWithoutSharing(t, executable)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	_, err := Run(opts)
	release()
	if err == nil {
		t.Fatal("swap over an exclusively held binary succeeded")
	}
	raw, readErr := os.ReadFile(executable)
	if readErr != nil || string(raw) != "old binary" {
		t.Fatalf("binary changed after a failed swap: %q, %v", raw, readErr)
	}
}

func holdWithoutSharing(t *testing.T, path string) func() {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = windows.CloseHandle(handle) }
}

func runSwapHelper(t *testing.T, executable, newBinary string) {
	t.Helper()
	command := exec.Command(executable, "-test.run=^TestWindowsSwapHelperProcess$")
	command.Env = append(os.Environ(),
		swapHelperEnv+"=1",
		swapExeEnv+"="+executable,
		swapNewEnv+"="+newBinary,
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("swap helper: %v\n%s", err, output)
	}
}

func copyExecutable(t *testing.T, source, target string) {
	t.Helper()
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, raw, 0o755); err != nil {
		t.Fatal(err)
	}
}

func assertSameContents(t *testing.T, left, right string) {
	t.Helper()
	leftRaw, err := os.ReadFile(left)
	if err != nil {
		t.Fatal(err)
	}
	rightRaw, err := os.ReadFile(right)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(leftRaw, rightRaw) {
		t.Fatalf("%s does not hold the swapped binary", left)
	}
}

func backupsOf(t *testing.T, executable string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(executable))
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Base(executable) + "."
	var backups []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".old") {
			backups = append(backups, name)
		}
	}
	return backups
}
