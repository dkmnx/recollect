package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ProjectMeta is the project.json payload: which canonical root owns this
// directory, recorded once on first use so /memory and debugging can map a
// key back to a path.
type ProjectMeta struct {
	Root      string    `json:"root"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	CreatedAt time.Time `json:"createdAt"`
}

// projectMarkerNames pin a directory as a shared project root for memory,
// even when several nested git repositories live below it. The xi name is
// primary; the opencode-mem name is accepted for compatibility with that
// tool's marker.
var projectMarkerNames = []string{".xi-project", ".opencode-mem-project"}

// findMarkerProjectRoot returns the first ancestor of directory (including
// directory) that contains a project marker, or "" when none is found.
func findMarkerProjectRoot(directory string) string {
	dir := directory
	for {
		for _, name := range projectMarkerNames {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// DetectProjectRoot resolves the project boundary for cwd: the nearest
// ancestor (including cwd) containing a .git entry, else the resolved cwd.
// A .xi-project marker takes precedence over git detection so nested repos
// can share one store. Symlinks are resolved first so the same directory
// reached two ways maps to one project.
func DetectProjectRoot(cwd string) (string, error) {
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		cwd = wd
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		resolved = abs
	}
	if marker := findMarkerProjectRoot(resolved); marker != "" {
		return marker, nil
	}
	dir := resolved
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return resolved, nil
		}
		dir = parent
	}
}

// ProjectKey returns the stable "<slug>-<hash8>" directory name for a
// canonical project root.
func ProjectKey(root string) string {
	return slugify(filepath.Base(root)) + "-" + hash8(root)
}

// ProjectDir is the per-project memory directory under the agent dir.
func ProjectDir(agentDir, root string) string {
	return ProjectDirForKey(agentDir, ProjectKey(root))
}

// ProjectDirForKey is the memory directory for a workspace key:
// ProjectKey(root) or an explicit, path-safe workspace id. One root owns one
// store: a key opened for a root that another directory already records is
// refused, so a fact can never land in a directory that readers do not open.
func ProjectDirForKey(agentDir, key string) string {
	return filepath.Join(MemoryRoot(agentDir), projectsDirName, key)
}

// ProjectMetaFor builds the identity record for root. CreatedAt stays zero
// until the store stamps it from its injected clock.
func ProjectMetaFor(root string) ProjectMeta {
	return ProjectMeta{
		Root: root,
		Name: filepath.Base(root),
		Slug: slugify(filepath.Base(root)),
	}
}

// slugify lowercases name and keeps [a-z0-9] runs joined by single dashes,
// capped at 24 characters. Empty results become "project".
func slugify(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 24 {
		s = strings.Trim(s[:24], "-")
	}
	if s == "" {
		return "project"
	}
	return s
}

// sameProjectRoot reports whether two roots name one workspace on this host.
func sameProjectRoot(a, b string) bool { return projectRootKey(a) == projectRootKey(b) }

// projectRootKey normalizes a root for identity comparisons. A cleaned path,
// a resolved symlink, and on case-insensitive filesystems a case difference
// all still name one workspace.
func projectRootKey(root string) string {
	key := resolveRoot(root)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	return key
}

// resolveRoot cleans a recorded root and follows symlinks when the path still
// exists, so a directory reached two ways compares as one.
func resolveRoot(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	// Clean strips trailing separators but keeps a filesystem root intact.
	root = filepath.Clean(root)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	}
	return root
}

// hash8 is the first 8 hex characters of sha256(root). Windows and macOS
// fold case before hashing so a case-varied path cannot mint a second key on
// a case-insensitive filesystem.
func hash8(root string) string {
	key := root
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:8]
}

// ProjectSplit groups store directories that record one project root.
type ProjectSplit struct {
	Root string
	Dirs []string
}

// FindProjectSplits scans a projects directory for store directories that
// record the same root. A healthy store yields no group larger than one. The
// second result names directories whose project.json cannot be read, so a
// caller can report a health problem instead of hiding it.
func FindProjectSplits(projectsDir string) ([]ProjectSplit, []string, error) {
	entries, err := os.ReadDir(projectsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, Errorf(CodeIO, "read projects dir: %v", err)
	}
	var unreadable []string
	groups := map[string]*ProjectSplit{}
	var keys []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(projectsDir, entry.Name())
		meta, ok, err := ReadProjectMetaFile(dir)
		if err != nil {
			unreadable = append(unreadable, dir)
			continue
		}
		if !ok || meta.Root == "" {
			continue
		}
		key := projectRootKey(meta.Root)
		if groups[key] == nil {
			groups[key] = &ProjectSplit{Root: meta.Root}
			keys = append(keys, key)
		}
		groups[key].Dirs = append(groups[key].Dirs, dir)
	}
	var splits []ProjectSplit
	for _, key := range keys {
		group := groups[key]
		if len(group.Dirs) < 2 {
			continue
		}
		sort.Strings(group.Dirs)
		splits = append(splits, *group)
	}
	sort.Slice(splits, func(i, j int) bool { return splits[i].Root < splits[j].Root })
	return splits, unreadable, nil
}

// ReadProjectMetaFile returns the identity recorded in one project
// directory. exists is false when the directory was never written to.
func ReadProjectMetaFile(projectDir string) (ProjectMeta, bool, error) {
	data, err := os.ReadFile(ProjectMetaFile(projectDir))
	if errors.Is(err, os.ErrNotExist) {
		return ProjectMeta{}, false, nil
	}
	if err != nil {
		return ProjectMeta{}, false, Errorf(CodeIO, "read project.json: %v", err)
	}
	var meta ProjectMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ProjectMeta{}, false, Errorf(CodeIO, "parse project.json: %v", err)
	}
	return meta, true, nil
}
