package engine_test

// audit: behavior an append into a directory whose root already has a store
// fails before a fact file, index, or intent lands.
// audit: regression the store-level guard was bypassed by the engine's own
// atomic writes, so a refused append left a fact and a replayable intent.
// audit: coverage gap no test drove a split through the engine write path.
// audit: seam none; tests use the public engine and memory APIs over real
// directories laid out as agentDir/projects/<key>. Engine scaffolding such
// as .engine/schema may exist after a refusal; the invariant covers facts,
// the index, project.json, and replayable intents.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dkmnx/recollect/internal/engine"
	"github.com/dkmnx/recollect/internal/memory"
)

func TestAppendRefusesSplitStoreBeforeWriting(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	projects := filepath.Join(base, "projects")
	primaryDir := filepath.Join(projects, "key-a")
	duplicateDir := filepath.Join(projects, "key-b")
	userDir := filepath.Join(base, "user")
	for _, dir := range []string{root, primaryDir, duplicateDir, userDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := memory.ProjectMeta{Root: root, Name: "workspace", Slug: "workspace"}

	primary := memory.NewStore(memory.Options{UserDir: userDir, ProjectDir: primaryDir, Meta: meta})
	if _, err := primary.EnsureProject(meta); err != nil {
		t.Fatalf("primary EnsureProject: %v", err)
	}

	store := memory.NewStore(memory.Options{UserDir: userDir, ProjectDir: duplicateDir, Meta: meta})
	eng := engine.Open(engine.Config{
		Store:       store,
		ProjectDir:  duplicateDir,
		UserDir:     userDir,
		LockTimeout: 2 * time.Second,
	})
	_, err := eng.AppendFact(engine.AppendRequest{
		RequestID:   "split-1",
		Description: "split fact",
		Body:        "split body",
	})
	if code := memory.CodeOf(err); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("code = %s, want %s (%v)", code, memory.CodeProjectIdentitySplit, err)
	}

	if _, err := os.Stat(memory.ProjectMetaFile(duplicateDir)); !os.IsNotExist(err) {
		t.Fatalf("refused append wrote project.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(duplicateDir, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("refused append wrote the index: %v", err)
	}
	entries, err := os.ReadDir(duplicateDir)
	if err != nil {
		t.Fatalf("read duplicate dir: %v", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".md") {
			t.Fatalf("refused append left a fact file: %s", entry.Name())
		}
	}
	pending, err := filepath.Glob(filepath.Join(duplicateDir, ".engine", "tx", "*.intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) > 0 {
		t.Fatalf("refused append left %d replayable intents", len(pending))
	}
}

func TestBuiltEngineStoreCarriesConfiguredRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "workspace")
	projects := filepath.Join(base, "projects")
	primaryDir := filepath.Join(projects, "key-a")
	duplicateDir := filepath.Join(projects, "key-b")
	userDir := filepath.Join(base, "user")
	for _, dir := range []string{root, primaryDir, duplicateDir, userDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := memory.ProjectMeta{Root: root, Name: "workspace", Slug: "workspace"}
	primary := memory.NewStore(memory.Options{UserDir: userDir, ProjectDir: primaryDir, Meta: meta})
	if _, err := primary.EnsureProject(meta); err != nil {
		t.Fatalf("primary EnsureProject: %v", err)
	}

	// No Store in the config: the engine builds one and must still carry the
	// identity that lets the guard run.
	eng := engine.Open(engine.Config{
		ProjectDir:  duplicateDir,
		UserDir:     userDir,
		Root:        root,
		LockTimeout: 2 * time.Second,
	})
	_, err := eng.AppendFact(engine.AppendRequest{
		RequestID:   "built-split-1",
		Description: "built split fact",
		Body:        "built split body",
	})
	if code := memory.CodeOf(err); code != memory.CodeProjectIdentitySplit {
		t.Fatalf("code = %s, want %s (%v)", code, memory.CodeProjectIdentitySplit, err)
	}
}
