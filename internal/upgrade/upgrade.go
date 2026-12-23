package upgrade

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dkmnx/recollect/internal/oslock"
)

const (
	shortTimeout   = 30 * time.Second
	archiveTimeout = 5 * time.Minute
	versionTimeout = 3 * time.Second
	lockTimeout    = 5 * time.Second
)

// Options controls one upgrade or upgrade check. Zero values follow the host
// platform, the default release endpoints, and the running executable.
type Options struct {
	CurrentVersion string
	Executable     string
	GOOS           string
	GOARCH         string
	BaseURL        string
	Check          bool
	Version        string
	Force          bool
	LockPath       string
}

type Outcome int

const (
	UpToDate Outcome = iota
	Upgraded
	Downgraded
	Reinstalled
	Replaced
	CheckNewer
	CheckUpToDate
	CheckUnknownLatest
	CheckPinnedDiffers
	CheckPinnedMatch
	CheckPinnedUnknown
)

type Result struct {
	Outcome Outcome
	Current string
	Target  string
	Path    string
}

func Run(opts Options) (Result, error) {
	return run(opts, defaultAPIURL)
}

func run(opts Options, apiURL string) (Result, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if err := validatePlatform(goos, goarch); err != nil {
		return Result{}, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	pinned := opts.Version != ""
	var target Version
	if pinned {
		parsed, err := ParseTag(opts.Version)
		if err != nil {
			return Result{}, err
		}
		target = parsed
	}

	executable, err := resolveExecutable(opts.Executable)
	if err != nil {
		return Result{}, err
	}
	userAgent := "recollect/" + rawVersion(opts.CurrentVersion)
	shortClient := newHTTPClient(shortTimeout)

	if opts.Check {
		current := classifyVersion(opts.CurrentVersion)
		resolved, _, err := resolveTarget(context.Background(), shortClient, apiURL, target, pinned, userAgent)
		if err != nil {
			return Result{}, err
		}
		return checkResult(current, resolved, pinned, executable), nil
	}

	if !opts.Force {
		if preview := classifyVersion(opts.CurrentVersion); !preview.valid {
			return Result{}, unknownVersionError(preview)
		}
	}

	lockPath := opts.LockPath
	if lockPath == "" {
		lockPath, err = defaultLockPath(executable)
		if err != nil {
			return Result{}, err
		}
	}
	release, err := oslock.Lock(lockPath, lockTimeout)
	if err != nil {
		if errors.Is(err, oslock.ErrBusy) {
			return Result{}, fmt.Errorf("another recollect upgrade is in progress (lock %s)", lockPath)
		}
		return Result{}, fmt.Errorf("cannot lock the upgrade: %w", err)
	}
	defer release()

	current := classifyVersion(readInstalledVersion(executable, opts.CurrentVersion))
	if !current.valid && !opts.Force {
		return Result{}, unknownVersionError(current)
	}
	sweepStaleBackups(executable)
	sweepStaleTempDirs(filepath.Dir(executable))

	resolved, releaseTag, err := resolveTarget(context.Background(), shortClient, apiURL, target, pinned, userAgent)
	if err != nil {
		return Result{}, err
	}
	outcome, proceed := decide(current, resolved, pinned, opts.Force)
	result := Result{Outcome: outcome, Current: current.display, Target: resolved.String(), Path: executable}
	if !proceed {
		return result, nil
	}

	archiveName, binaryName, err := AssetName(releaseTag, goos, goarch)
	if err != nil {
		return Result{}, err
	}

	tmpDir, err := os.MkdirTemp(filepath.Dir(executable), ".recollect-upgrade-")
	if err != nil {
		return Result{}, fmt.Errorf("cannot write to the install directory %s: %w", filepath.Dir(executable), err)
	}
	defer os.RemoveAll(tmpDir)

	ctx := context.Background()
	releaseURL := baseURL + "/" + url.PathEscape(releaseTag)
	checksumPath := filepath.Join(tmpDir, "checksums.txt")
	if err := downloadFile(ctx, shortClient, releaseURL+"/checksums.txt", checksumPath, userAgent, checksumMaxSize); err != nil {
		return Result{}, err
	}
	checksums, err := os.ReadFile(checksumPath)
	if err != nil {
		return Result{}, err
	}
	expected, err := parseChecksums(checksums, archiveName)
	if err != nil {
		return Result{}, err
	}

	archivePath := filepath.Join(tmpDir, archiveName)
	archiveClient := newHTTPClient(archiveTimeout)
	if err := downloadFile(ctx, archiveClient, releaseURL+"/"+archiveName, archivePath, userAgent, archiveMaxSize); err != nil {
		return Result{}, err
	}
	actual, err := fileSHA256(archivePath)
	if err != nil {
		return Result{}, err
	}
	if actual != expected {
		return Result{}, fmt.Errorf("checksum mismatch for %s: expected %x, got %x", archiveName, expected, actual)
	}

	extracted := filepath.Join(tmpDir, "recollect.new")
	if err := extractBinary(archivePath, binaryName, extracted); err != nil {
		return Result{}, err
	}
	if err := swap(executable, extracted); err != nil {
		return Result{}, fmt.Errorf("cannot replace %s: %w", executable, err)
	}
	return result, nil
}

func resolveTarget(ctx context.Context, client *http.Client, apiURL string, pinned Version, hasPinned bool, userAgent string) (Version, string, error) {
	if hasPinned {
		tag := pinned.String()
		return pinned, tag, nil
	}
	tag, err := fetchLatestTag(ctx, client, apiURL, userAgent)
	if err != nil {
		return Version{}, "", err
	}
	version, err := ParseTag(tag)
	if err != nil {
		return Version{}, "", fmt.Errorf("release lookup returned an invalid tag: %w", err)
	}
	return version, tag, nil
}

func checkResult(current currentVersion, target Version, pinned bool, executable string) Result {
	result := Result{Current: current.display, Target: target.String(), Path: executable}
	if pinned {
		switch {
		case !current.valid:
			result.Outcome = CheckPinnedUnknown
		case Compare(current.parsed, target) == 0:
			result.Outcome = CheckPinnedMatch
		default:
			result.Outcome = CheckPinnedDiffers
		}
		return result
	}
	switch {
	case !current.valid:
		result.Outcome = CheckUnknownLatest
	case Compare(target, current.parsed) > 0:
		result.Outcome = CheckNewer
	default:
		result.Outcome = CheckUpToDate
	}
	return result
}

func decide(current currentVersion, target Version, pinned, force bool) (Outcome, bool) {
	if !current.valid {
		return Replaced, true
	}
	comparison := Compare(current.parsed, target)
	if pinned {
		switch {
		case comparison < 0:
			return Upgraded, true
		case comparison == 0:
			if force {
				return Reinstalled, true
			}
			return UpToDate, false
		default:
			return Downgraded, true
		}
	}
	switch {
	case comparison < 0:
		return Upgraded, true
	case comparison == 0:
		if force {
			return Reinstalled, true
		}
		return UpToDate, false
	default:
		if force {
			return Downgraded, true
		}
		return UpToDate, false
	}
}

type currentVersion struct {
	display string
	parsed  Version
	valid   bool
}

func classifyVersion(raw string) currentVersion {
	text := strings.TrimSpace(raw)
	if text == "" {
		return currentVersion{display: "devel"}
	}
	if parsed, err := ParseTag(text); err == nil {
		return currentVersion{display: parsed.String(), parsed: parsed, valid: true}
	}
	return currentVersion{display: text}
}

func rawVersion(raw string) string {
	if text := strings.TrimSpace(raw); text != "" {
		return text
	}
	return "devel"
}

func unknownVersionError(current currentVersion) error {
	return fmt.Errorf("cannot determine the installed recollect version (%s); pass --force to replace it", current.display)
}

func readInstalledVersion(executable, fallback string) string {
	ctx, cancel := context.WithTimeout(context.Background(), versionTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, executable, "version").Output()
	if err != nil {
		return fallback
	}
	line, _, _ := strings.Cut(string(output), "\n")
	rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "recollect ")
	if !ok {
		return fallback
	}
	if rest = strings.TrimSpace(rest); rest == "" {
		return fallback
	}
	return rest
}

func resolveExecutable(injected string) (string, error) {
	path := injected
	if path == "" {
		found, err := os.Executable()
		if err != nil {
			return "", err
		}
		path = found
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return absolute, nil
}

func defaultLockPath(executable string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate the user cache directory; set HOME, XDG_CACHE_HOME, or LOCALAPPDATA: %w", err)
	}
	sum := sha256.Sum256([]byte(executable))
	return filepath.Join(dir, "recollect", fmt.Sprintf("upgrade-%x.lock", sum[:8])), nil
}

// staleTempAge keeps the sweep from touching a temporary directory another
// binary in the same directory is still using.
const staleTempAge = time.Hour

func sweepStaleTempDirs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleTempAge)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".recollect-upgrade-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
	}
}
