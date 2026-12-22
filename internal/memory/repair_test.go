package memory_test

// audit: behavior a captured-on repair re-dates facts whose recorded value is
// not a real observation, using the journal first and the file time second.
// audit: regression facts written by an unset host clock keep a 1970-01-01
// claim, and a repair must not touch a fact that already has a real date.
// audit: coverage gap no repair path existed; nothing checked backups,
// idempotence, or a stale plan.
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

const epochFact = "---\nname: %s\ndescription: %s\ncapturedOn: 1970-01-01\nmetadata:\n  type: project\n  node_type: memory\n---\n\nbody of %s\n"

func writeEpochFact(t *testing.T, dir, name, description string, mod time.Time) {
	t.Helper()
	path := filepath.Join(dir, name+".md")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(epochFact, name, description, name)), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanObservationRepairsUsesJournalThenFileTime(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	writeEpochFact(t, projectDir, "journal-fact", "journal dated fact", time.Time{})
	writeEpochFact(t, projectDir, "mtime-fact", "mtime dated fact", time.Time{})
	mod := time.Date(2026, 9, 30, 12, 0, 0, 0, time.Local)
	if err := os.Chtimes(filepath.Join(projectDir, "mtime-fact.md"), mod, mod); err != nil {
		t.Fatal(err)
	}
	journal := `{"ts":"2026-10-05T13:00:00+08:00","op":"upsert","key":"journal-fact","new":"journal dated fact"}` + "\n"
	if err := os.WriteFile(memory.JournalFile(projectDir), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendFact(memory.Fact{Name: "current-fact", Description: "current fact", Type: memory.FactTypeProject, Body: "current body"}); err != nil {
		t.Fatal(err)
	}

	plan, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("plan = %+v, want 2 repairs", plan)
	}
	if plan[0].Key != "journal-fact" || plan[0].New != "2026-10-05" || plan[0].Source != "journal" {
		t.Fatalf("journal repair = %+v", plan[0])
	}
	if plan[1].Key != "mtime-fact" || plan[1].New != "2026-09-30" || plan[1].Source != "file-time" {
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

	backupDir := filepath.Join(memory.ArchiveDir(projectDir), deterministicNow.Format(time.DateOnly), "captured-on-backup")
	for _, name := range []string{"journal-fact.md", "mtime-fact.md"} {
		if _, err := os.Stat(filepath.Join(backupDir, name)); err != nil {
			t.Fatalf("backup %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(backupDir, "undo.json")); err != nil {
		t.Fatalf("undo list: %v", err)
	}

	again, err := store.PlanObservationRepairs()
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second plan = %+v, want no repairs", again)
	}
}

func TestApplyObservationRepairsSkipsAStalePlan(t *testing.T) {
	store, _, projectDir := newTestStore(t, memory.Limits{})
	writeEpochFact(t, projectDir, "stale-fact", "stale fact", time.Time{})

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
