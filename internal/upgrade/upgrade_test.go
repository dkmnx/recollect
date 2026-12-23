package upgrade

// audit: behavior - complete upgrade and check flows against a served release and a temporary install path.
// audit: regression - a partial flow could replace a binary before verification or contact the network for a no-op.
// audit: coverage gap - no existing code upgraded, checked, or ordered the release steps.
// audit: seam - Run crosses HTTP through httptest and the filesystem through a temporary install directory.

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dkmnx/recollect/internal/oslock"
)

type releaseFixture struct {
	server    *httptest.Server
	tag       string
	latestTag string
	asset     string
	payload   []byte
	checksums []byte
	archive   []byte
	tamper    bool

	apiHits      atomic.Int32
	checksumHits atomic.Int32
	archiveHits  atomic.Int32
}

func newReleaseFixture(t *testing.T, goos, goarch, tag, latestTag string, payload []byte, tamper bool) *releaseFixture {
	t.Helper()
	asset, binary, err := AssetName(tag, goos, goarch)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &releaseFixture{
		tag:       tag,
		latestTag: latestTag,
		asset:     asset,
		payload:   payload,
		archive:   buildReleaseArchive(t, goos, binary, payload),
		tamper:    tamper,
	}
	digest := sha256.Sum256(fixture.archive)
	if tamper {
		digest = sha256.Sum256([]byte("different"))
	}
	fixture.checksums = []byte(fmt.Sprintf("%x  %s\n", digest, asset))
	fixture.server = httptest.NewServer(fixture.handler())
	t.Cleanup(fixture.server.Close)
	return fixture
}

func (f *releaseFixture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest" {
			f.apiHits.Add(1)
			fmt.Fprintf(w, `{"tag_name":%q}`, f.latestTag)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/download/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 || parts[0] != f.tag {
			http.NotFound(w, r)
			return
		}
		switch parts[1] {
		case "checksums.txt":
			f.checksumHits.Add(1)
			_, _ = w.Write(f.checksums)
		case f.asset:
			f.archiveHits.Add(1)
			_, _ = w.Write(f.archive)
		default:
			http.NotFound(w, r)
		}
	})
}

func (f *releaseFixture) baseURL() string {
	return f.server.URL + "/download"
}

func (f *releaseFixture) apiURL() string {
	return f.server.URL + "/releases/latest"
}

func (f *releaseFixture) requests() int32 {
	return f.apiHits.Load() + f.checksumHits.Load() + f.archiveHits.Load()
}

func buildReleaseArchive(t *testing.T, goos, binary string, payload []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if goos == "windows" {
		writer := zip.NewWriter(&buffer)
		header := &zip.FileHeader{Name: binary, Method: zip.Deflate}
		header.SetMode(0o755)
		part, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	header := &tar.Header{Name: binary, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(payload))}
	if err := writer.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func installFixture(t *testing.T, goos, goarch string, mode os.FileMode) (dir, executable string) {
	t.Helper()
	dir = t.TempDir()
	_, binary, err := AssetName("v0.0.0", goos, goarch)
	if err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(dir, binary)
	if err := os.WriteFile(executable, []byte("old binary"), mode); err != nil {
		t.Fatal(err)
	}
	return dir, executable
}

func runOptions(executable, current, baseURL, lock string) Options {
	return Options{
		CurrentVersion: current,
		Executable:     executable,
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		BaseURL:        baseURL,
		LockPath:       lock,
	}
}

func TestRunUpgradesInstalledBinary(t *testing.T) {
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("new binary payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Upgraded {
		t.Fatalf("outcome = %v, want Upgraded", result.Outcome)
	}
	if result.Current != "v0.4.0" || result.Target != "v0.5.0" {
		t.Fatalf("result = %+v", result)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "new binary payload" {
		t.Fatalf("binary contents = %q, %v", raw, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(executable)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("mode = %v, want 0700", info.Mode().Perm())
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(executable) {
		t.Fatalf("install directory has leftovers: %v", entries)
	}
	if fixture.checksumHits.Load() != 1 || fixture.archiveHits.Load() != 1 {
		t.Fatalf("hits = checksums %d, archive %d", fixture.checksumHits.Load(), fixture.archiveHits.Load())
	}
}

func TestRunCheckWritesNothing(t *testing.T) {
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	lock := filepath.Join(t.TempDir(), "upgrade.lock")
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), lock)
	opts.Version = "v0.5.0"
	opts.Check = true

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != CheckPinnedDiffers {
		t.Fatalf("outcome = %v", result.Outcome)
	}
	if fixture.requests() != 0 {
		t.Fatalf("check contacted the download host %d times", fixture.requests())
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("check created the lock: %v", err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "old binary" {
		t.Fatalf("check changed the binary: %q, %v", raw, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("check wrote files: %v, %v", entries, err)
	}
}

func TestRunNoOpDoesNotDownload(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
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
	if fixture.requests() != 0 {
		t.Fatalf("no-op contacted the host %d times", fixture.requests())
	}
}

func TestRunReportsBusyLock(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	lockPath := filepath.Join(t.TempDir(), "held.lock")
	release, err := oslock.Lock(lockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), lockPath)
	opts.Version = "v0.5.0"

	_, err = Run(opts)
	if err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("error = %v", err)
	}
	if fixture.requests() != 0 {
		t.Fatalf("busy lock contacted the host %d times", fixture.requests())
	}
}

func TestDefaultLockPathIsStableAndDistinct(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("LOCALAPPDATA", filepath.Join(base, "local"))
	first := filepath.Join(base, "first", "recollect")
	second := filepath.Join(base, "second", "recollect")

	one, err := defaultLockPath(first)
	if err != nil {
		t.Fatal(err)
	}
	two, err := defaultLockPath(first)
	if err != nil {
		t.Fatal(err)
	}
	other, err := defaultLockPath(second)
	if err != nil {
		t.Fatal(err)
	}
	if one != two {
		t.Fatalf("lock path is not stable: %q != %q", one, two)
	}
	if one == other {
		t.Fatalf("different executables share a lock path: %q", one)
	}
	baseName := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(one), "upgrade-"), ".lock")
	if len(baseName) != 16 || strings.ToLower(baseName) != baseName {
		t.Fatalf("lock name = %q, want 16 lowercase hex", baseName)
	}
}

func TestRunReadOnlyInstallUpToDate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows directory permissions do not block file creation; TestRunNoOpDoesNotDownload covers the no-download path")
	}
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.5.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))

	result, err := run(opts, fixture.apiURL())
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != UpToDate {
		t.Fatalf("outcome = %v", result.Outcome)
	}
	if fixture.checksumHits.Load() != 0 || fixture.archiveHits.Load() != 0 {
		t.Fatalf("up-to-date install downloaded files")
	}
}

func TestRunSweepsStaleTempDirs(t *testing.T) {
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	stale := filepath.Join(dir, ".recollect-upgrade-stale")
	fresh := filepath.Join(dir, ".recollect-upgrade-fresh")
	for _, path := range []string{stale, fresh} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.5.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"
	if _, err := Run(opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temporary directory survived: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh temporary directory was removed: %v", err)
	}
}

func TestRunDevelGuardFailsBeforeRequests(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	lock := filepath.Join(t.TempDir(), "upgrade.lock")
	opts := runOptions(executable, "devel", fixture.baseURL(), lock)
	opts.Version = "v0.5.0"

	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("error = %v", err)
	}
	if fixture.requests() != 0 {
		t.Fatalf("devel guard contacted the host %d times", fixture.requests())
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("devel guard created the upgrade lock: %v", err)
	}
}

func TestRunChecksumMismatchKeepsBinary(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), true)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v", err)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "old binary" {
		t.Fatalf("binary changed after a bad checksum: %q, %v", raw, err)
	}
}

func TestRunLatestRelease(t *testing.T) {
	dir, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "0.5.0", "0.5.0", []byte("new payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))

	result, err := run(opts, fixture.apiURL())
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Upgraded || result.Target != "v0.5.0" {
		t.Fatalf("result = %+v", result)
	}
	if fixture.apiHits.Load() != 1 {
		t.Fatalf("API hits = %d", fixture.apiHits.Load())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("install directory has leftovers: %v, %v", entries, err)
	}
}

const versionHelperEnv = "RECOLLECT_VERSION_HELPER_OUTPUT"

const versionHelperSource = `package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Print(os.Getenv("RECOLLECT_VERSION_HELPER_OUTPUT"))
}
`

func buildVersionHelper(t *testing.T, output string) string {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(source, []byte(versionHelperSource), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "build", "-o", output, source)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build version helper: %v\n%s", err, out)
	}
	return output
}

func helperBinaryName(t *testing.T) string {
	t.Helper()
	_, binary, err := AssetName("v0.0.0", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return binary
}

func TestReadInstalledVersionParsesFirstLine(t *testing.T) {
	helper := buildVersionHelper(t, filepath.Join(t.TempDir(), helperBinaryName(t)))
	cases := []struct {
		name     string
		output   string
		fallback string
		want     string
	}{
		{"first line", "recollect v0.5.0\ncommit: abc\n", "devel", "v0.5.0"},
		{"second line ignored", "garbage\nrecollect v0.5.0\n", "devel", "devel"},
		{"empty value", "recollect \ncommit: abc\n", "devel", "devel"},
		{"other text", "something else\n", "v0.4.0", "v0.4.0"},
	}
	for _, test := range cases {
		t.Setenv(versionHelperEnv, test.output)
		if got := readInstalledVersion(helper, test.fallback); got != test.want {
			t.Fatalf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
}

func TestRunUsesInstalledVersionFromDisk(t *testing.T) {
	installDir := t.TempDir()
	executable := buildVersionHelper(t, filepath.Join(installDir, helperBinaryName(t)))
	t.Setenv(versionHelperEnv, "recollect v0.5.0\ncommit: abc\n")

	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != UpToDate || result.Current != "v0.5.0" {
		t.Fatalf("result = %+v, want the on-disk version", result)
	}
	if fixture.requests() != 0 {
		t.Fatalf("on-disk up-to-date binary downloaded %d files", fixture.requests())
	}

	t.Setenv(versionHelperEnv, "recollect nonsense\n")
	if _, err := Run(opts); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("post-lock guard error = %v", err)
	}
	if fixture.requests() != 0 {
		t.Fatalf("post-lock guard contacted the host %d times", fixture.requests())
	}
}

func TestRunCheckLatest(t *testing.T) {
	cases := []struct {
		name    string
		current string
		outcome Outcome
	}{
		{"newer available", "v0.4.0", CheckNewer},
		{"up to date", "v0.5.0", CheckUpToDate},
		{"current newer", "v0.6.0", CheckUpToDate},
		{"unknown", "devel", CheckUnknownLatest},
	}
	for _, test := range cases {
		_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
		fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
		opts := runOptions(executable, test.current, fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
		opts.Check = true
		result, err := run(opts, fixture.apiURL())
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if result.Outcome != test.outcome {
			t.Fatalf("%s: outcome = %v, want %v", test.name, result.Outcome, test.outcome)
		}
		if fixture.checksumHits.Load() != 0 || fixture.archiveHits.Load() != 0 {
			t.Fatalf("%s: check downloaded files", test.name)
		}
	}
}

func TestRunForceLatestDowngrade(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("older payload"), false)
	opts := runOptions(executable, "v0.6.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Force = true

	result, err := run(opts, fixture.apiURL())
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Downgraded {
		t.Fatalf("outcome = %v", result.Outcome)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "older payload" {
		t.Fatalf("binary contents = %q, %v", raw, err)
	}
}

func TestRunForceReinstall(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("same payload"), false)
	opts := runOptions(executable, "v0.5.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"
	opts.Force = true

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Reinstalled {
		t.Fatalf("outcome = %v", result.Outcome)
	}
	raw, err := os.ReadFile(executable)
	if err != nil || string(raw) != "same payload" {
		t.Fatalf("binary contents = %q, %v", raw, err)
	}
}

func TestRunPinnedDowngradeWithoutForce(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("pinned payload"), false)
	opts := runOptions(executable, "v0.6.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Downgraded {
		t.Fatalf("outcome = %v", result.Outcome)
	}
}

func TestRunForceReplacesUnknownVersion(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
	opts := runOptions(executable, "devel", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.Version = "v0.5.0"
	opts.Force = true

	result, err := Run(opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != Replaced || result.Current != "devel" || result.Target != "v0.5.0" {
		t.Fatalf("result = %+v", result)
	}
}

func TestRunRejectsInvalidPinnedTagBeforeRequests(t *testing.T) {
	for _, pinned := range []string{"v0.5/../0", "   "} {
		_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
		fixture := newReleaseFixture(t, runtime.GOOS, runtime.GOARCH, "v0.5.0", "v0.5.0", []byte("payload"), false)
		opts := runOptions(executable, "v0.4.0", fixture.baseURL(), filepath.Join(t.TempDir(), "upgrade.lock"))
		opts.Version = pinned

		if _, err := Run(opts); err == nil {
			t.Fatalf("invalid pinned tag %q accepted", pinned)
		}
		if fixture.requests() != 0 {
			t.Fatalf("invalid tag %q contacted the host %d times", pinned, fixture.requests())
		}
	}
}

func TestRunRejectsUnsupportedPlatform(t *testing.T) {
	_, executable := installFixture(t, runtime.GOOS, runtime.GOARCH, 0o700)
	opts := runOptions(executable, "v0.4.0", "http://127.0.0.1:1", filepath.Join(t.TempDir(), "upgrade.lock"))
	opts.GOOS = "plan9"

	if _, err := Run(opts); err == nil {
		t.Fatal("unsupported platform accepted")
	}
}
