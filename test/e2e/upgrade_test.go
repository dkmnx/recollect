package e2e

// audit: behavior - the upgrade command replaces a copied binary from a served release, then reports it up to date.
// audit: regression - the shared test binary or the live GitHub API would leak into the upgrade path.
// audit: coverage gap - no test ran the CLI upgrade end to end across a real process boundary.
// audit: seam - a copied built binary, a fixture release archive, and an httptest server.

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
)

func TestUpgradeCommandReplacesBinary(t *testing.T) {
	goos, goarch := runtime.GOOS, runtime.GOARCH
	if goos != "linux" && goos != "darwin" && goos != "windows" {
		t.Skipf("no release for %s", goos)
	}
	if goarch != "amd64" && goarch != "arm64" {
		t.Skipf("no release for %s", goarch)
	}
	root := moduleRoot(t)

	buildDir := t.TempDir()
	binaryName := "recollect"
	if goos == "windows" {
		binaryName += ".exe"
	}
	fixtureBinary := filepath.Join(buildDir, binaryName)
	build := exec.Command("go", "build", "-ldflags", "-X main.version=9.9.9", "-o", fixtureBinary, "./cmd/recollect")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	payload, err := os.ReadFile(fixtureBinary)
	if err != nil {
		t.Fatal(err)
	}

	extension := ".tar.gz"
	if goos == "windows" {
		extension = ".zip"
	}
	asset := fmt.Sprintf("recollect_9.9.9_%s_%s%s", goos, goarch, extension)
	archive := buildUpgradeArchive(t, goos, binaryName, payload)
	digest := sha256.Sum256(archive)
	files := map[string][]byte{
		"/download/v9.9.9/" + asset:      archive,
		"/download/v9.9.9/checksums.txt": []byte(fmt.Sprintf("%x  %s\n", digest, asset)),
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()

	installDir := t.TempDir()
	t.Cleanup(func() { removeUpgradeBackups(t, installDir) })
	installBinary := filepath.Join(installDir, binaryName)
	copyUpgradeFile(t, binaryPath, installBinary)
	env := append(os.Environ(),
		"HOME="+filepath.Join(t.TempDir(), "home"),
		"XDG_CACHE_HOME="+filepath.Join(t.TempDir(), "cache"),
		"LOCALAPPDATA="+filepath.Join(t.TempDir(), "localappdata"),
		"RECOLLECT_BASE_URL="+server.URL+"/download",
	)
	runInstalled := func(args ...string) (string, string, error) {
		t.Helper()
		command := exec.Command(installBinary, args...)
		command.Env = env
		var out, errOut bytes.Buffer
		command.Stdout = &out
		command.Stderr = &errOut
		err := command.Run()
		return out.String(), errOut.String(), err
	}

	out, errOut, err := runInstalled("upgrade", "--version", "v9.9.9", "--force")
	if err != nil {
		t.Fatalf("upgrade: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if !strings.Contains(out, "v9.9.9") {
		t.Fatalf("upgrade output = %q", out)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("release requests = %d, want 2", got)
	}

	versionOut, versionErr, err := runInstalled("version")
	if err != nil {
		t.Fatalf("version after upgrade: %v\nstderr: %s", err, versionErr)
	}
	if !strings.Contains(versionOut, "9.9.9") {
		t.Fatalf("replaced binary reports %q", versionOut)
	}

	out, errOut, err = runInstalled("upgrade", "--version", "v9.9.9")
	if err != nil {
		t.Fatalf("second upgrade: %v\nstdout: %s\nstderr: %s", err, out, errOut)
	}
	if got := strings.TrimSpace(out); got != "recollect v9.9.9 is up to date" {
		t.Fatalf("second upgrade output = %q", got)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("up-to-date upgrade contacted the server: %d requests", got)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test source")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

func buildUpgradeArchive(t *testing.T, goos, binary string, payload []byte) []byte {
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

func copyUpgradeFile(t *testing.T, source, target string) {
	t.Helper()
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, raw, 0o755); err != nil {
		t.Fatal(err)
	}
}

func removeUpgradeBackups(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".old") {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
