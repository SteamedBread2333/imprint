# imprint MCP server

> **Setup:** [README.md](../README.md#quick-start) — install, `imprint init`, optional MCP merge.  
> This page is **reference** (tools, flags, mount snippets).

**imprint-mcp** exposes vault + shelves over [MCP](https://modelcontextprotocol.io/) (stdio). **CLI can read/write the vault; MCP is required for full shelves** (document recall and rule↔doc links).

## MCP vs CLI

| Capability | MCP (shelves on) | CLI `imprint --json` |
| --- | --- | --- |
| Write rules + `sources` | `add` / `supersede` | `add` / `supersede` `--sources '[{"path":…,"heading":…}]'` |
| Pre-coding recall | `find(scope, query[, query_local][, paths])` → rules + **documents** + **links** | `find --json` → same shapes as MCP `full:true`; optional `--paths` |
| Rule doc basis | `get r-…` → compact source pointers; `full:true` → excerpts | `get r-…` → vault only |
| Chunk → rules | `get <chunk-id>` → **referenced_rules** | not supported |
| Rule graph | desk `/` | host `GET /graph` |

**CLI** `find` / `get`: vault fields (table above). **Agents** pre-coding recall: MCP.

## Link kinds

### Rule ↔ rule (vault, persistent)

| Field | Direction | Write | Read |
| --- | --- | --- | --- |
| `supersedes` | new → old | `supersede` | `get`, `/graph`, desk `/` |
| `related` | rule → rule | `link`, `add` (Go API) | same |
| `conflicts_with` | rule → rule | `link`, `add` (`conflicts`) | same |
| `referenced_by` | reverse | automatic | `get r-…` |

### Rule ↔ document (persistent)

| Name | Direction | Write | Read (MCP / host / desk) |
| --- | --- | --- | --- |
| **`sources`** | rule → doc | `add` / `supersede` with `[{path, heading?, chunk?}]` — vault only | `get r-…` → **`resolved_sources`** |
| **`referenced_rules`** | doc → rule | automatic vault reverse scan | **`get <chunk-id>`** |

### `find` `links` (session-only, not persisted)

| `kind` | Meaning |
| --- | --- |
| `sources` | vault `sources` point at a hit chunk |
| `co_search` | same-query BM25 co-occurrence — aids judgment, **not written back** |

See [imprint-shelves-linking.md](imprint-shelves-linking.md).

## Architecture

```mermaid
flowchart LR
  subgraph host [MCP host]
    Agent[Agent]
  end
  subgraph proc [imprint-mcp]
    MCP[MCP stdio]
    Vault[Vault]
    Shelves[Shelves index]
    MCP --> Vault
    MCP --> Shelves
  end
  subgraph disk [On disk]
    Memory["~/.imprint/projects/…/vault.db"]
    Cache["…/state/shelves.db"]
    Roots["markdown under roots"]
  end
  Agent <-->|find · add · get| MCP
  Vault --> Memory
  Shelves --> Cache
  Shelves -.->|rebuild| Roots
```

| Layer | Role |
| --- | --- |
| **Host** | Cursor, Claude Desktop, etc. spawns `imprint-mcp` and talks over stdin/stdout. |
| **Tools** | One MCP tool per vault command (`find`, `add`, …). With shelves on, MCP and CLI `find` share one enrichment path; **MCP** also enriches `get`, while **CLI** `get` is vault-only. |
| **Vault** | `~/.imprint/projects/<hash>/vault.db` by default (SQLite); `find` / `get` / `add` read and write claim, evidence, **sources**. |
| **Shelves** | Reads `roots` from `imprint.yaml`; `find`+query adds BM25 **documents** (capped by `find_top_k`, query-window snippets) and **links**; chunk `get` adds **referenced_rules**. |
| **Judgment** | ADD / REINFORCE / SUPERSEDE / IGNORE and whether to set **sources** stay on the agent. |

Logging goes to **stderr** only so stdout stays clean for MCP framing.

## Install

```bash
go install github.com/SteamedBread2333/imprint/cmd/imprint-mcp@latest
```

Binaries land in **`$(go env GOPATH)/bin`** (often `~/go/bin`). Add that directory to your **shell** `PATH` for the CLI. **Cursor does not load your shell rc when it spawns MCP**, so `command: "imprint-mcp"` fails with **`spawn imprint-mcp ENOENT`** unless Cursor itself was launched with `~/go/bin` on `PATH`. Fix: use the **full path** in `.cursor/mcp.json`, or set `"env": { "PATH": "/Users/you/go/bin:…" }` on the server entry.

Release archives include `imprint-mcp` next to `imprint`. Requires **Go 1.25+** to build from source (MCP SDK dependency).

## Server flags

Parsed before the process enters MCP mode (unknown flags are rejected):

| Flag | Effect |
| --- | --- |
| `--project PATH` | Repo root. Vault defaults to `~/.imprint/projects/<hash>`; plugin config from `imprint.yaml`. **Use this in Cursor multi-root workspaces.** Alias: `--root`. |
| `--vault PATH` | Vault directory. With `--project`, relative paths join under the project root. |
| `--global` | Per-project vault for cwd when walk-up finds no `imprint.yaml` (same `~/.imprint/projects/<hash>` layout). |
| `--version` | Print version and exit. |
| `-h`, `--help` | Print usage and exit. |

Environment: **`IMPRINT_PROJECT`** (same as `--project`), **`IMPRINT_VAULT`** (CLI walk-up when no `--project` / `--vault` / `--global`).

## Tools

Every tool returns **pretty-printed JSON** in the tool result text. On failure, `isError` is true. Privacy and duplicate rejections include a structured `code`, candidate IDs when applicable, and a remediation `hint`.

| Tool | CLI equivalent | Notes |
| --- | --- | --- |
| `find` | `imprint find` | Compact by default: rule claims/counts plus `{rules,documents,links,conflict_set}`. Optional `query`, `query_local`, `paths` (indexed doc paths from grep — filters shelves documents only), `top_k` (rules). Document hits use `shelves.config.find_top_k` (default 2) and query-window snippets (`snippet_runes`, default 80). `full:true` is audit-only. A query may return at most one penalized dormant `wake_candidate`; only explicit `reinforce` wakes it. When the embed sidecar is on, rules with zero lexical overlap are still recalled semantically (cosine ≥ 0.55 lifts them off the floor); lexical hits always outrank them. |
| `add` | `imprint add` | `claim`, `scope`, `text` required; optional `confidence`, `query_local`, `conflicts`, `sources`. Rejects sensitive data, denied source paths, and active duplicates: the same claim in a shared scope, plus paraphrases when the embed sidecar is on. When the embed sidecar is on, `similar` in the result lists advisory neighbours (high cosine, relate **contradiction** — opposite policy) — confirm with the user, then either keep both and record the opposition via `link`/`conflicts`, or `supersede`. |
| `reinforce` | `imprint reinforce` | `id` and required non-empty `evidence`; optional `query_local`. Find hits never raise confidence. |
| `supersede` | `imprint supersede` | `old_id`, `claim`, `scope`; optional `reason`, `text`, `query_local` (omit to inherit), `sources` (omit to inherit). New-rule **confidence** decays the gap above 0.6 by `supersede.inheritance_alpha` in `imprint.yaml` (default 0.20). |
| `link` | `imprint link` | `id` plus `related` and/or `conflicts` (comma-separated existing rule ids). Post-hoc edge creation, idempotent; `conflicts_with` makes find penalize the weaker side of the pair. Confirm opposition with the user before linking. |
| `forget` | `imprint forget` | `id`. |
| `get` | `imprint get` | Rule get folds evidence and source text by default. `include_evidence:true` uses `evidence_limit` (default 3); `full:true` is audit-only. Chunk get is unchanged. |
| `list` | `imprint list` | Optional `status`, `scope`, `query`, `min_confidence`, `since`, `limit`. |
| `show` | `imprint show` | Optional `limit`. |
| `sweep` | `imprint sweep` | Optional `decay_days`, `decay_amount`, `dormant_threshold`. |
**Not exposed:** `init` (one-time setup), `export`, `report` (CLI audit), `clear` (irreversible; use CLI with `--confirm --yes` if you really need it).

### Agent workflow

1. **Confirm MCP is mounted** (shelves on) — otherwise only vault, no documents / links / resolved_sources.
2. **Source code:** Grep → Read; find does not filter. **Shelves docs:** Grep first (full `-l` list). **`find_top_k`** caps **`find` document hits** and triggers **`paths`** when indexed hits exceed k; it does **not** cap Read file count. When **`paths`** find yields a non-empty **grep ∩ documents** intersection, Read **every intersected path** in full; otherwise document reads follow the **host agent’s default** search→read (no imprint Read cap). **Policy-only:** one **`find`** without paths. At most **one find per user message** — never find → grep → find.
3. Analyse; classify **ADD / REINFORCE / SUPERSEDE / IGNORE** from that find.
4. On **ADD** when a document hit matches → same-turn **`add`** with **`sources`** (vault only — no markdown edits).
5. Never duplicate an imprint; record only what the user **said**. The vault independently rejects duplicate or sensitive writes.
6. User says forget / don't record → **`forget`** or skip.
7. User asks what is stored → **`show`** or desk (`/`, `/docs`, `/unified`).

## Mounting examples

### Cursor — project vault

Copy or merge into **`.cursor/mcp.json`** (project root). Prefer **`--project ${workspaceFolder}`** so vault and plugins bind to **this repo** even when Cursor spawns MCP with another folder’s cwd (multi-root workspaces).

```json
{
  "mcpServers": {
    "imprint": {
      "command": "imprint-mcp",
      "args": ["--project", "${workspaceFolder}"]
    }
  }
}
```

See [docs/examples/cursor-mcp.json](examples/cursor-mcp.json). Replace `imprint-mcp` with **`$(go env GOPATH)/bin/imprint-mcp`** if the editor cannot find it on `PATH`. After `go install`, **Cmd+Q** and reopen Cursor (Reload alone may keep a stale spawn command). stderr should show `imprint-mcp: project`, vault under `~/.imprint/projects/…`, and `imprint-mcp: shelves enabled=…`. See [shelves-builtin.md](shelves-builtin.md).

### Cursor — cwd-only (no imprint.yaml)

```json
{
  "mcpServers": {
    "imprint": {
      "command": "imprint-mcp",
      "args": ["--global"]
    }
  }
}
```

Uses the same per-project directory layout keyed off spawn cwd. Prefer **`--project ${workspaceFolder}`** when the repo has `imprint.yaml`.

See [docs/examples/cursor-mcp-global.json](examples/cursor-mcp-global.json).

### Cursor — custom path via environment

```json
{
  "mcpServers": {
    "imprint": {
      "command": "imprint-mcp",
      "env": {
        "IMPRINT_VAULT": "/path/to/my-memory"
      }
    }
  }
}
```

### Cursor — `go run` from a clone (development)

```json
{
  "mcpServers": {
    "imprint": {
      "command": "go",
      "args": ["run", "./cmd/imprint-mcp", "--project", "${workspaceFolder}"],
      "cwd": "/absolute/path/to/imprint"
    }
  }
}
```

### Claude Desktop

Edit `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS) or the platform-equivalent config:

```json
{
  "mcpServers": {
    "imprint": {
      "command": "imprint-mcp",
      "args": ["--global"]
    }
  }
}
```

Restart the host after changing MCP config. Merge [docs/examples/cursor-mcp.json](examples/cursor-mcp.json) into `.cursor/mcp.json` manually — `imprint init` writes editor rules only.

## Verify

```bash
# Build
go build -o imprint-mcp ./cmd/imprint-mcp

# Manual smoke (host normally owns stdio; this just checks startup)
imprint-mcp --version

# Run tests
go test ./internal/mcp/...
```

In Cursor: Settings → MCP → confirm **imprint** is connected; ask the agent to `find` with a scope tag you use in the vault.

## Cursor tool catalog

Cursor snapshots `tools/list` under the project MCP cache (e.g. `~/.cursor/projects/<id>/mcps/<server>/tools/*.json`). Reloading the server can keep an old snapshot, so the agent-facing catalog may omit `query_local` / `sources` even when the running `imprint-mcp` accepts them (`go test ./internal/mcp -run Schema`). Start a **new agent chat** after reload, or delete that cache folder, so `ListTools` is what the agent sees. Extra arguments still reach the server if the host does not strip them.

## See also

- [README.md](../README.md) — vault layout, CLI reference, Cursor rule via `imprint init`
- [correction.md](correction.md) — write loop and worked examples
- [README.zh.md](../README.zh.md) — 中文主文档
- [docs/mcp.zh.md](mcp.zh.md) — 本文中文版
