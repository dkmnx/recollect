package engine

import (
	"fmt"
	"github.com/dkmnx/recollect/internal/memory"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (e *Engine) factRel(name string) (string, error) {
	fact, err := e.store.ReadFact(name)
	if err != nil {
		if memory.CodeOf(err) == memory.CodeFactNotFound {
			return "", fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		return "", err
	}
	return fact.RelPath(), nil
}

// seedDerivedDescription fills the description the store derives from the body
// for a bare fact file, so an edit or move keeps the index hook it already has.
func (e *Engine) seedDerivedDescription(fact *memory.Fact) {
	if strings.TrimSpace(fact.Description) != "" {
		return
	}
	if line := memory.FirstNonEmptyLine(fact.Body); line != "" {
		fact.Description = memory.CollapseLine(line)
	}
}

func (e *Engine) commit(scope Scope, id, op, name, rel, before string, content []byte, result receiptRecord) error {
	return e.commitMove(scope, id, op, name, rel, "", before, content, result)
}

func (e *Engine) commitMove(scope Scope, id, op, name, rel, moveFrom, before string, content []byte, result receiptRecord) error {
	if scopeOrProject(scope) == ScopeProject {
		if err := e.store.ClaimProject(); err != nil {
			return err
		}
	}
	after := ""
	if content != nil {
		after = string(hashRevision(rel, content))
	} else {
		content = []byte{}
	}
	intent := intentRecord{
		ID:       id,
		Scope:    string(scope),
		Op:       op,
		Name:     name,
		Path:     rel,
		MoveFrom: moveFrom,
		Before:   before,
		After:    after,
		Content:  string(content),
		Result:   result,
	}
	if err := writeAtomic(e.txPath(scope, id), mustJSON(intent)); err != nil {
		return err
	}
	if err := e.applyIntent(intent); err != nil {
		return err
	}
	if err := e.writeReceipt(scope, result); err != nil {
		return err
	}
	return os.Remove(e.txPath(scope, id))
}

func appendPayload(scope Scope, req AppendRequest) string {
	parts := []string{string(scope), req.Name, req.Description, req.Body, req.Reason}
	if req.Fact != nil {
		parts = append(parts,
			req.Fact.Type, req.Fact.Scene, req.Fact.Path, strings.Join(req.Fact.Links, ","),
			req.Fact.Description, req.Fact.Body,
		)
	}
	return payloadHash(parts...)
}

func correctPayload(scope Scope, req CorrectRequest) string {
	parts := []string{
		string(scope), req.Name, req.Description, req.Body, string(req.Expected),
	}
	if req.Edit != nil {
		parts = append(parts, req.Edit.Old, req.Edit.New, fmt.Sprintf("%t", req.Edit.ReplaceAll))
	}
	return payloadHash(parts...)
}

func checkContent(description, body string) error {
	if (strings.TrimSpace(description) != "" && memory.IsFullyPrivate(description)) ||
		(strings.TrimSpace(body) != "" && memory.IsFullyPrivate(body)) {
		return fmt.Errorf("engine: memory content is fully private")
	}
	return nil
}

// AppendFact adds one fact. A retry with the same RequestID returns the
// recorded result without writing again.
func (e *Engine) AppendFact(req AppendRequest) (AppendResult, error) {
	var out AppendResult
	if strings.TrimSpace(req.RequestID) == "" {
		return out, fmt.Errorf("engine: append requires a request id")
	}
	scope := scopeOrProject(req.Scope)
	if scope == ScopeProject && strings.TrimSpace(req.Description) == "" {
		return out, fmt.Errorf("engine: fact description is required")
	}
	if scope == ScopeUser && strings.TrimSpace(req.Reason) == "" {
		return out, ErrReasonRequired
	}
	if err := checkContent(req.Description, req.Body); err != nil {
		return out, err
	}
	key := req.Name
	if strings.TrimSpace(key) == "" {
		key = req.Description
	}
	payload := appendPayload(scope, req)
	err := e.withLock(scope, func() error {
		if receipt, ok, err := e.checkedReceipt(scope, req.RequestID, "append", key, payload); err != nil {
			return err
		} else if ok {
			out = AppendResult{RequestID: receipt.RequestID, Name: receipt.Name, Revision: Revision(receipt.Revision)}
			return nil
		}
		if scope == ScopeUser {
			currentData, exists, err := e.readTarget(ScopeUser, "user.md")
			if err != nil {
				return err
			}
			current := string(currentData)
			line := memory.StripPrivateContent(strings.TrimSpace(req.Body))
			if line == "" {
				line = memory.StripPrivateContent(strings.TrimSpace(req.Description))
			}
			reason := memory.StripPrivateContent(strings.TrimSpace(req.Reason))
			addition := "<!-- mem-append-reason: " + reason + " -->\n" + line
			content := addition
			if strings.TrimSpace(current) != "" {
				content = strings.TrimRight(current, " \t\r\n") + "\n" + addition
			}
			rel := "user.md"
			before := ""
			if exists {
				before = string(hashRevision(rel, currentData))
			}
			result := receiptRecord{
				RequestID: req.RequestID,
				Scope:     string(scope),
				Op:        "append",
				Key:       key,
				Payload:   payload,
				Name:      "user",
				Revision:  string(hashRevision(rel, []byte(content))),
			}
			if err := e.commit(scope, req.RequestID, "append", "user", rel, before, []byte(content), result); err != nil {
				return err
			}
			out = AppendResult{RequestID: result.RequestID, Name: result.Name, Revision: Revision(result.Revision)}
			return nil
		}

		facts, err := e.store.ListFacts()
		if err != nil {
			return err
		}
		names := make(map[string]bool, len(facts))
		for _, fact := range facts {
			names[fact.Name] = true
		}
		name := memory.FactSlug(req.Name)
		if name == "" {
			name = memory.FactSlug(req.Description)
		}
		if name == "" {
			name = memory.Fact{Description: req.Description}.FallbackName()
		}
		name = memory.NextKey(names, name)
		if err := memory.ValidateFactName(name); err != nil {
			return err
		}
		rel := name + ".md"
		prepared := memory.Fact{
			Name:        name,
			Description: memory.StripPrivateContent(memory.CollapseLine(req.Description)),
			Type:        memory.FactTypeProject,
			CapturedOn:  time.Now().Format(time.DateOnly),
			Body:        memory.StripPrivateContent(strings.Trim(req.Body, "\n")),
		}
		if req.Fact != nil {
			if err := memory.ValidateFactPath(req.Fact.Path); err != nil {
				return err
			}
			prepared = memory.PrepareForWrite(*req.Fact)
			prepared.Name = name
			if prepared.CapturedOn == "" {
				prepared.CapturedOn = time.Now().Format(time.DateOnly)
			}
			rel = filepath.ToSlash(filepath.Join(prepared.Path, prepared.Name+".md"))
		}
		content := []byte(memory.FormatFact(prepared))
		result := receiptRecord{
			RequestID: req.RequestID,
			Scope:     string(scope),
			Op:        "append",
			Key:       key,
			Payload:   payload,
			Name:      name,
			Revision:  string(hashRevision(rel, content)),
		}
		if err := e.commit(scope, req.RequestID, "append", name, rel, "", content, result); err != nil {
			return err
		}
		out = AppendResult{RequestID: result.RequestID, Name: result.Name, Revision: Revision(result.Revision)}
		return nil
	})
	return out, err
}

// CorrectFact replaces a fact body. An absent revision returns read_required;
// a revision that is not current returns revision_conflict. Neither changes
// stored content.
func (e *Engine) CorrectFact(req CorrectRequest) (FactResult, error) {
	var out FactResult
	if strings.TrimSpace(req.RequestID) == "" {
		return out, fmt.Errorf("engine: correction requires a request id")
	}
	if req.Expected == "" {
		return out, ErrReadRequired
	}
	if err := checkContent(req.Description, req.Body); err != nil {
		return out, err
	}
	scope := scopeOrProject(req.Scope)
	payload := correctPayload(scope, req)
	err := e.withLock(scope, func() error {
		if receipt, ok, err := e.checkedReceipt(scope, req.RequestID, "correct", req.Name, payload); err != nil {
			return err
		} else if ok {
			out = FactResult{RequestID: receipt.RequestID, Name: receipt.Name, Revision: Revision(receipt.Revision)}
			return nil
		}
		rel := "user.md"
		if scope == ScopeProject {
			var err error
			rel, err = e.factRel(req.Name)
			if err != nil {
				return err
			}
		}
		data, exists, err := e.readTarget(scope, rel)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrNotFound, req.Name)
		}
		current := hashRevision(rel, data)
		if current != req.Expected {
			return ErrRevisionConflict
		}
		var content []byte
		if scope == ScopeUser {
			content = []byte(memory.StripPrivateContent(strings.TrimSpace(req.Body)))
		} else {
			fact := memory.ParseFact(string(data))
			if fact.Name == "" {
				fact.Name = memory.FactSlug(req.Name)
			}
			e.seedDerivedDescription(&fact)
			if collapsed := memory.CollapseLine(req.Description); collapsed != "" {
				fact.Description = memory.StripPrivateContent(collapsed)
			}
			switch {
			case req.Edit != nil:
				replacement := memory.StripPrivateContent(req.Edit.New)
				if err := checkContent("", replacement); err != nil {
					return err
				}
				edited, _, err := memory.ApplyEdit(fact.Body, req.Edit.Old, replacement, req.Edit.ReplaceAll)
				if err != nil {
					return err
				}
				fact.Body = edited
			case strings.TrimSpace(req.Body) != "":
				fact.Body = memory.StripPrivateContent(strings.Trim(req.Body, "\n"))
			}
			content = []byte(memory.FormatFact(fact))
		}
		result := receiptRecord{
			RequestID: req.RequestID,
			Scope:     string(scope),
			Op:        "correct",
			Key:       req.Name,
			Payload:   payload,
			Name:      req.Name,
			Revision:  string(hashRevision(rel, content)),
		}
		if err := e.commit(scope, req.RequestID, "correct", req.Name, rel, string(current), content, result); err != nil {
			return err
		}
		out = FactResult{RequestID: result.RequestID, Name: result.Name, Revision: Revision(result.Revision)}
		return nil
	})
	return out, err
}

// DeleteFact removes a fact after a preceding read. It shares the revision
// preconditions of a correction.
func (e *Engine) DeleteFact(req DeleteRequest) error {
	if strings.TrimSpace(req.RequestID) == "" {
		return fmt.Errorf("engine: deletion requires a request id")
	}
	if req.Expected == "" {
		return ErrReadRequired
	}
	scope := scopeOrProject(req.Scope)
	payload := payloadHash(string(scope), req.Name, string(req.Expected))
	return e.withLock(scope, func() error {
		if _, ok, err := e.checkedReceipt(scope, req.RequestID, "delete", req.Name, payload); err != nil {
			return err
		} else if ok {
			return nil
		}
		rel := "user.md"
		if scope == ScopeProject {
			var err error
			rel, err = e.factRel(req.Name)
			if err != nil {
				return err
			}
		}
		data, exists, err := e.readTarget(scope, rel)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrNotFound, req.Name)
		}
		current := hashRevision(rel, data)
		if current != req.Expected {
			return ErrRevisionConflict
		}
		result := receiptRecord{
			RequestID: req.RequestID,
			Scope:     string(scope),
			Op:        "delete",
			Key:       req.Name,
			Payload:   payload,
			Name:      req.Name,
		}
		return e.commit(scope, req.RequestID, "delete", req.Name, rel, string(current), nil, result)
	})
}

// MoveFact moves one project fact into a topic. An absent revision returns
// read_required; a revision that is not current returns revision_conflict.
// Neither changes the stored file.
func (e *Engine) MoveFact(req MoveRequest) (MoveResult, error) {
	var out MoveResult
	if strings.TrimSpace(req.RequestID) == "" {
		return out, fmt.Errorf("engine: move requires a request id")
	}
	if req.Expected == "" {
		return out, ErrReadRequired
	}
	payload := payloadHash("project", req.Name, req.Topic, string(req.Expected))
	err := e.withLock(ScopeProject, func() error {
		if receipt, ok, err := e.checkedReceipt(ScopeProject, req.RequestID, "move", req.Name, payload); err != nil {
			return err
		} else if ok {
			out = MoveResult{RequestID: receipt.RequestID, Name: receipt.Name, Revision: Revision(receipt.Revision)}
			if rel, err := e.factRel(receipt.Name); err == nil {
				if dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." {
					out.Path = dir
				}
			}
			return nil
		}
		sourceRel, err := e.factRel(req.Name)
		if err != nil {
			return err
		}
		data, exists, err := e.readTarget(ScopeProject, sourceRel)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrNotFound, req.Name)
		}
		current := hashRevision(sourceRel, data)
		if current != req.Expected {
			return ErrRevisionConflict
		}
		fact := memory.ParseFact(string(data))
		if fact.Name == "" {
			fact.Name = memory.FactSlug(req.Name)
		}
		e.seedDerivedDescription(&fact)
		moved, err := e.store.PlanMoveFact(fact, req.Topic)
		if err != nil {
			return err
		}
		destRel := moved.RelPath()
		if destRel == sourceRel {
			out = MoveResult{RequestID: req.RequestID, Name: moved.Name, Revision: current, Path: moved.Path}
			return nil
		}
		content := []byte(memory.FormatFact(moved))
		result := receiptRecord{
			RequestID: req.RequestID,
			Scope:     string(ScopeProject),
			Op:        "move",
			Key:       req.Name,
			Payload:   payload,
			Name:      moved.Name,
			Revision:  string(hashRevision(destRel, content)),
		}
		if err := e.commitMove(ScopeProject, req.RequestID, "move", moved.Name, destRel, sourceRel, string(current), content, result); err != nil {
			return err
		}
		out = MoveResult{
			RequestID: result.RequestID, Name: result.Name,
			Revision: Revision(result.Revision), Path: moved.Path,
		}
		return nil
	})
	return out, err
}
