package upgrade

// audit: behavior - safe extraction of the release binary from tar.gz and zip archives.
// audit: regression - a directory, symlink, duplicate, or oversized entry could escape or exhaust the install.
// audit: coverage gap - no existing code opened release archives.
// audit: seam - new archives are written on disk and extracted to a temporary destination.

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

func writeTarGz(t *testing.T, entries []tarEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "release.tar.gz")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	compressed := gzip.NewWriter(file)
	writer := tar.NewWriter(compressed)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Typeflag: entry.typeflag, Mode: 0o644}
		if entry.typeflag == tar.TypeDir {
			header.Mode = 0o755
		}
		if entry.typeflag == tar.TypeSymlink {
			header.Linkname = entry.linkname
		}
		if entry.typeflag == tar.TypeReg {
			header.Size = int64(len(entry.body))
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.typeflag == tar.TypeReg {
			if _, err := writer.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractTarGzWritesOnlyTheBinary(t *testing.T) {
	path := writeTarGz(t, []tarEntry{
		{name: "LICENSE", typeflag: tar.TypeReg, body: "license text"},
		{name: "recollect", typeflag: tar.TypeReg, body: "binary payload"},
		{name: "README.md", typeflag: tar.TypeReg, body: "readme"},
	})
	dir := t.TempDir()
	dest := filepath.Join(dir, "recollect.new")
	if err := extractBinary(path, "recollect", dest); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "binary payload" {
		t.Fatalf("contents = %q", raw)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "LICENSE")); !os.IsNotExist(err) {
		t.Fatalf("extraction wrote an unrelated entry: %v", err)
	}
}

func TestExtractTarGzDotSlashPrefix(t *testing.T) {
	path := writeTarGz(t, []tarEntry{{name: "./recollect", typeflag: tar.TypeReg, body: "payload"}})
	dest := filepath.Join(t.TempDir(), "out")
	if err := extractBinary(path, "recollect", dest); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || string(raw) != "payload" {
		t.Fatalf("contents = %q, %v", raw, err)
	}
}

func TestExtractTarGzRejectsBadEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
		want    string
	}{
		{"missing", []tarEntry{{name: "LICENSE", typeflag: tar.TypeReg, body: "x"}}, "does not contain"},
		{"symlink", []tarEntry{{name: "recollect", typeflag: tar.TypeSymlink, linkname: "/bin/false"}}, "not a regular file"},
		{"directory", []tarEntry{{name: "recollect", typeflag: tar.TypeDir}}, "not a regular file"},
		{"hard link", []tarEntry{{name: "recollect", typeflag: tar.TypeLink, linkname: "other"}}, "not a regular file"},
		{"duplicate", []tarEntry{
			{name: "recollect", typeflag: tar.TypeReg, body: "one"},
			{name: "recollect", typeflag: tar.TypeReg, body: "two"},
		}, "more than one"},
	}
	for _, test := range cases {
		path := writeTarGz(t, test.entries)
		err := extractBinary(path, "recollect", filepath.Join(t.TempDir(), "out"))
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: error = %v, want %q", test.name, err, test.want)
		}
	}
}

func TestExtractTarGzCapsDecompressedBytes(t *testing.T) {
	t.Run("skipped entry", func(t *testing.T) {
		path := writeTarGz(t, []tarEntry{
			{name: "LICENSE", typeflag: tar.TypeReg, body: strings.Repeat("x", 4096)},
			{name: "recollect", typeflag: tar.TypeReg, body: "payload"},
		})
		err := extractTarGz(path, "recollect", filepath.Join(t.TempDir(), "out"), 1024)
		if err == nil || !strings.Contains(err.Error(), "expands beyond") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("binary entry", func(t *testing.T) {
		path := writeTarGz(t, []tarEntry{{name: "recollect", typeflag: tar.TypeReg, body: strings.Repeat("x", 4096)}})
		err := extractTarGz(path, "recollect", filepath.Join(t.TempDir(), "out"), 1024)
		if err == nil || !strings.Contains(err.Error(), "expands beyond") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestExtractTarGzNeverUsesEntryPaths(t *testing.T) {
	path := writeTarGz(t, []tarEntry{
		{name: "../escape", typeflag: tar.TypeReg, body: "escape"},
		{name: "recollect", typeflag: tar.TypeReg, body: "payload"},
	})
	dir := t.TempDir()
	dest := filepath.Join(dir, "out")
	if err := extractBinary(path, "recollect", dest); err != nil {
		t.Fatal(err)
	}
	for _, escaped := range []string{filepath.Join(dir, "escape"), filepath.Join(filepath.Dir(dir), "escape")} {
		if _, err := os.Stat(escaped); !os.IsNotExist(err) {
			t.Fatalf("archive entry escaped the destination: %s (%v)", escaped, err)
		}
	}
}

type zipEntry struct {
	name string
	body string
	mode os.FileMode
}

func writeZip(t *testing.T, entries []zipEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "release.zip")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		mode := entry.mode
		if mode == 0 {
			mode = 0o644
		}
		header.SetMode(mode)
		part, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractZipWritesOnlyTheBinary(t *testing.T) {
	path := writeZip(t, []zipEntry{
		{name: "LICENSE", body: "license"},
		{name: "./recollect.exe", body: "windows payload"},
		{name: "README.md", body: "readme"},
	})
	dest := filepath.Join(t.TempDir(), "out.exe")
	if err := extractBinary(path, "recollect.exe", dest); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || string(raw) != "windows payload" {
		t.Fatalf("contents = %q, %v", raw, err)
	}
}

func TestExtractZipRejectsBadEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []zipEntry
		want    string
	}{
		{"missing", []zipEntry{{name: "LICENSE", body: "x"}}, "does not contain"},
		{"symlink", []zipEntry{{name: "recollect.exe", body: "/bin/false", mode: os.ModeSymlink | 0o777}}, "not a regular file"},
		{"directory", []zipEntry{{name: "recollect.exe", mode: os.ModeDir | 0o755}}, "not a regular file"},
		{"duplicate", []zipEntry{{name: "recollect.exe", body: "one"}, {name: "recollect.exe", body: "two"}}, "more than one"},
	}
	for _, test := range cases {
		path := writeZip(t, test.entries)
		err := extractBinary(path, "recollect.exe", filepath.Join(t.TempDir(), "out"))
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: error = %v, want %q", test.name, err, test.want)
		}
	}
}

func TestExtractZipCapsDecompressedBytes(t *testing.T) {
	path := writeZip(t, []zipEntry{{name: "recollect.exe", body: strings.Repeat("x", 4096)}})
	err := extractZip(path, "recollect.exe", filepath.Join(t.TempDir(), "out"), 1024)
	if err == nil || !strings.Contains(err.Error(), "expands beyond") {
		t.Fatalf("error = %v", err)
	}
}

func TestExtractBinaryRejectsUnknownArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "release.rar")
	if err := os.WriteFile(path, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractBinary(path, "recollect", filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("accepted an unsupported archive")
	}
}
