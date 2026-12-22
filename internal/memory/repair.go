// repair.go — re-dating facts whose captured-on value came from a clock that
// never set a timestamp. The repair is planned first so a caller can show the
// list, and it rewrites only the one frontmatter line, so hand-edited keys and
// formatting survive. Every original byte lands under the project's private
// repair state before its fact changes.

package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ObservationRepair is one fact whose capturedOn is not a real observation,
// with the date the journal or the file time supports. Path identifies the
// file; two facts can share a name across the root and a topic directory.
type ObservationRepair struct {
	Key    string `json:"key"`
	Path   string `json:"path"`
	Old    string `json:"old"`
	New    string `json:"new"`
	Source string `json:"source"`
}

// Repair state lives beside the jobs under .engine so archive retention never
// deletes the originals.
const (
	repairStateDirName = ".engine"
	repairRunDirName   = "repair"
	repairUndoFile     = "undo.jsonl"
)

// PlanObservationRepairs lists the facts that carry a capturedOn claim which
// is not a valid observation date. The journal's last upsert for the key
// supplies the date, and the file time supplies it when the journal has none.
// A file with no frontmatter claim is not repair material and is skipped. The
// plan writes nothing.
func (s *Store) PlanObservationRepairs() ([]ObservationRepair, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := s.listFactFilesLocked()
	if err != nil {
		return nil, err
	}
	journal := s.journalTimesLocked()
	zone := s.now().Location()
	var repairs []ObservationRepair
	for _, file := range files {
		fact := ParseFact(file.raw)
		if fact.CapturedOn == "" || validCapturedOn(fact.CapturedOn) {
			continue
		}
		date, source := "", ""
		if at, ok := journal[fact.Name]; ok && ValidObservation(at) {
			date, source = at.In(zone).Format(time.DateOnly), "journal"
		} else if ValidObservation(file.mod) {
			date, source = file.mod.In(zone).Format(time.DateOnly), "file-time"
		}
		if date == "" || date == fact.CapturedOn {
			continue
		}
		repairs = append(repairs, ObservationRepair{
			Key:    fact.Name,
			Path:   filepath.ToSlash(file.rel),
			Old:    fact.CapturedOn,
			New:    date,
			Source: source,
		})
	}
	sort.Slice(repairs, func(i, j int) bool { return repairs[i].Path < repairs[j].Path })
	return repairs, nil
}

// ApplyObservationRepairs rewrites the planned facts, skipping any whose date
// changed on disk since the plan was made. It does not append to the change
// journal; the numbered run's undo list is its record. It copies every original under the
// project's private repair state, appends each change to an undo list, and
// regenerates the index once at the end. Callers that share the store with a
// live writer hold the engine's project lock; the store mutex alone only
// orders this process.
func (s *Store) ApplyObservationRepairs(repairs []ObservationRepair) (int, error) {
	if len(repairs) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	runDir, err := s.nextRepairRunLocked()
	if err != nil {
		return 0, err
	}
	applied := make([]ObservationRepair, 0, len(repairs))
	for _, repair := range repairs {
		if repair.Path == "" {
			continue
		}
		rel := filepath.FromSlash(repair.Path)
		target, err := containPath(s.projectDir, rel)
		if err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		backup, err := containPath(runDir, rel)
		if err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		raw, err := readMemoryFile(target)
		if err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		if ParseFact(raw).CapturedOn != repair.Old {
			continue
		}
		next, ok := replaceCapturedOn(raw, repair.Old, repair.New)
		if !ok {
			return len(applied), s.repairAbortedLocked(applied,
				Errorf(CodeFileInvalid, "no capturedOn line to rewrite in %s", repair.Path))
		}
		if err := s.writeLocked(backup, raw); err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		if err := appendRepairUndo(filepath.Join(runDir, repairUndoFile), repair); err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		if err := s.writeLocked(target, next); err != nil {
			return len(applied), s.repairAbortedLocked(applied, err)
		}
		applied = append(applied, repair)
	}
	if len(applied) == 0 {
		return 0, nil
	}
	if err := s.regenerateIndexLocked(); err != nil {
		return len(applied), err
	}
	return len(applied), nil
}

// repairAbortedLocked rebuilds the index for facts that already changed, so a
// later failure cannot leave it stale, then reports the original cause.
func (s *Store) repairAbortedLocked(applied []ObservationRepair, cause error) error {
	if len(applied) > 0 {
		_ = s.regenerateIndexLocked()
	}
	return cause
}

// nextRepairRunLocked returns a fresh run directory. Numbering keeps runs
// apart without trusting a clock that may be the one under repair.
func (s *Store) nextRepairRunLocked() (string, error) {
	base := filepath.Join(s.projectDir, repairStateDirName, repairRunDirName)
	entries, err := os.ReadDir(base)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", Errorf(CodeIO, "read repair state: %v", err)
	}
	next := 1
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(entry.Name(), "run-%d", &n); err == nil && n >= next {
			next = n + 1
		}
	}
	return filepath.Join(base, fmt.Sprintf("run-%d", next)), nil
}

// journalTimesLocked maps each fact key to its last journaled upsert time.
// Both journal generations are read, newest last, so a rotation does not hide
// a key. Callers hold the lock.
func (s *Store) journalTimesLocked() map[string]time.Time {
	times := map[string]time.Time{}
	for _, path := range []string{
		filepath.Join(s.projectDir, journalPrevFile),
		JournalFile(s.projectDir),
	} {
		raw, err := readMemoryFile(path)
		if err != nil || raw == "" {
			continue
		}
		for _, line := range splitJournalLines(raw) {
			entry, err := decodeJournalLine(line)
			if err != nil || entry.Op != "upsert" || entry.Key == "" || !ValidObservation(entry.TS) {
				continue
			}
			times[entry.Key] = entry.TS
		}
	}
	return times
}

// splitJournalLines returns the trimmed non-empty journal lines.
func splitJournalLines(raw string) []string {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// validCapturedOn reports whether a recorded date is a real observation.
func validCapturedOn(value string) bool {
	if value == "" {
		return false
	}
	at, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return false
	}
	return ValidObservation(at)
}

// replaceCapturedOn rewrites the one frontmatter line, keeping every other
// byte: the BOM, the indentation of a line inside metadata, and the line
// ending. A body line that looks like the field is never touched.
func replaceCapturedOn(raw, old, new string) (string, bool) {
	content, bom := raw, ""
	if strings.HasPrefix(content, "\ufeff") {
		bom, content = content[:3], content[3:]
	}
	lines := strings.SplitAfter(content, "\n")
	start := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == "---" {
			start = i
		}
		break
	}
	if start < 0 {
		return raw, false
	}
	for i := start + 1; i < len(lines); i++ {
		body := strings.TrimRight(lines[i], "\r\n")
		trimmed := strings.TrimSpace(body)
		if trimmed == "---" || trimmed == "..." {
			return raw, false
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(key) != "capturedOn" || strings.TrimSpace(value) != old {
			continue
		}
		indent := body[:len(body)-len(strings.TrimLeft(body, " \t"))]
		lines[i] = indent + "capturedOn: " + new + lines[i][len(body):]
		return bom + strings.Join(lines, ""), true
	}
	return raw, false
}

// appendRepairUndo records one planned change before its fact is rewritten,
// so an interrupted run still names the file and its backup.
func appendRepairUndo(path string, repair ObservationRepair) error {
	line, err := json.Marshal(repair)
	if err != nil {
		return Errorf(CodeIO, "encode undo entry: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Errorf(CodeIO, "create %s: %v", filepath.Dir(path), err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return Errorf(CodeIO, "open undo list: %v", err)
	}
	defer file.Close()
	if _, err := file.WriteString(string(line) + "\n"); err != nil {
		return Errorf(CodeIO, "write undo list: %v", err)
	}
	return nil
}
