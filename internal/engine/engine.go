// Package engine coordinates shared memory writes across processes. Facts stay
// authoritative Markdown files; private state lives in a reserved .engine
// directory beside each scope. Every mutation is one locked transaction.
package engine

import (
	"errors"
	"github.com/dkmnx/recollect/internal/memory"
	"os"
	"path/filepath"
	"time"
)

// Stable engine failures. Callers match them with errors.Is.
var (
	ErrReadRequired     = errors.New("read_required")
	ErrRevisionConflict = errors.New("revision_conflict")
	ErrBusy             = errors.New("busy")
	ErrConflict         = errors.New("conflict")
	ErrRequestIDReused  = errors.New("request_id_reused")
	ErrNotFound         = errors.New("fact_not_found")
	ErrReasonRequired   = errors.New("reason_required")
	ErrStaleRequest     = errors.New("stale_request")
)

// Revision is an opaque token over a record's normalized path and bytes.
type Revision string

// Scope selects the shared store a request writes. The zero value means
// project scope.
type Scope string

const (
	ScopeProject Scope = "project"
	ScopeUser    Scope = "user"
)

// Config binds an engine to one project store and one user store.
type Config struct {
	Store      *memory.Store
	ProjectDir string
	UserDir    string
	// Root is the canonical project root recorded in project.json when the
	// engine builds its own store. Without it that store has no identity, so
	// the duplicate-directory guard cannot run.
	Root        string
	LockTimeout time.Duration
}

// AppendRequest adds one fact. RequestID makes the append retry-safe.
type AppendRequest struct {
	RequestID   string
	Name        string
	Description string
	Body        string
	Reason      string
	Scope       Scope
	// Fact carries full fact metadata (type, scene, links, path, origin) for
	// adapters that need more than the default project fact. When set, the
	// engine writes this fact after name resolution instead of building a
	// default one. Callers that omit it keep the original behavior.
	Fact *memory.Fact
}

// AppendResult is the durable outcome of an append.
type AppendResult struct {
	RequestID string   `json:"requestID"`
	Name      string   `json:"name"`
	Revision  Revision `json:"revision"`
}

// EditRequest is a literal replacement inside a fact body. The engine applies
// it under the same revision guard as a correction, so a stale read cannot
// overwrite a newer edit.
type EditRequest struct {
	Old        string
	New        string
	ReplaceAll bool
}

// CorrectRequest replaces a fact body after a preceding read. For user scope,
// Body is the full desired user memory because user.md is one record. When
// Edit is set, the body is edited in place instead of replaced.
type CorrectRequest struct {
	RequestID   string
	Name        string
	Expected    Revision
	Description string
	Body        string
	Edit        *EditRequest
	Scope       Scope
}

// MoveRequest moves one project fact into a topic after a preceding read.
type MoveRequest struct {
	RequestID string
	Name      string
	Topic     string
	Expected  Revision
}

// MoveResult is the durable outcome of a move. Name is the name after any
// collision suffix, so the caller can address the fact at its new path.
type MoveResult struct {
	RequestID string
	Name      string
	Revision  Revision
	Path      string
}

// FactResult is the durable outcome of a correction.
type FactResult struct {
	RequestID string   `json:"requestID"`
	Name      string   `json:"name"`
	Revision  Revision `json:"revision"`
}

// DeleteRequest removes a fact after a preceding read.
type DeleteRequest struct {
	RequestID string
	Name      string
	Expected  Revision
	Scope     Scope
}

// Cursor is one session's durable position. Harness and session identity keep
// concurrent sessions from sharing a marker.
type Cursor struct {
	HarnessID string `json:"harnessID"`
	SessionID string `json:"sessionID"`
	Position  int64  `json:"position"`
	Phase     string `json:"phase"`
}

// Engine owns transactions and scope locks over a memory store.
type Engine struct {
	store       *memory.Store
	projectDir  string
	userDir     string
	lockTimeout time.Duration
}

// Open binds an engine to the configured directories. Missing values fall
// back to the store's own paths and a five-second lock timeout.
func Open(cfg Config) *Engine {
	if cfg.ProjectDir == "" && cfg.Store != nil {
		cfg.ProjectDir = cfg.Store.ProjectDir()
	}
	if cfg.UserDir == "" && cfg.Store != nil {
		cfg.UserDir = filepath.Dir(cfg.Store.UserPath())
	}
	if cfg.Store == nil {
		var meta memory.ProjectMeta
		if cfg.Root != "" {
			meta = memory.ProjectMetaFor(cfg.Root)
		}
		cfg.Store = memory.NewStore(memory.Options{
			ProjectDir: cfg.ProjectDir,
			UserDir:    cfg.UserDir,
			Meta:       meta,
		})
	}
	if cfg.LockTimeout <= 0 {
		cfg.LockTimeout = 5 * time.Second
	}
	return &Engine{store: cfg.Store, projectDir: cfg.ProjectDir, userDir: cfg.UserDir, lockTimeout: cfg.LockTimeout}
}

func scopeOrProject(scope Scope) Scope {
	if scope == ScopeUser {
		return ScopeUser
	}
	return ScopeProject
}

func (e *Engine) scopeDir(scope Scope) string {
	if scopeOrProject(scope) == ScopeUser {
		return e.userDir
	}
	return e.projectDir
}

// ProjectLockPath is the advisory lock file the engine holds for project
// writes. Maintenance commands that write beside the engine take it too.
func ProjectLockPath(projectDir string) string {
	return filepath.Join(projectDir, ".engine", "locks", "project.lock")
}

func (e *Engine) lockPath(scope Scope) string {
	scope = scopeOrProject(scope)
	if scope == ScopeProject {
		return ProjectLockPath(e.projectDir)
	}
	return filepath.Join(e.scopeDir(scope), ".engine", "locks", string(scope)+".lock")
}

// ReadRevision returns the revision of the named project fact.
func (e *Engine) ReadRevision(name string) (Revision, error) {
	return e.ReadRevisionForScope(ScopeProject, name)
}

// ReadRevisionForScope returns the revision of one record. User scope has one
// user.md record, so name is ignored. Every read recovers pending work first.
func (e *Engine) ReadRevisionForScope(scope Scope, name string) (Revision, error) {
	scope = scopeOrProject(scope)
	var result Revision
	err := e.withLock(scope, func() error {
		rel := "user.md"
		if scope == ScopeProject {
			fact, err := e.store.ReadFact(name)
			if err != nil {
				return err
			}
			rel = fact.RelPath()
		}
		data, err := os.ReadFile(filepath.Join(e.scopeDir(scope), filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		result = hashRevision(rel, data)
		return nil
	})
	return result, err
}

// ReadResult is one record's bytes and the revision of those same bytes.
type ReadResult struct {
	Name     string
	Content  string
	Revision Revision
	Fact     *memory.Fact
}

// Read recovers pending work, then reads one record and its revision under
// the same lock. Recovery runs before the read, so the returned bytes and
// revision both describe the recovered state.
func (e *Engine) Read(scope Scope, name string) (ReadResult, error) {
	scope = scopeOrProject(scope)
	var result ReadResult
	err := e.withLock(scope, func() error {
		var rel string
		var data []byte
		if scope == ScopeProject {
			fact, raw, err := e.store.ReadFactWithBytes(name)
			if err != nil {
				return err
			}
			result.Name = fact.Name
			result.Fact = &fact
			rel = fact.RelPath()
			data = raw
		} else {
			result.Name = "user"
			rel = "user.md"
			raw, err := e.store.ReadUserBytes()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			data = raw
		}
		result.Revision = hashRevision(rel, data)
		result.Content = string(data)
		return nil
	})
	return result, err
}

// SaveCursor writes one session's cursor record. Session records are separate
// files, so they need no shared lock.
func (e *Engine) SaveCursor(cursor Cursor) error {
	name := memory.SlugKey(cursor.HarnessID, 48) + "--" + memory.SlugKey(cursor.SessionID, 48) + ".json"
	path := filepath.Join(e.projectDir, ".engine", "cursors", name)
	return writeAtomic(path, mustJSON(cursor))
}
