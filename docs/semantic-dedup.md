# Semantic duplicate gate

The write-time gate that catches paraphrases of an active rule. Optional:
enabled in `~/.imprint/embed.yaml` (`enabled: true`). When the sidecar is
absent or slow, `add` still rejects exact duplicates and writes everything
else — **the write never blocks on the embedder**.

The gate has two consumers: the **write path** (reject or admit) and the
**read path** (semantic recall lift). Both share the same embedder and the
same vector store.

## Two duplicate checks

| Check | Runs | Rejects |
| --- | --- | --- |
| exact match | always, locally, before the embedder | an active rule with the same claim text (ignoring case and surrounding whitespace) and at least one shared scope tag |
| semantic gate | when the sidecar answers | a paraphrase that `/relate` scores as entailment |

Word overlap is not a duplicate signal: "Prefer tabs over spaces" and
"Prefer spaces over tabs" use the same words for opposite policies. Claims
that differ in wording, order, negation, or condition therefore go to the
semantic gate, and are written as separate rules when it is unavailable.

Cosine alone does not separate the groups either, which is why `/relate`
makes the decision. Cosine on the 60 calibration pairs:

| Group     | Median | Min   | Max   | Notes                                                       |
| --------- | ------ | ----- | ----- | ----------------------------------------------------------- |
| Duplicate | 0.823  | 0.652 | 0.932 | "Always X" ↔ "X is required" — same policy, different words |
| Conflict  | 0.753  | 0.492 | 1.000 | "Prefer tabs" ↔ "Prefer spaces" — opposite policy            |
| Unrelated | 0.528  | 0.432 | 0.644 | Different topics                                             |

The acceptance pair
`"Go exported identifiers must use PascalCase"` ↔
`"Exported things use Pascal Case naming"`
has cosine ≈ 0.71: above `duplicate_threshold` 0.65, so `/relate` scores it.

## Architecture

```
┌──────────────────────────── imprint (Go) ────────────────────────────┐
│                                                                       │
│  pkg/imprint/write_guard.go                                           │
│        │                                                              │
│        │   claims (strings)                                           │
│        ▼                                                              │
│  pkg/imprint/embed.go  (Embedder interface, thresholds)               │
│        │                                                              │
│        ▼                                                              │
│  internal/embed/client.go  (HTTP client, 2s timeout, connection pool) │
│        │                                                              │
└────────┼──────────────────────────────────────────────────────────────┘
         │  POST /embed   {"texts":[...]}
         │  GET  /health
         ▼
┌──── imprint-embed-sidecar (Python, external process) ────────────────┐
│  server.py                                                           │
│      │   ThreadingHTTPServer, lazy model load                      │
│      ▼                                                              │
│  fastembed + onnxruntime                                             │
│      │   model id from imprint.plugin.json configSchema             │
│      ▼                                                              │
│  responses: {"vectors":[[...]], "dim":N, "model":"<sidecar id>"}      │
└─────────────────────────────────────────────────────────────────────┘

                        ┌─────────────────────────────┐
                        │  internal/vault/sqlite      │
                        │  table: rule_vectors        │
                        │  (rule_id, model, dim,      │
                        │   vec BLOB, updated_at)     │
                        └─────────────────────────────┘
```

The Go binary has **no** ONNX / fastembed / sentence-transformers dependency.
Vectors are produced by the sidecar and stored in `rule_vectors`. The Go
client sends texts only. `rule_vectors.model` is the `model` field from
`GET /health` and `POST /embed`.

## Lifecycle

Embed is a **singleton daemon**. `imprint up` / `down` never start or stop it.
MCP (or `imprint plugin start embed`) owns the process; stop it with
`imprint plugin stop embed`.

| Phase | What happens |
| --- | --- |
| `imprint-mcp` | If global embed is enabled: `GET /health` on the configured port. Unhealthy → fork once at MCP start. Healthy → reuse, no second process. Closing the editor does **not** stop the sidecar (no parent watch); the next MCP start reuses it if still healthy. |
| `embed prepare` | **Foreground** download + load of embed and relate weights (full HF/tqdm on your terminal). No HTTP server. Run after setup or when changing models. |
| `plugin start embed` | Always **stop then fork** (kills whoever holds the port). Streams **sidecar.log** to stderr while waiting for `ready`. The new process stays up after the CLI exits. |
| `plugin stop embed` | Frees the configured embed LISTEN port. |
| CLI `add` / `find` | HTTP client only. Never forks. Connection refused → exact match only. |
| `up` | Starts host / shelves / desk. Does **not** start or stop embed. Probes the port and reports running or a start hint. |
| `down` | Stops host / desk. Leaves embed running. Hint: `imprint plugin stop embed`. |
| steady | Go client reuses HTTP keep-alive; sidecar caches models in RAM after `run.sh` warm |
| cold start | First machine install may download weights into `~/.cache/imprint/models`. Prefer **`imprint embed prepare`** once so downloads show on the terminal; `run.sh` still runs `--warm` before listen on start. `GET /health` includes `"ready": true` when embed+relate are loaded. Until then, treat the gate as degraded (exact match only). When huggingface.co is unreachable, the CLI sets `HF_ENDPOINT=https://hf-mirror.com` and disables HF XET (avoids 401 / hung downloads); override with `IMPRINT_HF_ENDPOINT`. Relate prefetch skips unused ONNX bundles. |
| plugin start / MCP | Waits up to **180s** for embed `ready` (not just HTTP 200). |

There is no crash recovery. MCP probes once at process start and does not
restart a sidecar killed later. The write path degrades to the exact match
if the sidecar dies mid-session.

## Write-time gate

Every `add` call runs the same sequence and stops at the first rejection.

```mermaid
flowchart TD
    A["add(claim, scope, text, ...)"] --> B{privacy<br/>check}
    B --rejected--> R1["WriteGuardError<br/>code: privacy_rejected"]
    B --ok--> C{source paths<br/>allowed?}
    C --no--> R2["WriteGuardError<br/>code: privacy_rejected"]
    C --yes--> D{exact match<br/>in a shared scope?}
    D --yes--> R3["WriteGuardError<br/>code: duplicate<br/>+ Candidates"]
    D --no--> E{sidecar alive?}
    E --no--> I[UpsertRuleVector<br/>+ InsertRecord]
    DEC{len duplicates > 0?}
    E --yes--> F["embed.Embed(claim)<br/>store.RuleVectors(model)<br/>→ qvec, vectors"]
    F --> G{cosine >= duplicate_threshold?}
    G --no--> DEC
    G --yes--> H["POST /relate<br/>(optional bidirectional merge)"]
    H --contradiction >= min--> AD["advisory +=<br/>surface to LLM,<br/>do NOT reject"]
    H --entailment >= min--> BLK["duplicates +=<br/>blocking candidate"]
    H --else, cos >= high_cos block--> BLK
    H --else--> DEC
    AD --> DEC
    BLK --> DEC
    DEC --yes--> R3
    DEC --no--> I
    I --> OK["AddResult{ id, confidence,<br/>similar: advisory }"]
```

### Gate-by-gate specification

| # | Gate             | Threshold | Hard reject. | Sidecar dep. | What it catches              |
| - | --------------- | --------- | ------------ | ------------ | ---------------------------- |
| 1 | privacy check   | regex + field policy | yes (per field/kind) | no | PII, secrets, credential-like data; stricter on text/evidence |
| 2 | source paths    | allowlist | yes          | no           | denied paths / non-vault writes     |
|  3 | exact match     | same text + shared scope tag | yes | no        | the same claim, ignoring case and surrounding whitespace |
|  4 | cosine          | `duplicate_threshold` (default 0.65) | enters relate pool | yes | paraphrases, restructured sentences |
|  5 | relate (NLI)    | `relate_*_min` in yaml | entail → block; contradiction → advisory | yes | opposite policy pairs |
|  6 | high cosine     | `duplicate_high_cosine_block` (0 = off) | block when NLI neutral but cos very high | yes | `%w`/gofmt-style paraphrases |

**Decision order (Go, after cosine ≥ threshold):** contradiction ≥
`relate_contradiction_min` → **advisory**; else entailment ≥
`relate_entailment_min` → **block**; else if `duplicate_high_cosine_block` > 0
and cosine ≥ that value → **block**; else pass. With
`relate_bidirectional: true`, forward and reverse `/relate` scores merge
(max contradiction, max entailment) before this logic. Thresholds live in
`~/.imprint/embed.yaml` — the sidecar returns scores, not decisions.
When `/relate` errors or relate is disabled, candidates that only cleared
the cosine threshold are not blocked. `duplicate_high_cosine_block` > 0 still
blocks those. Telemetry records `relate_unavailable`.

### Calibration

Run `imprint-embed-sidecar/calibrate.py` for grid picks on
`duplicate_threshold`, `relate_contradiction_min`, and `relate_entailment_min`.
Run `imprint-embed-sidecar/eval_gate.py --bidirectional --high-cos-block …`
on the same 60-pair sample set to tune `duplicate_high_cosine_block`. With
`/relate` healthy, 0.80 blocks all 20 sample duplicates and no conflict; at 0
it misses 2 of the 20. Some conflict pairs also exceed 0.80, so with the block
on they are rejected whenever `/relate` is unavailable. The default is 0.
Run `scripts/embed-eval-batch.py` for end-to-end `imprint add` checks.
**Do not change knobs without re-running these on your model.**

### Relate gate — embed sidecar `POST /relate`

After cosine similarity, Go batches claim pairs to the sidecar. The sidecar returns softmax probabilities (typically
`contradiction`, `neutral`, `entailment`) from the relate model declared in
its `imprint.plugin.json` `configSchema.relate_model.default`. **Thresholds
live only in embed.yaml** — the sidecar returns scores, not decisions.
`~/.imprint/embed.yaml` sets `relate_model` to `off`, `none`, or `false` to
leave `/relate` off. An omitted key leaves relate on at the schema default.

Install: clone [imprint-embed-sidecar](https://github.com/SteamedBread2333/imprint-embed-sidecar),
run `./scripts/setup.sh` (venv under `~/.imprint/plugins/embed/venv`), and set
`package` in `~/.imprint/embed.yaml` to that repo path (absolute recommended).
Project `imprint.yaml` must not contain `plugins.embed` (legacy keys are ignored with a warning).
Run `calibrate.py` after model changes.

## Advisory path — `AddResult.Similar`

When cosine is high but `/relate` contradiction ≥
`relate_contradiction_min`, the candidate lands in `AddResult.Similar` instead
of `duplicates`.
**The write succeeds**, the LLM is expected to surface the conflict to the
user and call `link --conflicts` (or `supersede` / `forget`).

```json
{
  "id": "r-2026-09-23-005",
  "confidence": 0.6,
  "path": "...",
  "similar": [
    { "id": "r-2026-09-23-003", "score": 0.927, "claim": "Use tabs for indentation" }
  ]
}
```

| Consumer of `similar` | What it does                                          |
| --------------------- | ----------------------------------------------------- |
| LLM agent             | Asks the user; on consent calls `link --conflicts`    |
| `find` / `rankScore`  | Ignores it — advisories are write-only                |
| Telemetry             | Emits `Op: "embed_advisory"` with the rule-hit count  |

**There is no automatic resolution.** The relate gate's job is to
prevent a hard reject, not to decide for the user.

## Read-time semantic recall

`find --query "..."` falls back to a zero-lexical-hit floor when nothing
matches lexically. The semantic layer raises the floor when cosine ≥ 0.55
(below the duplicate threshold, because recall never blocks anything) —
**lexical hits always outrank semantic ones**, this layer only rescues rules
the BM25 pass missed.

```mermaid
flowchart LR
    Q["query"] --> T1[BM25 over<br/>claim / scope /<br/>evidence / query_local / body]
    T1 --> R1[rankScore<br/>ss, qs]
    R1 --> C{qs == 0?}
    C --no--> DONE["lexical rank,<br/>scope AND filter"]
    C --yes--> F{sidecar alive?}
    F --no--> FLOOR["0.3 * confidence<br/>(zero-hit floor)"]
    F --yes--> S["embed.Embed(query)<br/>cosine(qvec, rule_vec)"]
    S --> T{cosine >= 0.55?}
    T --no--> FLOOR
    T --yes--> LIFT["0.3 * cosine *<br/>confidence * confidence<br/>(lifts off floor)"]
    LIFT --> DONE
    FLOOR --> DONE
    DONE --> P[penalizeConflicts<br/>x 0.5 on weaker side]
    P --> OUT[FindHit topK]
```

A semantic recall lift **always ranks below** a lexical hit. The semantic
layer is rescue-only: it surfaces what BM25 missed, not what BM25 found.
No relate gate at read time — an opposing-policy pair is still useful context
for the agent to see; we let the LLM arbitrate which to follow.

## Silent degradation

Every embed call is bounded by `embedTimeout = 2s`. The semantics:

| sidecar state                | write gate behavior                                  |
| ---------------------------- | ---------------------------------------------------- |
| enabled, healthy             | exact match + cosine + relate                        |
| enabled, call times out      | exact match only; telemetry `Op: "embed_unavailable"` |
| enabled, sidecar crashed     | exact match only (the next call reconnects or fails) |
| enabled, `/relate` errors or relate disabled | exact match, plus high-cosine block when `duplicate_high_cosine_block` > 0; telemetry `relate_unavailable` |
| disabled (`enabled: false`)  | exact match only; no telemetry                       |

**A write never fails because the sidecar is unavailable.** That is the
single invariant this subsystem promises. The write degrades in
precision — paraphrases and reordered duplicates are written as new rules —
but never in availability.

`TestEmbedUnavailableStillWrites` and `TestRelateTimeoutStillWrites` are the
regression tests.

## What is stored where

| Lives in                                | Contents                                                     |
| --------------------------------------- | ------------------------------------------------------------ |
| `<vault>/vault.db` (table `rule_vectors`; default under `~/.imprint/projects/<hash>/`) | (rule_id, model, dim, vec BLOB, updated_at)              |
| `~/.cache/imprint/models/`              | ONNX weights for the sidecar embed and relate models         |
| `~/.imprint/plugins/embed/venv`         | Python venv with fastembed + onnxruntime                     |

The vector stays with the vault (project-local) so the gate works on
global + project vaults. Model weights and venv live under the user
home and are shared across all imprint vaults.

## Single-instance constraint

The embed sidecar is a **singleton** — one process, one model, one port
(4174). This is an architectural ceiling, not a bug, and it is worth
naming explicitly because it bounds what users can do with embed.

**What every imprint vault gets, regardless of project:**

- one shared model — the id from `GET /health`; every vault's
  `rule_vectors.model` matches that id
- one shared port (4174) — only one embed process can be alive at a time
- one shared vector space — dim comes from the embed response; cosine
  comparisons assume the same model emitted both vectors

**Why this is fine and never "crosses wires" between projects:**

1. The sidecar is a pure inference service. It never reads a vault,
   never queries a rule, never carries per-project state. Two CLI calls
   from two different project directories both produce the same answer for
   the same text.
2. Vectors are stored in the project vault SQLite file (table
   `rule_vectors`; default `~/.imprint/projects/<hash>/vault.db`). Each
   vault is a separate SQLite file; vectors do not share one cross-project
   database.
3. The Go code that consumes vectors (`mergeEmbedDuplicatesVec`,
   `rankScore`) reads only the calling process's own vault, so project A's
   `find` never sees project B's `rule_vectors`.

**What single-instance forbids, and how to work around it:**

| Constraint                                        | Workaround                                            |
| ------------------------------------------------- | ----------------------------------------------------- |
| Cannot serve different models per vault           | All vaults share the sidecar's model; switching it orphans every `rule_vectors` row in every vault and triggers a full backfill |
| Cannot run two embers with different models on the same machine | One model wins; the loser writes its configurations and gets a clear 2s timeout error on every embed call |
| Cannot query vectors across vaults (different per-vault `model`) | Cross-vault find is not supported; if you need it, the rule data itself must move (e.g. global personal vault), not the vector store |

**Operational rules:**

- One `imprint-embed-sidecar` process per machine, no matter how many
  vaults or projects live under the user's home. Only one listener can
  bind 4174 (or `plugins.embed.config.port`).
- `imprint-mcp` **reuses** a healthy listener: the startup health probe
  returns and it does not fork.
- `imprint plugin start embed` does **not** reuse: it stops whatever
  holds that port, then forks a new process.
- `imprint up` and `imprint down` do **not** touch embed. Start or stop
  it only with `imprint plugin start embed` / `imprint plugin stop embed`.
- Multi-model support means re-architecting the sidecar as a **router**
  that spawns or proxies per-model child processes. That is out of scope
  for the current single-model design.

## Trace correlation

Every event the gate emits carries a `trace_id` (12 hex chars from
crypto/rand). One `add` call produces a trace like:

```
add  trace=873d4cb1895d
├─ embed_unavailable     (skipped if sidecar healthy)
├─ embed_advisory        (relate contradiction advisory)
├─ embed                 (always, on healthy path)
└─ add                   (final event)
```

If you see an `embed_advisory` event with no follow-up `link` event from
the agent, that is a signal the agent skipped the contract step — the
antonym pair sits in the vault without a `conflicts_with` edge and the
conflict-penalty logic in `find` is dormant for that pair.

## Tuning

| Knob                                | Default | Where                          | Notes                                                       |
| ----------------------------------- | ------- | ------------------------------ | ----------------------------------------------------------- |
| `duplicate_threshold` | 0.65 | `~/.imprint/embed.yaml` `config` | `calibrate.py` grid |
| `relate_contradiction_min` | 0.40 | `embed.yaml` | At or above → advisory |
| `relate_entailment_min` | 0.35 | `embed.yaml` | At or above → block (if contradiction low) |
| `relate_bidirectional` | true | `embed.yaml` | Merge forward + reverse `/relate` |
| `duplicate_high_cosine_block` | 0 | `embed.yaml` | **0** disables; tune with `eval_gate.py` |
| `relate_model` | omit (sidecar schema) | `embed.yaml` | `off` / `none` / `false` disables `/relate` |
| `timeout_seconds` | 5 | `embed.yaml` | Per embed/relate HTTP call |
| `port` | 4174 | `embed.yaml` | Must match sidecar listen |

The embed model id is `configSchema.model.default` in the sidecar
`imprint.plugin.json`. `GET /health` and `POST /embed` report it, and that
string keys `rule_vectors.model`. `embed.yaml` holds port, timeout, and thresholds.

Go defaults mirror yaml when fields are omitted (`pkg/imprint/embed.go`).

## Re-calibration

After a model or sidecar upgrade:

1. `calibrate.py` — cosine + relate grid for T / C / E  
2. `eval_gate.py --bidirectional --high-cos-block 0.80` — full 60-pair semantic gate  
3. `IMPRINT_BIN=imprint python3 scripts/embed-eval-batch.py` — vault `add` regression