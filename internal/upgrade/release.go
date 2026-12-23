package upgrade

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	defaultAPIURL   = "https://api.github.com/repos/dkmnx/recollect/releases/latest"
	defaultBaseURL  = "https://github.com/dkmnx/recollect/releases/download"
	checksumMaxSize = 1 << 20
	archiveMaxSize  = 128 << 20
)

// AssetName returns the release archive and the binary inside it for a
// platform, stripping the leading v from the tag as GoReleaser does.
func AssetName(tag, goos, goarch string) (archive, binary string, err error) {
	version, err := ParseTag(tag)
	if err != nil {
		return "", "", err
	}
	if err := validatePlatform(goos, goarch); err != nil {
		return "", "", err
	}
	switch goos {
	case "windows":
		return fmt.Sprintf("recollect_%s_%s_%s.zip", version.FileVersion(), goos, goarch), "recollect.exe", nil
	default:
		return fmt.Sprintf("recollect_%s_%s_%s.tar.gz", version.FileVersion(), goos, goarch), "recollect", nil
	}
}

func validatePlatform(goos, goarch string) error {
	switch goos {
	case "linux", "darwin", "windows":
	default:
		return fmt.Errorf("unsupported operating system %q", goos)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return fmt.Errorf("unsupported architecture %q", goarch)
	}
	return nil
}

func parseChecksums(data []byte, asset string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	var matched *[sha256.Size]byte
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), checksumMaxSize)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSuffix(scanner.Text(), "\r")
		if text == "" {
			continue
		}
		sum, name, err := parseChecksumLine(text)
		if err != nil {
			return zero, fmt.Errorf("checksums.txt line %d: %w", line, err)
		}
		if name != asset {
			continue
		}
		if matched != nil {
			return zero, fmt.Errorf("checksums.txt has more than one entry for %s", asset)
		}
		matched = &sum
	}
	if err := scanner.Err(); err != nil {
		return zero, fmt.Errorf("read checksums.txt: %w", err)
	}
	if matched == nil {
		return zero, fmt.Errorf("checksums.txt has no entry for %s", asset)
	}
	return *matched, nil
}

func parseChecksumLine(line string) ([sha256.Size]byte, string, error) {
	var zero [sha256.Size]byte
	index := strings.IndexByte(line, ' ')
	if index < 0 {
		return zero, "", errors.New("want <hex>  <name> or <hex> *<name>")
	}
	digest := line[:index]
	rest := line[index+1:]
	var name string
	switch {
	case strings.HasPrefix(rest, " "):
		name = rest[1:]
	case strings.HasPrefix(rest, "*"):
		name = rest[1:]
	default:
		return zero, "", errors.New("want two spaces or a space and * before the file name")
	}
	if name == "" {
		return zero, "", errors.New("missing file name")
	}
	if strings.ContainsAny(name, " \t") {
		return zero, "", fmt.Errorf("file name %q contains whitespace", name)
	}
	if len(digest) != sha256.Size*2 {
		return zero, "", fmt.Errorf("digest %q is not a SHA-256 sum", digest)
	}
	raw, err := hex.DecodeString(digest)
	if err != nil {
		return zero, "", fmt.Errorf("digest %q is not hexadecimal", digest)
	}
	var sum [sha256.Size]byte
	copy(sum[:], raw)
	return sum, name, nil
}

func fetchLatestTag(ctx context.Context, client *http.Client, apiURL, userAgent string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "application/vnd.github+json")
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("release lookup: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, checksumMaxSize+1))
	if err != nil {
		return "", fmt.Errorf("release lookup: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return "", statusError("release lookup", apiURL, response)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", fmt.Errorf("release lookup: malformed response: %w", err)
	}
	if strings.TrimSpace(release.TagName) == "" {
		return "", errors.New("release lookup: response has no tag_name")
	}
	return release.TagName, nil
}

func statusError(operation, rawURL string, response *http.Response) error {
	err := fmt.Errorf("%s %s: %s", operation, rawURL, response.Status)
	if hint := rateLimitHint(response); hint != "" {
		return fmt.Errorf("%w; %s", err, hint)
	}
	return err
}

func rateLimitHint(response *http.Response) string {
	if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests ||
		response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "" {
		return "GitHub rate limit reached; retry later or pass --version TAG to skip the release lookup"
	}
	return ""
}

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: redirectAllowed}
}

// redirectAllowed refuses to drop TLS on a redirect, because the checksums and
// the archive share an origin and a downgrade would defeat the digest check.
func redirectAllowed(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && request.URL.Scheme != "https" {
		return fmt.Errorf("refusing to follow a redirect from https to %s", request.URL.Scheme)
	}
	return nil
}

func downloadFile(ctx context.Context, client *http.Client, rawURL, dest, userAgent string, limit int64) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", userAgent)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return statusError("download", rawURL, response)
	}
	if response.ContentLength > limit {
		return fmt.Errorf("download %s exceeds %d MiB", rawURL, limit>>20)
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("download %s: %w", rawURL, err)
	}
	written, copyErr := io.Copy(file, io.LimitReader(response.Body, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("download %s: %w", rawURL, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return fmt.Errorf("download %s: %w", rawURL, closeErr)
	}
	if written > limit {
		_ = os.Remove(dest)
		return fmt.Errorf("download %s exceeds %d MiB", rawURL, limit>>20)
	}
	return nil
}

func fileSHA256(path string) ([sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	file, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return zero, err
	}
	var sum [sha256.Size]byte
	copy(sum[:], hasher.Sum(nil))
	return sum, nil
}
