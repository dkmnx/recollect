// repair.go — re-dating facts whose captured-on value came from a clock that
// never set a timestamp. The repair is planned first so a caller can show the
// list, and every rewritten file is copied to the project archive so the
// change can be undone by hand.

package memory

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ObservationRepair is one fact whose capturedOn is not a real observation,
// with the date the journal or the file time supports.
type ObservationRepair struct {
	Key    string `json:"key"`
	Old    string `json:"old"`
	New    string `json:"new"`
	Source string `json:"source"`
}

// repairBackupDir is the archive directory holding the pre-repair bytes.
const repairBackupDir = "captured-on-backup"

// PlanObservationRepairs lists the facts whose capturedOn is not a valid
// observation date. The journal's last upsert for the key supplies the date,
// and the file time supplies it when the journal has none. The plan writes
// nothing.
func (s *Store) PlanObservationRepairs() ([]ObservationRepair, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := s.listFactFilesLocked()
	if err != nil {
		return nil, err
	}
	journal := s.journalTimesLocked()
	var repairs []ObservationRepair
	for _, file := range files {
		fact := ParseFact(file.raw)
		if validCapturedOn(fact.CapturedOn) {
			continue
		}
		date, source := "", ""
		if at, ok := journal[fact.Name]; ok {
			date, source = at.Format(time.DateOnly), "journal"
		} else if !file.mod.IsZero() {
			date, source = file.mod.Format(time.DateOnly), "file-time"
		}
		if date == "" || date == fact.CapturedOn {
			continue
		}
		repairs = append(repairs, ObservationRepair{
			Key:    fact.Name,
			Old:    fact.CapturedOn,
			New:    date,
			Source: source,
		})
	}
	sort.Slice(repairs, func(i, j int) bool { return repairs[i].Key < repairs[j].Key })
	return repairs, nil
}

// ApplyObservationRepairs rewrites the planned facts, skipping any whose date
// changed since the plan was made. It copies every original file under the
// project archive, records an undo list, and regenerates the index once. It
// returns how many facts changed.
func (s *Store) ApplyObservationRepairs(repairs []ObservationRepair) (int, error) {
	if len(repairs) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	files, err := s.listFactFilesLocked()
	if err != nil {
		return 0, err
	}
	byName := make(map[string]factFile, len(files))
	for _, file := range files {
		byName[ParseFact(file.raw).Name] = file
	}
	backupDir := filepath.Join(ArchiveDir(s.projectDir), s.now().Format(time.DateOnly), repairBackupDir)
	applied := make([]ObservationRepair, 0, len(repairs))
	for _, repair := range repairs {
		file, ok := byName[repair.Key]
		if !ok {
			continue
		}
		fact := ParseFact(file.raw)
		if fact.CapturedOn != repair.Old {
			continue
		}
		if err := s.writeLocked(filepath.Join(backupDir, filepath.FromSlash(file.rel)), file.raw); err != nil {
			return len(applied), err
		}
		fact.CapturedOn = repair.New
		fact.relPath = file.rel
		if err := s.writeFactFileLocked(fact); err != nil {
			return len(applied), err
		}
		applied = append(applied, repair)
	}
	if len(applied) == 0 {
		return 0, nil
	}
	if err := s.regenerateIndexLocked(); err != nil {
		return len(applied), err
	}
	undo, err := json.MarshalIndent(applied, "", "  ")
	if err != nil {
		return len(applied), Errorf(CodeIO, "encode undo list: %v", err)
	}
	if err := s.writeLocked(filepath.Join(backupDir, "undo.json"), string(undo)+"\n"); err != nil {
		return len(applied), err
	}
	return len(applied), nil
}

// journalTimesLocked maps each fact key to its last journaled upsert time.
// Callers hold the lock.
func (s *Store) journalTimesLocked() map[string]time.Time {
	times := map[string]time.Time{}
	raw, err := readMemoryFile(JournalFile(s.projectDir))
	if err != nil || raw == "" {
		return times
	}
	for _, line := range splitJournalLines(raw) {
		entry, err := decodeJournalLine(line)
		if err != nil || entry.Op != "upsert" || entry.Key == "" || entry.TS.IsZero() {
			continue
		}
		times[entry.Key] = entry.TS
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
