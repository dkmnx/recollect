package memory_test

// audit: behavior a captured-on repair re-dates facts whose recorded value is
// not a real observation, using the journal first and the file time second,
// and rewrites only the one frontmatter line.
// audit: regression facts written by an unset host clock keep a 1970-01-01
// claim; a repair must not touch a hand-written note, a body that looks like
// the field, or a fact whose date is already real.
// audit: coverage gap no repair path existed; nothing checked backup bytes,
// the undo list, duplicate names across topics, or a stale plan.
// audit: seam none; tests drive PlanObservationRepairs and
// ApplyObservationRepairs over a real project directory.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dkmnx/recollect/internal/memory"
)

const epochFact = "---\nname: %s\ndescription: %s\ncapturedOn: 1970-01-01\nextraKey: keep-me\nmetadata:\n  type: project\n  node_type: memory\n---\n\nbody of %s\n"

func writeEpochFact(t *testing.T, dir, rel, name, description string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(epochFact, name, description, name)), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPlanObservationRepairsUsesJournalThenFileTime(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	journalPath := writeEpochFact(t, projectDir, "journal-fact.md", "journal-fact", "journal dated fact")
	mtimePath := writeEpochFact(t, projectDir, "mtime-fact.md", "mtime-fact", "mtime dated fact")
	mod := time.Date(2026, 9, 30, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(mtimePath, mod, mod); err != nil {
		t.Fatal(err)
	}
	journal := `{"ts":"2026-10-05T13:00:00+08:00","op":"upsert","key":"journal-fact","new":"journal dated fact"}` + "\n"
	if err := os.WriteFile(memory.JournalFile(projectDir), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendFact(memory.Fact{Name: "current-fact", Description: "current fact", Type: memory.FactTypeProject, Body: "current body"}); err != nil {
		t.Fatal(err)
	}
	originalJournal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("plan = %+v, want 2 repairs", plan)
	}
	if plan[0].Path != "journal-fact.md" || plan[0].New != "2026-10-05" || plan[0].Source != "journal" {
		t.Fatalf("journal repair = %+v", plan[0])
	}
	if plan[1].Path != "mtime-fact.md" || plan[1].New != "2026-09-30" || plan[1].Source != "file-time" {
		t.Fatalf("mtime repair = %+v", plan[1])
	}
	if plan[0].Old != "1970-01-01" {
		t.Fatalf("old date = %q", plan[0].Old)
	}

	applied, err := store.ApplyObservationRepairs(plan)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 2 {
		t.Fatalf("applied = %d, want 2", applied)
	}
	for key, want := range map[string]string{"journal-fact": "2026-10-05", "mtime-fact": "2026-09-30"} {
		fact, err := store.ReadFact(key)
		if err != nil {
			t.Fatal(err)
		}
		if fact.CapturedOn != want {
			t.Fatalf("%s capturedOn = %q, want %q", key, fact.CapturedOn, want)
		}
	}
	current, err := store.ReadFact("current-fact")
	if err != nil {
		t.Fatal(err)
	}
	if current.CapturedOn == "1970-01-01" || current.CapturedOn == "" {
		t.Fatalf("current fact was not preserved: %q", current.CapturedOn)
	}
	updated, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "extraKey: keep-me") {
		t.Fatalf("frontmatter key was dropped: %q", updated)
	}

	runDir := filepath.Join(projectDir, ".engine", "repair", "run-1")
	backup, err := os.ReadFile(filepath.Join(runDir, "journal-fact.md"))
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if string(backup) != string(originalJournal) {
		t.Fatalf("backup bytes differ from the original")
	}
	undo, err := os.ReadFile(filepath.Join(runDir, "undo.jsonl"))
	if err != nil {
		t.Fatalf("undo list: %v", err)
	}
	if !strings.Contains(string(undo), `"path":"journal-fact.md"`) || !strings.Contains(string(undo), `"path":"mtime-fact.md"`) {
		t.Fatalf("undo list = %q", undo)
	}

	again, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second plan = %+v, want no repairs", again)
	}
}

func TestPlanObservationRepairsLeavesHandWrittenNotesAlone(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	notePath := filepath.Join(projectDir, "Guide.md")
	note := "# Guide\nold body\n\ncapturedOn: 1970-01-01 in the body\n"
	if err := os.WriteFile(notePath, []byte(note), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendFact(memory.Fact{Name: "real-fact", Description: "real fact", Type: memory.FactTypeProject, Body: "real body"}); err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 0 {
		t.Fatalf("plan = %+v, want no repairs for a note without frontmatter", plan)
	}
	if applied, err := store.ApplyObservationRepairs(plan); err != nil || applied != 0 {
		t.Fatalf("apply = %d (%v)", applied, err)
	}
	raw, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != note {
		t.Fatalf("note changed: %q", raw)
	}
}

func TestApplyObservationRepairsHandlesDuplicateNamesByPath(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	rootPath := writeEpochFact(t, projectDir, "dup.md", "dup", "root duplicate")
	topicPath := writeEpochFact(t, projectDir, "topics/triage/dup.md", "dup", "topic duplicate")

	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 || plan[0].Path == plan[1].Path {
		t.Fatalf("plan = %+v, want one entry per file", plan)
	}
	if plan[1].Path != "topics/triage/dup.md" {
		t.Fatalf("path = %q, want slash-separated", plan[1].Path)
	}
	applied, err := store.ApplyObservationRepairs(plan)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 2 {
		t.Fatalf("applied = %d, want 2", applied)
	}
	for _, path := range []string{rootPath, topicPath} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "capturedOn: 1970-01-01") {
			t.Fatalf("%s still carries the epoch date", path)
		}
	}
}

func TestPlanObservationRepairsIgnoresAnEpochJournalTime(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	path := writeEpochFact(t, projectDir, "stale-journal.md", "stale-journal", "stale journal fact")
	mod := time.Date(2026, 9, 29, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	journal := `{"ts":"1970-01-01T00:00:00Z","op":"upsert","key":"stale-journal"}` + "\n"
	if err := os.WriteFile(memory.JournalFile(projectDir), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || plan[0].Source != "file-time" || plan[0].New != "2026-09-29" {
		t.Fatalf("plan = %+v, want the file time fallback", plan)
	}
}

func TestApplyObservationRepairsSkipsAStalePlan(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	writeEpochFact(t, projectDir, "stale-fact.md", "stale-fact", "stale fact")

	plan, err := store.PlanObservationRepairs()
	if err != nil || len(plan) != 1 {
		t.Fatalf("plan = %+v (%v)", plan, err)
	}
	path := filepath.Join(projectDir, "stale-fact.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), "capturedOn: 1970-01-01", "capturedOn: 2026-11-01", 1)
	if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}

	applied, err := store.ApplyObservationRepairs(plan)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 0 {
		t.Fatalf("applied = %d, want 0 for a stale plan", applied)
	}
	fact, err := store.ReadFact("stale-fact")
	if err != nil {
		t.Fatal(err)
	}
	if fact.CapturedOn != "2026-11-01" {
		t.Fatalf("capturedOn = %q, want the newer value", fact.CapturedOn)
	}
}

func TestPlanObservationRepairsReadsTheRotatedJournal(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	writeEpochFact(t, projectDir, "rotated.md", "rotated", "rotated journal fact")
	prev := `{"ts":"2026-10-04T09:00:00+08:00","op":"upsert","key":"rotated"}` + "\n"
	if err := os.WriteFile(filepath.Join(projectDir, "journal.prev.jsonl"), []byte(prev), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || plan[0].Source != "journal" || plan[0].New != "2026-10-04" {
		t.Fatalf("plan = %+v, want the rotated journal date", plan)
	}
}

func TestApplyObservationRepairsReportsABlockedBackup(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	path := writeEpochFact(t, projectDir, "blocked.md", "blocked", "blocked fact")
	// A file where the repair state directory belongs blocks every backup.
	if err := os.WriteFile(filepath.Join(projectDir, ".engine"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanObservationRepairs()
	if err != nil || len(plan) != 1 {
		t.Fatalf("plan = %+v (%v)", plan, err)
	}
	applied, err := store.ApplyObservationRepairs(plan)
	if err == nil {
		t.Fatal("want an error when the backup cannot be written")
	}
	if applied != 0 {
		t.Fatalf("applied = %d, want 0", applied)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "capturedOn: 1970-01-01") {
		t.Fatalf("fact changed without a backup: %q", raw)
	}
}

func TestSkipMigrationLeavesALegacyTreeAlone(t *testing.T) {
	projectDir := t.TempDir()
	legacyProject(t, projectDir)
	before, err := os.ReadFile(filepath.Join(projectDir, "MEMORY.md"))
	if err != nil {
		t.Fatal(err)
	}
	store := memory.NewStore(memory.Options{
		UserDir:       t.TempDir(),
		ProjectDir:    projectDir,
		Meta:          memory.ProjectMeta{Root: projectDir},
		SkipMigration: true,
	})
	if store.MigrateError() != nil {
		t.Fatalf("migrate error: %v", store.MigrateError())
	}
	after, err := os.ReadFile(filepath.Join(projectDir, "MEMORY.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("legacy tree changed during construction")
	}
}

func TestApplyObservationRepairsHandlesFrontmatterVariants(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	bomPath := filepath.Join(projectDir, "bom.md")
	bom := "\ufeff---\r\nname: bom\r\ndescription: bom fact\r\ncapturedOn:  1970-01-01\r\nmetadata:\r\n  type: project\r\n---\r\nbody\r\n"
	if err := os.WriteFile(bomPath, []byte(bom), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedPath := filepath.Join(projectDir, "nested.md")
	nested := "---\nname: nested\ndescription: nested fact\nmetadata:\n  capturedOn: 1970-01-01\n  type: project\n---\nbody\n"
	if err := os.WriteFile(nestedPath, []byte(nested), 0o644); err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("plan = %+v, want both variants", plan)
	}
	if applied, err := store.ApplyObservationRepairs(plan); err != nil || applied != 2 {
		t.Fatalf("apply = %d (%v)", applied, err)
	}

	gotBOM, err := os.ReadFile(bomPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(gotBOM), "\ufeff---\r\n") || !strings.Contains(string(gotBOM), "capturedOn: 2026-") {
		t.Fatalf("BOM or CRLF lost: %q", gotBOM)
	}
	gotNested, err := os.ReadFile(nestedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotNested), "  capturedOn: 2026-") || !strings.Contains(string(gotNested), "  type: project") {
		t.Fatalf("nested metadata lost: %q", gotNested)
	}
	fact, err := store.ReadFact("nested")
	if err != nil {
		t.Fatal(err)
	}
	if fact.Type != memory.FactTypeProject {
		t.Fatalf("type = %q, want the metadata type preserved", fact.Type)
	}
}

func TestApplyObservationRepairsRejectsAPathOutsideTheProject(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	outside := filepath.Join(filepath.Dir(projectDir), "escape.md")
	applied, err := store.ApplyObservationRepairs([]memory.ObservationRepair{{
		Path: "../escape.md", Old: "1970-01-01", New: "2026-01-01",
	}})
	if err == nil {
		t.Fatal("want a containment error")
	}
	if applied != 0 {
		t.Fatalf("applied = %d, want 0", applied)
	}
	if _, statErr := os.Stat(outside); !os.IsNotExist(statErr) {
		t.Fatalf("a file outside the project was touched: %v", statErr)
	}
}

func TestApplyObservationRepairsRegeneratesTheIndexOfAPartialRun(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	first := writeEpochFact(t, projectDir, "a-first.md", "a-first", "first fact")
	second := writeEpochFact(t, projectDir, "b-second.md", "b-second", "second fact")
	plan, err := store.PlanObservationRepairs()
	if err != nil || len(plan) != 2 {
		t.Fatalf("plan = %+v (%v)", plan, err)
	}
	// Break the second file after planning so the run fails mid-way.
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(second, 0o755); err != nil {
		t.Fatal(err)
	}
	applied, err := store.ApplyObservationRepairs(plan)
	if err == nil {
		t.Fatal("want an error for the unreadable second fact")
	}
	if applied != 1 {
		t.Fatalf("applied = %d, want 1", applied)
	}
	raw, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "capturedOn: 1970-01-01") {
		t.Fatalf("first fact was not repaired: %q", raw)
	}
	index, err := store.ReadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(index, "a-first") {
		t.Fatalf("index was not rebuilt: %q", index)
	}
}

func TestPlanObservationRepairsSkipsAPre2000Mtime(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	path := writeEpochFact(t, projectDir, "ancient.md", "ancient", "ancient fact")
	old := time.Date(1980, 1, 1, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 0 {
		t.Fatalf("plan = %+v, want no repair from a pre-2000 file time", plan)
	}
}
