package upgrade

// audit: behavior - release asset naming, strict checksum parsing, and GitHub release lookup errors.
// audit: regression - a wrong asset name or a loose checksum parser would install an unverified binary.
// audit: coverage gap - no existing code mapped platforms to released archives or read checksums.txt.
// audit: seam - AssetName and parseChecksums run in process; fetchLatestTag crosses HTTP via httptest.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAssetNameForPublishedPlatforms(t *testing.T) {
	cases := []struct {
		goos, goarch string
		archive      string
		binary       string
	}{
		{"linux", "amd64", "recollect_0.5.0_linux_amd64.tar.gz", "recollect"},
		{"linux", "arm64", "recollect_0.5.0_linux_arm64.tar.gz", "recollect"},
		{"darwin", "amd64", "recollect_0.5.0_darwin_amd64.tar.gz", "recollect"},
		{"darwin", "arm64", "recollect_0.5.0_darwin_arm64.tar.gz", "recollect"},
		{"windows", "amd64", "recollect_0.5.0_windows_amd64.zip", "recollect.exe"},
		{"windows", "arm64", "recollect_0.5.0_windows_arm64.zip", "recollect.exe"},
	}
	for _, test := range cases {
		archive, binary, err := AssetName("v0.5.0", test.goos, test.goarch)
		if err != nil {
			t.Fatalf("AssetName(%s/%s): %v", test.goos, test.goarch, err)
		}
		if archive != test.archive || binary != test.binary {
			t.Fatalf("AssetName(%s/%s) = %q, %q; want %q, %q", test.goos, test.goarch, archive, binary, test.archive, test.binary)
		}
	}
}

func TestAssetNameRejectsUnsupportedPlatforms(t *testing.T) {
	for _, platform := range [][2]string{{"linux", "386"}, {"plan9", "amd64"}, {"windows", "arm"}, {"darwin", "riscv64"}} {
		if _, _, err := AssetName("v0.5.0", platform[0], platform[1]); err == nil {
			t.Fatalf("AssetName(%s/%s) accepted an unsupported platform", platform[0], platform[1])
		}
	}
}

func TestParseChecksums(t *testing.T) {
	const asset = "recollect_0.5.0_linux_amd64.tar.gz"
	want := sha256.Sum256([]byte("archive"))
	sum := hex.EncodeToString(want[:])

	cases := []struct {
		name    string
		data    string
		wantErr string
	}{
		{"two spaces", sum + "  " + asset + "\n", ""},
		{"star marker", sum + " *" + asset + "\n", ""},
		{"unrelated entries", strings.Repeat("00", 32) + "  other.tar.gz\n" + sum + "  " + asset + "\n", ""},
		{"crlf", sum + "  " + asset + "\r\n", ""},
		{"missing", strings.Repeat("00", 32) + "  other.tar.gz\n", "no entry"},
		{"duplicate", sum + "  " + asset + "\n" + sum + "  " + asset + "\n", "more than one entry"},
		{"short digest", "abcd  " + asset + "\n", "not a SHA-256"},
		{"non hex", strings.Repeat("zz", 32) + "  " + asset + "\n", "not hexadecimal"},
		{"single space", sum + " " + asset + "\n", "two spaces"},
		{"empty name", sum + "  \n", "missing file name"},
	}
	for _, test := range cases {
		got, err := parseChecksums([]byte(test.data), asset)
		switch {
		case test.wantErr == "":
			if err != nil {
				t.Fatalf("%s: %v", test.name, err)
			}
			if got != want {
				t.Fatalf("%s: sum = %x, want %x", test.name, got, want)
			}
		case err == nil:
			t.Fatalf("%s: accepted invalid checksums", test.name)
		case !strings.Contains(err.Error(), test.wantErr):
			t.Fatalf("%s: error = %v, want %q", test.name, err, test.wantErr)
		}
	}
}

func TestFetchLatestTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "recollect/v0.4.0" {
			t.Errorf("User-Agent = %q", got)
		}
		fmt.Fprint(w, `{"tag_name":"v0.5.0"}`)
	}))
	defer server.Close()

	tag, err := fetchLatestTag(context.Background(), server.Client(), server.URL, "recollect/v0.4.0")
	if err != nil {
		t.Fatal(err)
	}
	if tag != "v0.5.0" {
		t.Fatalf("tag = %q", tag)
	}
}

func TestFetchLatestTagErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		want    string
	}{
		{"server error", http.StatusInternalServerError, nil, "", "500 Internal Server Error"},
		{"rate limited forbidden", http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0"}, "", "rate limit"},
		{"rate limited too many", http.StatusTooManyRequests, map[string]string{"Retry-After": "60"}, "", "rate limit"},
		{"malformed json", http.StatusOK, nil, "{", "malformed response"},
		{"missing tag", http.StatusOK, nil, `{"name":"x"}`, "no tag_name"},
	}
	for _, test := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for key, value := range test.headers {
				w.Header().Set(key, value)
			}
			w.WriteHeader(test.status)
			fmt.Fprint(w, test.body)
		}))
		client := &http.Client{Timeout: 5 * time.Second}
		_, err := fetchLatestTag(context.Background(), client, server.URL, "recollect/v0.4.0")
		server.Close()
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: error = %v, want %q", test.name, err, test.want)
		}
	}
}

func TestDownloadFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("payload"))
		case "/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case "/large":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
		case "/chunked":
			w.(http.Flusher).Flush()
			_, _ = w.Write(bytes.Repeat([]byte("x"), 64))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newHTTPClient(5 * time.Second)
	dir := t.TempDir()

	okPath := filepath.Join(dir, "ok")
	if err := downloadFile(context.Background(), client, server.URL+"/ok", okPath, "ua", 1024); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(okPath)
	if err != nil || string(raw) != "payload" {
		t.Fatalf("contents = %q, %v", raw, err)
	}

	missingPath := filepath.Join(dir, "missing")
	if err := downloadFile(context.Background(), client, server.URL+"/missing", missingPath, "ua", 1024); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing error = %v", err)
	}

	largePath := filepath.Join(dir, "large")
	if err := downloadFile(context.Background(), client, server.URL+"/large", largePath, "ua", 8); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("large error = %v", err)
	}
	if _, err := os.Stat(largePath); !os.IsNotExist(err) {
		t.Fatalf("oversized download left a file: %v", err)
	}

	chunkedPath := filepath.Join(dir, "chunked")
	if err := downloadFile(context.Background(), client, server.URL+"/chunked", chunkedPath, "ua", 8); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("chunked error = %v", err)
	}
	if _, err := os.Stat(chunkedPath); !os.IsNotExist(err) {
		t.Fatalf("oversized chunked download left a file: %v", err)
	}
}

func TestRedirectAllowed(t *testing.T) {
	makeRequest := func(raw string) *http.Request {
		request, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	via := []*http.Request{makeRequest("https://example.com/a")}
	if err := redirectAllowed(makeRequest("http://example.com/b"), via); err == nil {
		t.Fatal("https to http redirect accepted")
	}
	if err := redirectAllowed(makeRequest("https://example.com/b"), via); err != nil {
		t.Fatalf("https redirect rejected: %v", err)
	}
	if err := redirectAllowed(makeRequest("http://example.com/b"), nil); err != nil {
		t.Fatalf("initial http request rejected: %v", err)
	}
	chain := make([]*http.Request, 10)
	for i := range chain {
		chain[i] = makeRequest("https://example.com/a")
	}
	if err := redirectAllowed(makeRequest("https://example.com/b"), chain); err == nil {
		t.Fatal("ten redirects accepted")
	}
}
