// Package mcp serves Recollect over the Model Context Protocol stdio
// transport.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/dkmnx/recollect/internal/engine"
	"github.com/dkmnx/recollect/internal/memory"
	"github.com/dkmnx/recollect/internal/oslock"
	"github.com/dkmnx/recollect/internal/render"
	"github.com/dkmnx/recollect/internal/rpc"
)

const (
	maxFrameBytes  = 16 << 20
	maxResultBytes = 64 << 10
	newestProtocol = "2024-11-05"
	// maxToolBytes leaves room for the content envelope so a tool result
	// never exceeds maxResultBytes.
	maxToolBytes    = maxResultBytes - 1024
	jsonRPCVersion  = "2.0"
	codeParseError  = -32700
	codeInvalidReq  = -32600
	codeUnknownTool = -32601
	codeInvalidArgs = -32602
	codeInternal    = -32603
)

// Request is one newline-delimited JSON-RPC frame.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
}

// Response is one JSON-RPC reply.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC failure.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Opened is a bound project and its dependencies.
type Opened struct {
	Deps     rpc.Deps
	Root     string
	Generate func(context.Context, string) (string, error)
	Timeout  time.Duration
}

// Options configures one MCP server process.
type Options struct {
	ProjectHint  string
	ProjectFixed bool
	Harness      string
	Version      string
	Open         func(dir string) (Opened, error)
	Start        func(Opened) (stop func())
}

type server struct {
	opts         Options
	deps         rpc.Deps
	root         string
	harness      string
	version      string
	bound        bool
	canRebind    bool
	rootsPending bool
	stop         func()
	scanner      *bufio.Scanner
	enc          *json.Encoder
}

// Serve reads MCP JSON-RPC frames from in and writes replies to out.
func Serve(in io.Reader, out io.Writer, opts Options) error {
	s := &server{opts: opts, harness: opts.Harness, version: opts.Version, enc: json.NewEncoder(out)}
	s.scanner = bufio.NewScanner(in)
	s.scanner.Buffer(make([]byte, 0, 64*1024), maxFrameBytes)
	defer s.close()
	for s.scanner.Scan() {
		line := bytes.TrimSpace(s.scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := s.handle(line); err != nil {
			return err
		}
	}
	return s.scanner.Err()
}

func (s *server) close() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	if s.deps.Store != nil {
		s.deps.Store.Close()
	}
}

func (s *server) handle(line []byte) error {
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		return s.reply(nil, nil, &Error{Code: codeParseError, Message: "parse error"})
	}
	if req.JSONRPC != jsonRPCVersion {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidReq, Message: "invalid request"})
	}
	// JSON-RPC notifications carry no id and must never receive a reply.
	if len(req.ID) == 0 {
		if req.Method == "notifications/initialized" {
			s.requestRoots()
		}
		return nil
	}
	if req.Method == "" {
		s.handleRootsResponse(req)
		return nil
	}
	if !s.bound && req.Method != "initialize" && req.Method != "ping" {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidReq, Message: "initialize required"})
	}
	switch req.Method {
	case "initialize":
		return s.initialize(req)
	case "ping":
		return s.reply(req.ID, map[string]any{}, nil)
	case "tools/list":
		return s.reply(req.ID, map[string]any{"tools": toolList()}, nil)
	case "tools/call":
		return s.callTool(req)
	case "resources/list":
		return s.reply(req.ID, map[string]any{"resources": resources()}, nil)
	case "resources/templates/list":
		return s.reply(req.ID, map[string]any{"resourceTemplates": resourceTemplates()}, nil)
	case "resources/read":
		return s.readResource(req)
	case "prompts/list":
		return s.reply(req.ID, map[string]any{"prompts": prompts()}, nil)
	case "prompts/get":
		return s.promptGet(req)
	default:
		return s.reply(req.ID, nil, &Error{Code: codeUnknownTool, Message: "unknown method: " + req.Method})
	}
}

func (s *server) reply(id json.RawMessage, result any, err *Error) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return s.enc.Encode(Response{JSONRPC: jsonRPCVersion, ID: id, Result: result, Error: err})
}

type initParams struct {
	ProtocolVersion string `json:"protocolVersion"`
	Capabilities    struct {
		Roots json.RawMessage `json:"roots"`
	} `json:"capabilities"`
	ClientInfo struct {
		Name string `json:"name"`
	} `json:"clientInfo"`
}

func (s *server) initialize(req Request) error {
	if s.bound {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidReq, Message: "already initialized"})
	}
	var p initParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidReq, Message: "invalid initialize params"})
	}
	if s.harness == "" && strings.TrimSpace(p.ClientInfo.Name) != "" {
		s.harness = p.ClientInfo.Name
	}
	project := s.opts.ProjectHint
	opened, err := s.opts.Open(project)
	if err != nil {
		return s.reply(req.ID, nil, &Error{Code: codeInternal, Message: "cannot open project"})
	}
	s.deps = opened.Deps
	s.root = opened.Root
	s.bound = true
	s.canRebind = !s.opts.ProjectFixed && len(p.Capabilities.Roots) > 0 && string(p.Capabilities.Roots) != "null"
	if s.opts.Start != nil {
		s.stop = s.opts.Start(opened)
	}
	version := newestProtocol
	if strings.TrimSpace(p.ProtocolVersion) == newestProtocol {
		version = p.ProtocolVersion
	}
	if err := s.reply(req.ID, map[string]any{
		"protocolVersion": version,
		"capabilities": map[string]any{
			"tools":     map[string]any{},
			"resources": map[string]any{},
			"prompts":   map[string]any{},
		},
		"serverInfo": map[string]any{"name": "recollect", "version": s.version},
	}, nil); err != nil {
		return err
	}
	return nil
}

func (s *server) requestRoots() {
	if !s.canRebind || s.rootsPending {
		return
	}
	id := json.RawMessage(`"recollect-roots"`)
	if err := s.enc.Encode(Request{JSONRPC: jsonRPCVersion, ID: id, Method: "roots/list"}); err != nil {
		return
	}
	s.rootsPending = true
}

func (s *server) handleRootsResponse(req Request) {
	if !s.rootsPending || !sameID(req.ID, json.RawMessage(`"recollect-roots"`)) {
		return
	}
	s.rootsPending = false
	if !s.canRebind {
		return
	}
	var result struct {
		Roots []struct {
			URI string `json:"uri"`
		} `json:"roots"`
	}
	if err := json.Unmarshal(req.Result, &result); err != nil {
		return
	}
	for _, root := range result.Roots {
		dir, ok := filePathForOS(runtime.GOOS, root.URI)
		if !ok {
			continue
		}
		opened, err := s.opts.Open(dir)
		if err != nil {
			return
		}
		if s.stop != nil {
			s.stop()
			s.stop = nil
		}
		if s.deps.Store != nil {
			s.deps.Store.Close()
		}
		s.deps = opened.Deps
		s.root = opened.Root
		s.canRebind = false
		if s.opts.Start != nil {
			s.stop = s.opts.Start(opened)
		}
		return
	}
}

func sameID(a, b json.RawMessage) bool {
	var left, right string
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	return left == right
}

func filePathForOS(goos, uri string) (string, bool) {
	parsed, err := url.Parse(strings.TrimSpace(uri))
	if err != nil || parsed.Scheme != "file" {
		return "", false
	}
	host := parsed.Host
	path := parsed.Path
	if goos == "windows" {
		path = strings.ReplaceAll(path, "/", `\`)
		if host != "" && !strings.EqualFold(host, "localhost") {
			return `\\` + host + path, true
		}
		if len(path) >= 3 && path[0] == '\\' && path[2] == ':' {
			path = path[1:]
		}
		return path, path != ""
	}
	if host != "" && !strings.EqualFold(host, "localhost") {
		return "", false
	}
	return path, path != ""
}

func toolList() []map[string]any {
	return []map[string]any{
		tool("memory_search", "Search project memory.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":  map[string]any{"type": "string"},
				"scene":  map[string]any{"type": "string"},
				"limit":  map[string]any{"type": "integer"},
				"target": map[string]any{"type": "string", "enum": []string{"project", "user"}},
			},
			"required": []string{"query"},
		}, map[string]any{"title": "Search memory", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_read", "Read one fact with its revision.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":   map[string]any{"type": "string"},
				"target": map[string]any{"type": "string", "enum": []string{"project", "user"}},
			},
			"required": []string{"name"},
		}, map[string]any{"title": "Read memory", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_save", "Save a fact to memory.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
				"body":        map[string]any{"type": "string"},
				"reason":      map[string]any{"type": "string"},
				"requestID":   map[string]any{"type": "string"},
				"type":        map[string]any{"type": "string", "enum": []string{"user", "feedback", "project", "reference", "experience"}},
				"scene":       map[string]any{"type": "string", "enum": []string{"chat", "working", "coding"}},
				"links":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"path":        map[string]any{"type": "string"},
				"target":      map[string]any{"type": "string", "enum": []string{"project", "user"}},
			},
			"required": []string{"description"},
		}, map[string]any{"title": "Save memory", "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}),
		tool("memory_correct", "Correct a fact after reading it.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":        map[string]any{"type": "string"},
				"body":        map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
				"revision":    map[string]any{"type": "string"},
				"target":      map[string]any{"type": "string", "enum": []string{"project", "user"}},
			},
			"required": []string{"name", "revision"},
		}, map[string]any{"title": "Correct memory", "destructiveHint": true, "openWorldHint": false}),
		tool("memory_delete", "Delete a fact after reading it.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string"},
				"revision": map[string]any{"type": "string"},
				"target":   map[string]any{"type": "string", "enum": []string{"project", "user"}},
			},
			"required": []string{"name", "revision"},
		}, map[string]any{"title": "Delete memory", "destructiveHint": true, "openWorldHint": false}),
		tool("memory_context", "Read the rendered memory context.", map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, map[string]any{"title": "Read memory context", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_list", "List saved facts without a query.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind":  map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer"},
			},
		}, map[string]any{"title": "List memory", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_status", "Report store health, counts, and stale pages.", map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, map[string]any{"title": "Memory status", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_page", "List the page catalog or read one page.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		}, map[string]any{"title": "Read memory page", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_digest", "List session digests or read one digest.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"sessionID": map[string]any{"type": "string"},
			},
		}, map[string]any{"title": "Read session digest", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_links", "Read the facts one fact links to.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
			"required": []string{"name"},
		}, map[string]any{"title": "Read memory links", "readOnlyHint": true, "openWorldHint": false}),
		tool("memory_edit", "Edit a fact body after reading it.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":       map[string]any{"type": "string"},
				"oldString":  map[string]any{"type": "string"},
				"newString":  map[string]any{"type": "string"},
				"replaceAll": map[string]any{"type": "boolean"},
				"revision":   map[string]any{"type": "string"},
			},
			"required": []string{"name", "oldString", "revision"},
		}, map[string]any{"title": "Edit memory", "destructiveHint": true, "openWorldHint": false}),
		tool("memory_move", "Move a fact into a topic after reading it.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string"},
				"topic":    map[string]any{"type": "string"},
				"revision": map[string]any{"type": "string"},
			},
			"required": []string{"name", "topic", "revision"},
		}, map[string]any{"title": "Move memory", "destructiveHint": true, "openWorldHint": false}),
		tool("memory_refresh", "Rebuild the index and optionally the search index.", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"search": map[string]any{"type": "boolean"},
			},
		}, map[string]any{"title": "Refresh memory indexes", "destructiveHint": false, "idempotentHint": true, "openWorldHint": true}),
	}
}

func tool(name, description string, schema, annotations map[string]any) map[string]any {
	return map[string]any{
		"name": name, "description": description,
		"inputSchema": schema, "annotations": annotations,
	}
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *server) callTool(req Request) error {
	s.canRebind = false
	var p callParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "invalid tool params"})
	}
	text, err := s.runTool(p.Name, p.Arguments)
	if err != nil {
		return s.reply(req.ID, toolResult(err.Error(), true), nil)
	}
	return s.reply(req.ID, toolResult(text, false), nil)
}

func toolResult(text string, isError bool) map[string]any {
	head, truncated := memory.HeadBytes(text, maxResultBytes)
	if truncated {
		head += "\n[truncated]"
	}
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": head}},
		"isError": isError,
	}
}

// listResult encodes one named list inside a JSON object. When the full list
// exceeds the result budget it keeps the longest prefix that fits and marks the
// result truncated, so a client always receives parseable JSON.
func listResult(key string, items []any, omitted int) (string, error) {
	if items == nil {
		items = []any{}
	}
	full, err := json.Marshal(map[string]any{key: items, "truncated": omitted > 0, "omitted": omitted})
	if err != nil {
		return "", err
	}
	if len(full) <= maxToolBytes {
		return string(full), nil
	}
	best := ""
	low, high := 0, len(items)-1
	for low <= high {
		mid := (low + high) / 2
		candidate, err := json.Marshal(map[string]any{
			key: items[:mid], "truncated": true, "omitted": omitted + len(items) - mid,
		})
		if err != nil {
			return "", err
		}
		if len(candidate) <= maxToolBytes {
			best = string(candidate)
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best == "" {
		candidate, err := json.Marshal(map[string]any{
			key: []any{}, "truncated": true, "omitted": omitted + len(items),
		})
		if err != nil {
			return "", err
		}
		best = string(candidate)
	}
	return best, nil
}

// objectResult encodes one JSON object within the result budget. When the
// encoded form is too large, every string in it is shortened evenly and the
// object reports truncation, so the result stays parseable.
func objectResult(value any) (string, error) {
	full, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	if len(full) <= maxToolBytes {
		return string(full), nil
	}
	var generic map[string]any
	if err := json.Unmarshal(full, &generic); err != nil {
		return "", err
	}
	generic["truncated"] = true
	best := []byte(nil)
	low, high := 0, maxToolBytes
	for low <= high {
		share := (low + high) / 2
		candidate, err := json.Marshal(capStrings(generic, share))
		if err != nil {
			return "", err
		}
		if len(candidate) <= maxToolBytes {
			best = candidate
			low = share + 1
		} else {
			high = share - 1
		}
	}
	if best == nil {
		return "", errors.New("result exceeds the size budget")
	}
	return string(best), nil
}

func capStrings(value any, share int) any {
	// Short strings are identifiers and revisions; shortening them would break
	// addressing while saving a few bytes.
	const shortStringBytes = 256
	switch typed := value.(type) {
	case string:
		if len(typed) <= shortStringBytes {
			return typed
		}
		head, _ := memory.HeadBytes(typed, share)
		return head
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = capStrings(item, share)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = capStrings(item, share)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		for i, item := range typed {
			if len(item) <= shortStringBytes {
				out[i] = item
				continue
			}
			head, _ := memory.HeadBytes(item, share)
			out[i] = head
		}
		return out
	default:
		return value
	}
}

func (s *server) runTool(name string, raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "memory_search":
		return s.search(raw)
	case "memory_read":
		return s.read(raw)
	case "memory_save":
		return s.save(raw)
	case "memory_correct":
		return s.correct(raw)
	case "memory_delete":
		return s.deleteFact(raw)
	case "memory_context":
		return filterText(render.MemorySection(render.Config{Enabled: true, Store: s.deps.Store, Root: s.root})), nil
	case "memory_list":
		return s.list(raw)
	case "memory_status":
		return s.status()
	case "memory_page":
		return s.page(raw)
	case "memory_digest":
		return s.digest(raw)
	case "memory_links":
		return s.links(raw)
	case "memory_edit":
		return s.edit(raw)
	case "memory_move":
		return s.move(raw)
	case "memory_refresh":
		return s.refresh(raw)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

func scopeFor(target string) (engine.Scope, error) {
	switch target {
	case "", "project":
		return engine.ScopeProject, nil
	case "user":
		return engine.ScopeUser, nil
	default:
		return engine.ScopeProject, fmt.Errorf("target must be project or user, got %q", target)
	}
}

func (s *server) search(raw json.RawMessage) (string, error) {
	var p struct {
		Query  string `json:"query"`
		Scene  string `json:"scene"`
		Limit  int    `json:"limit"`
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Query) == "" {
		return "", errors.New("query is required")
	}
	scope, err := scopeFor(p.Target)
	if err != nil {
		return "", err
	}
	if scope == engine.ScopeUser {
		matches, err := s.deps.Store.SearchUser(p.Query)
		if err != nil {
			return "", errors.New("search failed")
		}
		items := make([]any, len(matches))
		for i, match := range matches {
			context := make([]string, len(match.Context))
			for j, line := range match.Context {
				context[j] = filterText(line)
			}
			items[i] = map[string]any{"text": filterText(match.Text), "context": context}
		}
		return listResult("matches", items, 0)
	}
	matches, err := s.deps.Store.SearchFacts(p.Query, p.Scene, p.Limit)
	if err != nil {
		return "", errors.New("search failed")
	}
	items := make([]any, len(matches))
	for i, match := range matches {
		items[i] = map[string]any{
			"name": filterText(match.Name), "description": filterText(match.Description),
			"body": filterText(match.Body), "field": match.Field, "kind": match.Kind,
			"channel": match.Channel, "path": match.Path, "scene": match.Scene,
		}
	}
	return listResult("matches", items, 0)
}

func (s *server) read(raw json.RawMessage) (string, error) {
	var p struct {
		Name   string `json:"name"`
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	scope, err := scopeFor(p.Target)
	if err != nil {
		return "", err
	}
	out, err := s.readRecord(scope, p.Name)
	if err != nil {
		return "", err
	}
	return objectResult(out)
}

// readRecord builds one fact record without a size cap. The tool path budgets
// it; the resource path returns it whole.
func (s *server) readRecord(scope engine.Scope, name string) (map[string]any, error) {
	if scope == engine.ScopeProject && strings.TrimSpace(name) == "" {
		return nil, errors.New("name is required for project reads")
	}
	got, err := s.deps.Engine.Read(scope, name)
	if err != nil {
		return nil, guidance(err, name)
	}
	out := map[string]any{
		"name": filterText(got.Name), "revision": string(got.Revision),
		"content": filterText(got.Content),
	}
	if got.Fact != nil {
		links := make([]string, len(got.Fact.Links))
		for i, link := range got.Fact.Links {
			links[i] = filterText(link)
		}
		out["fact"] = map[string]any{
			"name": filterText(got.Fact.Name), "description": filterText(got.Fact.Description),
			"body": filterText(got.Fact.Body), "type": got.Fact.Type, "scene": got.Fact.Scene,
			"links": links, "path": got.Fact.Path, "capturedOn": got.Fact.CapturedOn,
		}
	}
	return out, nil
}

func (s *server) save(raw json.RawMessage) (string, error) {
	var p struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Body        string   `json:"body"`
		Reason      string   `json:"reason"`
		RequestID   string   `json:"requestID"`
		Type        string   `json:"type"`
		Scene       string   `json:"scene"`
		Links       []string `json:"links"`
		Path        string   `json:"path"`
		Target      string   `json:"target"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	scope, err := scopeFor(p.Target)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(p.RequestID)
	if len(id) > 128 {
		return "", errors.New("requestID must be 128 bytes or shorter")
	}
	if id == "" {
		id, err = newRequestID()
		if err != nil {
			return "", err
		}
	}
	req := engine.AppendRequest{
		RequestID: id, Name: filterText(p.Name), Description: filterText(p.Description),
		Body: filterText(p.Body), Reason: filterText(p.Reason), Scope: scope,
	}
	if p.Type != "" || p.Scene != "" || len(p.Links) > 0 || p.Path != "" {
		fact := &memory.Fact{
			Description: filterText(p.Description), Body: filterText(p.Body),
			Type: strings.TrimSpace(p.Type), Scene: strings.TrimSpace(p.Scene),
			Path: strings.TrimSpace(p.Path),
		}
		for _, link := range p.Links {
			if trimmed := filterText(strings.TrimSpace(link)); trimmed != "" {
				fact.Links = append(fact.Links, trimmed)
			}
		}
		req.Fact = fact
	}
	res, err := s.deps.Engine.AppendFact(req)
	if err != nil {
		return "", guidance(err, p.Name)
	}
	return objectResult(map[string]string{
		"name": res.Name, "revision": string(res.Revision), "requestID": res.RequestID,
	})
}

func (s *server) correct(raw json.RawMessage) (string, error) {
	var p struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Body        string `json:"body"`
		Revision    string `json:"revision"`
		Target      string `json:"target"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Revision == "" {
		return "", errors.New("revision is required")
	}
	scope, err := scopeFor(p.Target)
	if err != nil {
		return "", err
	}
	if scope == engine.ScopeUser && strings.TrimSpace(p.Body) == "" {
		return "", errors.New("user correction requires a nonblank body because it replaces all of user.md")
	}
	if scope == engine.ScopeProject && strings.TrimSpace(p.Name) == "" {
		return "", errors.New("name is required for project corrections")
	}
	id, err := newRequestID()
	if err != nil {
		return "", err
	}
	res, err := s.deps.Engine.CorrectFact(engine.CorrectRequest{
		RequestID: id, Name: filterText(p.Name), Expected: engine.Revision(p.Revision),
		Description: filterText(p.Description), Body: filterText(p.Body), Scope: scope,
	})
	if err != nil {
		return "", guidance(err, p.Name)
	}
	return objectResult(map[string]string{"name": res.Name, "revision": string(res.Revision)})
}

func (s *server) deleteFact(raw json.RawMessage) (string, error) {
	var p struct {
		Name     string `json:"name"`
		Revision string `json:"revision"`
		Target   string `json:"target"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Revision == "" {
		return "", errors.New("revision is required")
	}
	scope, err := scopeFor(p.Target)
	if err != nil {
		return "", err
	}
	if scope == engine.ScopeProject && strings.TrimSpace(p.Name) == "" {
		return "", errors.New("name is required for project deletions")
	}
	id, err := newRequestID()
	if err != nil {
		return "", err
	}
	if err := s.deps.Engine.DeleteFact(engine.DeleteRequest{
		RequestID: id, Name: p.Name, Expected: engine.Revision(p.Revision), Scope: scope,
	}); err != nil {
		return "", guidance(err, p.Name)
	}
	return objectResult(map[string]string{"name": p.Name})
}

func (s *server) list(raw json.RawMessage) (string, error) {
	var p struct {
		Kind  string `json:"kind"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	facts, err := s.deps.Store.ListFacts()
	if err != nil {
		return "", errors.New("list failed")
	}
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	items := make([]any, 0, len(facts))
	for _, fact := range facts {
		if kind != "" && strings.ToLower(fact.Type) != kind {
			continue
		}
		links := make([]string, len(fact.Links))
		for i, link := range fact.Links {
			links[i] = filterText(link)
		}
		items = append(items, map[string]any{
			"name": filterText(fact.Name), "description": filterText(fact.Description),
			"type": fact.Type, "scene": fact.Scene, "links": links,
			"capturedOn": fact.CapturedOn, "path": fact.Path,
		})
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	omitted := 0
	if len(items) > limit {
		omitted = len(items) - limit
		items = items[:limit]
	}
	return listResult("facts", items, omitted)
}

func (s *server) status() (string, error) {
	snapshot, err := rpc.CollectStatus(s.deps)
	if err != nil {
		return "", errors.New("status unavailable")
	}
	return objectResult(struct {
		Health string `json:"health"`
		rpc.StatusSnapshot
	}{Health: "ok", StatusSnapshot: snapshot})
}

func (s *server) page(raw json.RawMessage) (string, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	pages, err := s.deps.Store.ListPages()
	if err != nil {
		return "", errors.New("page read failed")
	}
	stale, err := s.deps.Store.StalePages()
	if err != nil {
		return "", errors.New("page read failed")
	}
	staleSet := make(map[string]bool, len(stale))
	for _, name := range stale {
		staleSet[name] = true
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		byName := make(map[string]memory.Page, len(pages))
		for _, page := range pages {
			byName[page.Name] = page
		}
		catalog := memory.PageCatalog()
		items := make([]any, 0, len(catalog))
		for _, spec := range catalog {
			item := map[string]any{
				"name": spec.Name, "question": spec.Question,
				"present": false, "stale": staleSet[spec.Name],
			}
			if page, ok := byName[spec.Name]; ok {
				item["present"] = true
				item["updatedOn"] = page.UpdatedOn
				item["sources"] = len(page.Sources)
			}
			items = append(items, item)
		}
		return listResult("pages", items, 0)
	}
	for _, page := range pages {
		if page.Name != name {
			continue
		}
		return objectResult(map[string]any{
			"name": page.Name, "question": filterText(page.Question),
			"updatedOn": page.UpdatedOn, "sources": page.Sources,
			"stale": staleSet[page.Name], "body": filterText(page.Body),
		})
	}
	if _, ok := memory.PageQuestion(name); ok {
		return "", fmt.Errorf("page %q has not been generated yet", name)
	}
	return "", fmt.Errorf("unknown page %q; call memory_page without a name to list the catalog", name)
}

func (s *server) digest(raw json.RawMessage) (string, error) {
	var p struct {
		SessionID string `json:"sessionID"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	sessionID := strings.TrimSpace(p.SessionID)
	if sessionID == "" {
		digests, err := s.deps.Store.ListDigests()
		if err != nil {
			return "", errors.New("digest read failed")
		}
		items := make([]any, 0, len(digests))
		for _, digest := range digests {
			items = append(items, map[string]any{
				"sessionID": digest.SessionID, "topic": filterText(digest.Topic),
				"date": digest.Date, "updated": digest.Updated, "fallback": digest.Fallback,
			})
		}
		return listResult("digests", items, 0)
	}
	digest, err := s.deps.Store.ReadDigest(sessionID)
	if err != nil {
		return "", fmt.Errorf("digest %q was not found", sessionID)
	}
	return objectResult(map[string]any{
		"sessionID": digest.SessionID, "topic": filterText(digest.Topic),
		"date": digest.Date, "updated": digest.Updated, "fallback": digest.Fallback,
		"summary": filterText(digest.Summary),
	})
}

func (s *server) links(raw json.RawMessage) (string, error) {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	if strings.TrimSpace(p.Name) == "" {
		return "", errors.New("name is required")
	}
	facts, dangling, err := s.deps.Store.ResolveLinks(p.Name)
	if err != nil {
		return "", guidance(err, p.Name)
	}
	items := make([]any, 0, len(facts))
	for _, fact := range facts {
		items = append(items, map[string]any{
			"name": filterText(fact.Name), "description": filterText(fact.Description),
			"path": fact.Path,
		})
	}
	targets := make([]string, len(dangling))
	for i, target := range dangling {
		targets[i] = filterText(target)
	}
	return objectResult(map[string]any{"name": p.Name, "links": items, "dangling": targets})
}

func (s *server) edit(raw json.RawMessage) (string, error) {
	var p struct {
		Name       string `json:"name"`
		OldString  string `json:"oldString"`
		NewString  string `json:"newString"`
		ReplaceAll bool   `json:"replaceAll"`
		Revision   string `json:"revision"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	if strings.TrimSpace(p.Revision) == "" {
		return "", errors.New("revision is required")
	}
	if strings.TrimSpace(p.Name) == "" {
		return "", errors.New("name is required for edits")
	}
	id, err := newRequestID()
	if err != nil {
		return "", err
	}
	res, err := s.deps.Engine.CorrectFact(engine.CorrectRequest{
		RequestID: id, Name: filterText(p.Name), Expected: engine.Revision(p.Revision),
		Edit: &engine.EditRequest{
			Old: p.OldString, New: filterText(p.NewString), ReplaceAll: p.ReplaceAll,
		},
		Scope: engine.ScopeProject,
	})
	if err != nil {
		return "", guidance(err, p.Name)
	}
	return objectResult(map[string]string{"name": res.Name, "revision": string(res.Revision)})
}

func (s *server) move(raw json.RawMessage) (string, error) {
	var p struct {
		Name     string `json:"name"`
		Topic    string `json:"topic"`
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	if strings.TrimSpace(p.Revision) == "" {
		return "", errors.New("revision is required")
	}
	if strings.TrimSpace(p.Name) == "" {
		return "", errors.New("name is required for moves")
	}
	id, err := newRequestID()
	if err != nil {
		return "", err
	}
	res, err := s.deps.Engine.MoveFact(engine.MoveRequest{
		RequestID: id, Name: filterText(p.Name), Topic: strings.TrimSpace(p.Topic),
		Expected: engine.Revision(p.Revision),
	})
	if err != nil {
		return "", guidance(err, p.Name)
	}
	return objectResult(map[string]string{
		"name": res.Name, "revision": string(res.Revision), "path": res.Path,
	})
}

func (s *server) refresh(raw json.RawMessage) (string, error) {
	var p struct {
		Search bool `json:"search"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", errors.New("invalid arguments")
	}
	release, err := oslock.Lock(engine.ProjectLockPath(s.deps.Store.ProjectDir()), 2*time.Second)
	if err != nil {
		return "", errors.New("memory is busy; retry the operation")
	}
	defer release()
	if err := s.deps.Store.RegenerateIndex(); err != nil {
		return "", errors.New("index refresh failed")
	}
	if p.Search {
		if err := s.deps.Store.RefreshSearch(); err != nil {
			return "", errors.New("search refresh failed")
		}
	}
	return objectResult(map[string]any{"refreshed": true, "search": p.Search})
}

func guidance(err error, name string) error {
	switch {
	case errors.Is(err, engine.ErrReadRequired):
		return fmt.Errorf("call memory_read for %q first, then pass its revision", name)
	case errors.Is(err, engine.ErrRevisionConflict):
		return errors.New("the revision is stale; call memory_read again and retry with the new revision")
	case errors.Is(err, engine.ErrNotFound), memory.CodeOf(err) == memory.CodeFactNotFound:
		return fmt.Errorf("fact %q was not found", name)
	case errors.Is(err, engine.ErrReasonRequired):
		return errors.New("reason is required for user memory writes")
	case errors.Is(err, engine.ErrBusy):
		return errors.New("memory is busy; retry the operation")
	case errors.Is(err, engine.ErrConflict):
		return errors.New("memory conflict; read the current state and retry")
	case memory.CodeOf(err) == memory.CodeProjectIdentitySplit:
		return errors.New("memory store split: this project root already has a store in another directory; merge or remove one of the two project directories, then retry")
	case memory.CodeOf(err) == memory.CodeOldNotFound:
		return errors.New("oldString was not found in the fact body; read the fact and retry with the exact text")
	case memory.CodeOf(err) == memory.CodeOldAmbiguous:
		return errors.New("oldString appears more than once; pass replaceAll or use a longer match")
	case memory.CodeOf(err) == memory.CodeMissingField:
		return errors.New("oldString is required for an edit")
	case memory.CodeOf(err) == memory.CodeInvalidTopic:
		return errors.New("topic must be a single directory name")
	case errors.Is(err, engine.ErrRequestIDReused):
		return errors.New("requestID was already used with different content; send a new requestID")
	default:
		return errors.New("memory operation failed")
	}
}

func filterText(text string) string {
	return memory.Redact(memory.StripPrivateContent(text))
}

func marshal(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func newRequestID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf[:])
	return hex.EncodeToString(sum[:8]), nil
}

func resources() []map[string]any {
	return []map[string]any{
		{"uri": "recollect://context", "name": "Recollect context", "mimeType": "text/markdown"},
		{"uri": "recollect://status", "name": "Recollect status", "mimeType": "application/json"},
	}
}

func resourceTemplates() []map[string]any {
	return []map[string]any{
		{"uriTemplate": "recollect://fact/{name}", "name": "Recollect fact", "mimeType": "application/json"},
		{"uriTemplate": "recollect://page/{name}", "name": "Recollect page", "mimeType": "application/json"},
	}
}

func prompts() []map[string]any {
	return []map[string]any{
		{
			"name": "memory-guidance", "title": "Memory usage guidance",
			"description": "How to search, read, and write this project's memory.",
		},
		{
			"name": "capture-session", "title": "Capture session knowledge",
			"description": "Draft the durable facts and digests from a finished session.",
		},
	}
}

func (s *server) promptGet(req Request) error {
	var p struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "invalid prompt params"})
	}
	var text, description string
	switch p.Name {
	case "memory-guidance":
		text, description = memory.MemoryInstructions, "How to use this project's memory."
	case "capture-session":
		text, description = memory.CaptureConsolidationPrompt, "Draft the durable facts from a session."
	default:
		return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "unknown prompt: " + p.Name})
	}
	return s.reply(req.ID, map[string]any{
		"description": description,
		"messages": []map[string]any{{
			"role":    "user",
			"content": map[string]any{"type": "text", "text": text},
		}},
	}, nil)
}

func (s *server) readResource(req Request) error {
	s.canRebind = false
	var p struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "invalid resource params"})
	}
	var text, mime string
	switch {
	case p.URI == "recollect://context":
		text = filterText(render.MemorySection(render.Config{Enabled: true, Store: s.deps.Store, Root: s.root}))
		mime = "text/markdown"
	case p.URI == "recollect://status":
		snapshot, err := rpc.CollectStatus(s.deps)
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInternal, Message: "status unavailable"})
		}
		text, err = marshal(struct {
			Health string `json:"health"`
			rpc.StatusSnapshot
		}{Health: "ok", StatusSnapshot: snapshot})
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInternal, Message: "status unavailable"})
		}
		mime = "application/json"
	case strings.HasPrefix(p.URI, "recollect://fact/"):
		name, err := url.PathUnescape(strings.TrimPrefix(p.URI, "recollect://fact/"))
		if err != nil || strings.TrimSpace(name) == "" {
			return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "invalid fact uri"})
		}
		record, err := s.readRecord(engine.ScopeProject, name)
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: err.Error()})
		}
		text, err = marshal(record)
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInternal, Message: "fact unavailable"})
		}
		mime = "application/json"
	case strings.HasPrefix(p.URI, "recollect://page/"):
		name, err := url.PathUnescape(strings.TrimPrefix(p.URI, "recollect://page/"))
		if err != nil || strings.TrimSpace(name) == "" {
			return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "invalid page uri"})
		}
		raw, err := json.Marshal(map[string]string{"name": name})
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInternal, Message: "page unavailable"})
		}
		text, err = s.page(raw)
		if err != nil {
			return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: err.Error()})
		}
		mime = "application/json"
	default:
		return s.reply(req.ID, nil, &Error{Code: codeInvalidArgs, Message: "unknown resource: " + p.URI})
	}
	return s.reply(req.ID, map[string]any{
		"contents": []map[string]any{{"uri": p.URI, "mimeType": mime, "text": text}},
	}, nil)
}
