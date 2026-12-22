# Recollect MCP server

`recollect mcp` serves the Model Context Protocol over stdio. It lets an MCP
client search, read, and write Recollect memory without a custom adapter.

## Install and start

```sh
go install github.com/dkmnx/recollect/cmd/recollect@latest
recollect mcp [--project DIR] [--harness NAME]
```

- `--project` binds the server to one project directory.
- `--harness` names the job owner. The default is `mcp`.
- Without `--project`, the server uses the first `file://` root from the
  client, then the current directory.

The server asks for roots after `notifications/initialized` when the client
advertises the roots capability. The binding is fixed after the first tool
call. A later `roots/list_changed` is ignored.

## Register with a client

Most clients accept a stdio server entry:

```json
{
  "mcpServers": {
    "recollect": {
      "command": "/absolute/path/to/recollect",
      "args": ["mcp", "--project", "/absolute/path/to/project"]
    }
  }
}
```

For the Codex CLI:

```sh
codex mcp add recollect -- /absolute/path/to/recollect mcp --project /absolute/path/to/project
codex mcp list
```

Use the same command and arguments in any other MCP client. Run
`recollect version` to confirm the binary is the one the client starts.

## Tools

Read-only tools:

- `memory_search`: `query` (required), `scene`, `limit`, and `target`. A
  project hit carries its `channel`, `path`, and `scene`.
- `memory_read`: `name` for a project and `target`. A project read returns the
  fact metadata with its revision.
- `memory_context`: no arguments.
- `memory_list`: `kind` and `limit`. Lists fact names, descriptions, types,
  scenes, links, and paths without a query.
- `memory_status`: no arguments. Reports health, fact and digest counts,
  pending jobs, conflicts, stale pages, and effective limits.
- `memory_page`: `name`. Without a name it lists the page catalog with
  presence and staleness. With a name it returns that page.
- `memory_digest`: `sessionID`. Without it, lists the session digests. With
  it, returns one summary.
- `memory_links`: `name` (required). Returns the facts this fact links to and
  the targets that resolve to nothing.

Write tools:

- `memory_save`: `description` for a project, `name`, `body`, and `reason` for
  a user. Optional `requestID`, `type`, `scene`, `links`, and `path`. It is not
  destructive and not idempotent.
- `memory_correct`: `name` for a project, `revision` (required),
  `description`, `body`, and `target`. It is destructive.
- `memory_edit`: `name`, `oldString` (required), `newString`, `replaceAll`,
  and `revision` (required). It replaces literal text in the fact body. It is
  destructive.
- `memory_move`: `name`, `topic` (required), and `revision` (required). It
  moves the fact into `topics/<topic>/` and returns the name after any
  collision suffix. It is destructive.
- `memory_delete`: `name` for a project, `revision` (required), and `target`.
  It is destructive.

Maintenance:

- `memory_refresh`: `search`. Rebuilds the project index. With `search: true`
  it also rebuilds the search index, which can contact the embedding endpoint
  in hybrid mode. It is idempotent.

`target` is `project` or `user`. The default is `project`.

A project save needs `description`. A user save needs `reason`; `body` or
`description` supplies the line it appends to `user.md`.

A save that repeats a `requestID` returns the recorded result and writes
nothing. Reusing a `requestID` for different content fails.

`memory_correct`, `memory_edit`, `memory_move`, and `memory_delete` need the
`revision` from a prior read. A missing revision returns a tool error that asks
for the read. A stale revision asks for a fresh read. A user correction
replaces all of `user.md`, so a blank body is rejected.

Results are JSON text in `content[0].text`. A list result is one object with
the named list, a `truncated` flag, and an `omitted` count when the 64 KiB cap
drops entries. An object result sets `truncated` and shortens its longest
strings instead. A client therefore always receives parseable JSON.
`memory_context` is the only plain-text result; it is marked `[truncated]` when
cut. A tool failure sets `isError: true` and returns a path-free message.

## Resources

- `recollect://context` returns the rendered memory section.
- `recollect://status` returns the same view as `memory_status`.
- `recollect://fact/{name}` returns one fact as JSON.
- `recollect://page/{name}` returns one page as JSON.

## Configuration

The server reads `<userDir>/config.json`. The default user dir is
`~/.recollect` on Linux and macOS, or `%LOCALAPPDATA%\recollect` on Windows.

```json
{
  "search": { "backend": "sqlite" },
  "embedding": {
    "baseURL": "http://127.0.0.1:11434/v1",
    "model": "nomic-embed-text",
    "dimensions": 768,
    "apiKeyEnv": "EMBED_KEY"
  },
  "generation": {
    "mode": "command",
    "command": ["claude", "-p"],
    "timeoutSeconds": 120
  }
}
```

- `search.backend` is `lexical`, `sqlite`, or `hybrid`. The default is
  `lexical`.
- `hybrid` needs `embedding.baseURL`, `embedding.model`, and a positive
  `embedding.dimensions`.
- `generation.mode` is `off`, `command`, or `http`. The default is `off`.
  Deterministic jobs run even when generation is off.
- API keys come from the environment variable named by `apiKeyEnv`. The file
  never stores a key.
- `RECOLLECT_SEARCH_INDEX` overrides the search backend.
  `RECOLLECT_GENERATION=off` stops generation.

Run `recollect doctor` to print the effective config. Add `--user-dir DIR` to
check a different user root. Secrets are shown as set or unset.

## Security

- Writes pass through the same privacy filter as the engine. `<private>` spans
  are removed, and recognized credentials are replaced before they reach disk.
- Tool errors omit host paths and raw storage errors.
- The server never reads an API key from `config.json`.

## Limits

- Tool results are capped at 64 KiB. List results drop trailing entries and
  report the count in `omitted` instead of breaking the JSON.
- Roots are fixed after the first tool call.
- A user correction replaces `user.md` and rejects a blank body.
- Jobs are not MCP tools. Use the engine protocol for those. See
  [protocol.md](protocol.md).
- Index and search rebuilds are `memory_refresh`. A search rebuild in hybrid
  mode can outlast a client deadline because the server sends no progress
  notifications. It holds the project lock while it runs, so a concurrent
  write from another process can return busy.
- A write intent that conflicts with an external edit blocks the store until an
  operator removes the pending file under `.engine/tx/`.

## Verify

1. Start the client and check that `recollect` appears in its MCP server list.
2. Call `memory_save` with a description and body.
3. Call `memory_list` and confirm the new fact is listed.
4. Call `memory_search` for a word in the saved fact.
5. Call `memory_read` and confirm the revision and content.
6. Call `memory_correct` with that revision, then `memory_read` again.
