package memory_test

// audit: behavior a project root resolves to exactly one memory directory;
// a second directory for the same root is refused before any fact or
// project.json is written.
// audit: regression a key-scheme change minted a second project directory for
// one workspace, splitting the store silently.
// audit: coverage gap no test created two directories claiming one root, and
// none checked a fact write against a refused directory.
// audit: seam none; tests drive DetectProjectRoot, ProjectKey, EnsureProject,
// AppendFact, FindProjectSplits and ReadProjectMetaFile.

import (
	"fmt"
	"github.com/dkmnx/recollect/internal/memory"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func mustResolve(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return resolved
}

func TestDetectProjectRootGitRootFromSubdir(t *testing.T) {
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, ".git"))
	sub := filepath.Join(root, "a", "b")
	mustMkdir(t, sub)

	got, err := memory.DetectProjectRoot(sub)
	if err != nil {
		t.Fatalf("DetectProjectRoot: %v", err)
	}
	if want := mustResolve(t, root); got != want {
		t.Fatalf("root = %q, want %q", got, want)
	}
}

func TestDetectProjectRootGitFileCounts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := memory.DetectProjectRoot(root)
	if err != nil {
		t.Fatalf("DetectProjectRoot: %v", err)
	}
	if want := mustResolve(t, root); got != want {
		t.Fatalf("root = %q, want %q", got, want)
	}
}

func TestDetectProjectRootWithoutGit(t *testing.T) {
	dir := t.TempDir()

	got, err := memory.DetectProjectRoot(dir)
	if err != nil {
		t.Fatalf("DetectProjectRoot: %v", err)
	}
	if want := mustResolve(t, dir); got != want {
		t.Fatalf("root = %q, want %q", got, want)
	}
}

func TestProjectKeyStableAndUnique(t *testing.T) {
	root := t.TempDir()
	first := memory.ProjectKey(root)
	second := memory.ProjectKey(root)
	if first != second {
		t.Fatalf("key not stable: %q vs %q", first, second)
	}
	other := memory.ProjectKey(root + "-other")
	if first == other {
		t.Fatalf("different roots share key %q", first)
	}
	if !regexp.MustCompile(`^[a-z0-9-]+-[0-9a-f]{8}$`).MatchString(first) {
		t.Fatalf("key %q does not match slug-hash8", first)
	}
}

func TestProjectKeySlugSanitization(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My App!")
	key := memory.ProjectKey(dir)
	wantPrefix := "my-app-"
	if !strings.HasPrefix(key, wantPrefix) {
		t.Errorf("key %q does not start with %q", key, wantPrefix)
	}
	if !regexp.MustCompile(`-[0-9a-f]{8}$`).MatchString(key) {
		t.Errorf("key %q does not end with an 8-hex hash", key)
	}
}

func TestSlugify(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"My App!", "my-app"},
		{"already-lower", "already-lower"},
		{"...", "project"},
		{"", "project"},
		{"UPPER_case.with.dots", "upper-case-with-dots"},
		{"trailing---dashes--", "trailing-dashes"},
	}
	for _, tc := range cases {
		if got := memory.SlugifyForTest(tc.name); got != tc.want {
			t.Errorf("memory.SlugifyForTest(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := memory.SlugifyForTest(strings.Repeat("verylongname", 5)); len(got) > 24 {
		t.Errorf("memory.SlugifyForTest(long) = %q exceeds 24 chars", got)
	}
}

func TestProjectDirLayout(t *testing.T) {
	agentDir := t.TempDir()
	root := t.TempDir()
	want := filepath.Join(agentDir, "memory", "projects", memory.ProjectKey(root))
	if got := memory.ProjectDir(agentDir, root); got != want {
		t.Fatalf("ProjectDir = %q, want %q", got, want)
	}
}

func TestProjectMetaFor(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Cool Repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := memory.ProjectMetaFor(root)
	if meta.Root != root {
		t.Errorf("root = %q, want %q", meta.Root, root)
	}
	if meta.Name != "Cool Repo" {
		t.Errorf("name = %q", meta.Name)
	}
	if meta.Slug != "cool-repo" {
		t.Errorf("slug = %q", meta.Slug)
	}
	if !meta.CreatedAt.IsZero() {
		t.Errorf("CreatedAt should be unset before the store stamps it, got %v", meta.CreatedAt)
	}
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureProjectRejectsSecondDirectoryForOneRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	mustMkdir(t, root)
	projects := filepath.Join(base, "projects")
	meta := memory.ProjectMeta{Root: root, Name: "workspace", Slug: "workspace"}

	first := memory.NewStore(memory.Options{
		UserDir:    t.TempDir(),
		ProjectDir: filepath.Join(projects, "key-a"),
		Meta:       meta,
	})
	if created, err := first.EnsureProject(meta); err != nil || !created {
		t.Fatalf("first EnsureProject = %v, %v", created, err)
	}

	duplicate := filepath.Join(projects, "key-b")
	second := memory.NewStore(memory.Options{UserDir: t.TempDir(), ProjectDir: duplicate, Meta: meta})
	if _, err := second.EnsureProject(meta); err == nil {
		t.Fatal("a second directory for the same root was created silently")
	} else if code := memory.CodeOf(err); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("code = %s, want %s (%v)", code, memory.CodeProjectIdentitySplit, err)
	} else if !strings.Contains(err.Error(), filepath.Join(projects, "key-a")) {
		t.Fatalf("error does not name the existing store: %v", err)
	}
	if _, err := os.Stat(filepath.Join(duplicate, "project.json")); !os.IsNotExist(err) {
		t.Fatalf("guard left a second project.json behind: %v", err)
	}

	otherRoot := filepath.Join(base, "other")
	mustMkdir(t, otherRoot)
	otherMeta := memory.ProjectMeta{Root: otherRoot, Name: "other", Slug: "other"}
	other := memory.NewStore(memory.Options{
		UserDir:    t.TempDir(),
		ProjectDir: filepath.Join(projects, "key-c"),
		Meta:       otherMeta,
	})
	if created, err := other.EnsureProject(otherMeta); err != nil || !created {
		t.Fatalf("a distinct root was rejected: %v, %v", created, err)
	}
}

func TestClaimRejectsDirectoryRecordedForAnotherRoot(t *testing.T) {
	base := t.TempDir()
	rootA := filepath.Join(base, "a")
	rootB := filepath.Join(base, "b")
	mustMkdir(t, rootA)
	mustMkdir(t, rootB)
	projects := filepath.Join(base, "projects")
	dir := filepath.Join(projects, "key")

	metaA := memory.ProjectMeta{Root: rootA, Name: "a", Slug: "a"}
	first := memory.NewStore(memory.Options{UserDir: t.TempDir(), ProjectDir: dir, Meta: metaA})
	if _, err := first.EnsureProject(metaA); err != nil {
		t.Fatalf("record root A: %v", err)
	}

	metaB := memory.ProjectMeta{Root: rootB, Name: "b", Slug: "b"}
	second := memory.NewStore(memory.Options{UserDir: t.TempDir(), ProjectDir: dir, Meta: metaB})
	_, err := second.AppendFact(memory.Fact{
		Name: "wrong-root", Description: "wrong root fact", Type: memory.FactTypeProject, Body: "body",
	})
	if code := memory.CodeOf(err); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("code = %s, want %s (%v)", code, memory.CodeProjectIdentitySplit, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wrong-root.md")); !os.IsNotExist(err) {
		t.Fatalf("a mismatched root still wrote a fact: %v", err)
	}
}

func TestPingReportsProjectIdentitySplit(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	mustMkdir(t, root)
	projects := filepath.Join(base, "projects")
	meta := memory.ProjectMeta{Root: root, Name: "workspace", Slug: "workspace"}
	primary := memory.NewStore(memory.Options{
		UserDir:    t.TempDir(),
		ProjectDir: filepath.Join(projects, "key-a"),
		Meta:       meta,
	})
	if _, err := primary.EnsureProject(meta); err != nil {
		t.Fatalf("primary EnsureProject: %v", err)
	}

	duplicate := filepath.Join(projects, "key-b")
	second := memory.NewStore(memory.Options{UserDir: t.TempDir(), ProjectDir: duplicate, Meta: meta})
	if code := memory.CodeOf(second.Ping()); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("Ping code = %s, want %s", code, memory.CodeProjectIdentitySplit)
	}
	if _, err := os.Stat(filepath.Join(duplicate, "project.json")); !os.IsNotExist(err) {
		t.Fatalf("Ping created project.json in the split directory: %v", err)
	}
}

func TestAppendFactRefusesSplitStoreWithoutWriting(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	mustMkdir(t, root)
	projects := filepath.Join(base, "projects")
	meta := memory.ProjectMeta{Root: root, Name: "workspace", Slug: "workspace"}
	primary := memory.NewStore(memory.Options{
		UserDir:    t.TempDir(),
		ProjectDir: filepath.Join(projects, "key-a"),
		Meta:       meta,
	})
	if _, err := primary.EnsureProject(meta); err != nil {
		t.Fatalf("primary EnsureProject: %v", err)
	}

	duplicate := filepath.Join(projects, "key-b")
	second := memory.NewStore(memory.Options{UserDir: t.TempDir(), ProjectDir: duplicate, Meta: meta})
	_, err := second.AppendFact(memory.Fact{
		Name: "split", Description: "split fact", Type: memory.FactTypeProject, Body: "body",
	})
	if code := memory.CodeOf(err); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("code = %s, want %s (%v)", code, memory.CodeProjectIdentitySplit, err)
	}
	entries, readErr := os.ReadDir(duplicate)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("read split directory: %v", readErr)
	}
	if len(entries) > 0 {
		t.Fatalf("a refused write left %d entries in the split directory", len(entries))
	}
}

func TestFindProjectSplits(t *testing.T) {
	base := t.TempDir()
	projects := filepath.Join(base, "projects")
	rootA := filepath.Join(base, "a")
	rootB := filepath.Join(base, "b")
	mustMkdir(t, rootA)
	mustMkdir(t, rootB)
	record := func(key, root string) {
		dir := filepath.Join(projects, key)
		mustMkdir(t, dir)
		raw := fmt.Sprintf("{\"root\":%q,\"name\":%q,\"slug\":%q}", root, key, key)
		if err := os.WriteFile(memory.ProjectMetaFile(dir), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	record("key-a", rootA)
	record("key-b", rootA)
	record("key-c", rootB)

	splits, unreadable, err := memory.FindProjectSplits(projects)
	if err != nil {
		t.Fatal(err)
	}
	if len(unreadable) != 0 {
		t.Fatalf("unreadable = %v", unreadable)
	}
	if len(splits) != 1 {
		t.Fatalf("splits = %+v, want one group", splits)
	}
	if splits[0].Root != rootA || len(splits[0].Dirs) != 2 {
		t.Fatalf("split = %+v, want both key-a and key-b", splits[0])
	}
	if filepath.Base(splits[0].Dirs[0]) != "key-a" || filepath.Base(splits[0].Dirs[1]) != "key-b" {
		t.Fatalf("dirs = %+v", splits[0].Dirs)
	}
}

func TestFindProjectSplitsIgnoresAHealthyStore(t *testing.T) {
	base := t.TempDir()
	projects := filepath.Join(base, "projects")
	mustMkdir(t, projects)
	if splits, unreadable, err := memory.FindProjectSplits(projects); err != nil || len(splits) != 0 || len(unreadable) != 0 {
		t.Fatalf("splits = %+v, unreadable = %v (%v), want none", splits, unreadable, err)
	}
	if splits, unreadable, err := memory.FindProjectSplits(filepath.Join(base, "absent")); err != nil || len(splits) != 0 || len(unreadable) != 0 {
		t.Fatalf("absent dir = %+v, %v (%v), want none", splits, unreadable, err)
	}
	corrupt := filepath.Join(projects, "key-bad")
	mustMkdir(t, corrupt)
	if err := os.WriteFile(memory.ProjectMetaFile(corrupt), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, unreadable, err := memory.FindProjectSplits(projects); err != nil || len(unreadable) != 1 {
		t.Fatalf("unreadable = %v (%v), want the corrupt directory", unreadable, err)
	}
}

func TestReadProjectMetaFile(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := memory.ReadProjectMetaFile(dir); err != nil || ok {
		t.Fatalf("absent meta = ok %v, err %v", ok, err)
	}
	raw := fmt.Sprintf("{\"root\":%q,\"name\":\"p\",\"slug\":\"p\"}", dir)
	if err := os.WriteFile(memory.ProjectMetaFile(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := memory.ReadProjectMetaFile(dir)
	if err != nil || !ok || meta.Root != dir {
		t.Fatalf("meta = %+v, ok %v, err %v", meta, ok, err)
	}
}
