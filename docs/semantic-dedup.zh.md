# 语义去重门禁

识别对现有 active 规则的改述。**可选**：在 `~/.imprint/embed.yaml` 设 `enabled: true` 启用。sidecar 缺席或响应慢时，`add` 仍会拒绝完全相同的规则，其余照常写入——**写入永远不会因 embedder 而阻塞**。

门禁有两个消费者：**写路径**（拒或放）和**读路径**（语义召回抬升）。两者共用同一个 embedder 和同一个向量存储。

## 两道查重

| 查重 | 何时运行 | 拒绝什么 |
| --- | --- | --- |
| 精确匹配 | 始终运行，本地完成，先于 embedder | claim 文本相同（忽略大小写和首尾空白）且至少有一个共同 scope 标签的 active 规则 |
| 语义门禁 | sidecar 有响应时 | 被 `/relate` 判为 entailment 的改述 |

用词重合不能说明重复："Prefer tabs over spaces" 与 "Prefer spaces over tabs" 用词相同，政策相反。因此措辞、词序、否定或条件不同的 claim 都交给语义门禁判断；门禁不可用时，它们各自写成独立规则。

只看余弦同样分不开这几组，所以由 `/relate` 做最终判断。60 对标定样本的余弦分布：

| 组       | 中位数 | 最小   | 最大   | 备注                                                       |
| -------- | ------ | ----- | ----- | ---------------------------------------------------------- |
| 真重复   | 0.823  | 0.652 | 0.932 | "Always X" ↔ "X is required"——同一政策不同词面         |
| 反义冲突 | 0.753  | 0.492 | 1.000 | "Prefer tabs" ↔ "Prefer spaces"——对立政策               |
| 无关     | 0.528  | 0.432 | 0.644 | 不同话题                                                   |

验收对
`"Go exported identifiers must use PascalCase"` ↔
`"Exported things use Pascal Case naming"`
余弦约 0.71，高于 `duplicate_threshold`（0.65），由 `/relate` 打分判定。

## 架构

```
┌──────────────────────────── imprint (Go) ────────────────────────────┐
│                                                                       │
│  pkg/imprint/write_guard.go                                           │
│        │                                                              │
│        │   claims (字符串)                                            │
│        ▼                                                              │
│  pkg/imprint/embed.go  (Embedder 接口、阈值)                          │
│        │                                                              │
│        ▼                                                              │
│  internal/embed/client.go  (HTTP 客户端，2s 超时，连接池)            │
│        │                                                              │
└────────┼──────────────────────────────────────────────────────────────┘
         │  POST /embed   {"texts":[...]}
         │  GET  /health
         ▼
┌──── imprint-embed-sidecar (Python，外部进程) ────────────────────────┐
│  server.py                                                           │
│      │   ThreadingHTTPServer，懒加载模型                            │
│      ▼                                                              │
│  fastembed + onnxruntime                                             │
│      │   模型 id 来自 imprint.plugin.json configSchema               │
│      ▼                                                              │
│  响应: {"vectors":[[...]], "dim":N, "model":"<sidecar id>"}           │
└─────────────────────────────────────────────────────────────────────┘

                        ┌─────────────────────────────┐
                        │  internal/vault/sqlite      │
                        │  表: rule_vectors           │
                        │  (rule_id, model, dim,      │
                        │   vec BLOB, updated_at)     │
                        └─────────────────────────────┘
```

Go 二进制**没有** ONNX / fastembed / sentence-transformers 任何依赖。向量由 sidecar 产生，落库到 `rule_vectors`。Go 客户端只发送文本。`rule_vectors.model` 取自 `GET /health` 与 `POST /embed` 响应里的 `model`。

## 生命周期

embed 是**单例 daemon**。`imprint up` / `down` 既不起也不停。进程由 MCP（或 `imprint plugin start embed`）管；停它用 `imprint plugin stop embed`。

| 阶段 | 发生了什么 |
| --- | --- |
| `imprint-mcp` | 全局 embed 启用时：对配置端口 `GET /health`。不健康 → MCP 启动时 fork 一次。已健康 → 复用，不拉第二个进程。关编辑器**不会**停 sidecar（没有 parent watch）；下次 MCP 启动时若仍健康就复用。 |
| `embed prepare` | **前台**下载并加载 embed + relate 权重（终端可见 HF/tqdm 进度），不起 HTTP。新机或换模型后跑一次。 |
| `plugin start embed` | **每次先 stop 再 fork**（端口上无论谁在听都会被杀）。等待 `ready` 期间把 **sidecar.log** 流到 stderr。CLI 退出后新进程继续活着。 |
| `plugin stop embed` | 清掉配置端口上的 LISTEN 进程。 |
| CLI `add` / `find` | 只打 HTTP，不 fork。连接拒绝 → 仅精确匹配。 |
| `up` | 起 host / shelves / desk。**不起也不停** embed。探测端口：在跑就报 running，否则给 start 提示。 |
| `down` | 停 host / desk。embed 继续跑。提示：`imprint plugin stop embed`。 |
| 稳态 | Go 客户端复用 keep-alive；`run.sh` warm 后 sidecar 在内存缓存 embed + relate |
| 冷启动 | 新机首次可能把权重下到 `~/.cache/imprint/models`。建议先 **`imprint embed prepare`** 看全下载进度；`plugin start` 时 `run.sh` 仍会 **--warm**。`GET /health` 的 **`ready: true`** 表示可接 write。未 ready 时按降级处理（仅精确匹配）。国内网络：CLI 在访问不了 huggingface.co 时会自动设 `HF_ENDPOINT=https://hf-mirror.com`，并关闭 HF XET（否则大文件会 401/假死）；也可手动 `export IMPRINT_HF_ENDPOINT=https://hf-mirror.com` |
| plugin start / MCP | 最多等 **180s** 直到 embed **`ready`**（不是只看 HTTP 200） |

无崩溃恢复。MCP 只在进程启动时 probe 一次，之后被杀掉不会自动再起。中途挂掉时，写路径降级为仅精确匹配。

## 写时门禁

每次 `add` 都跑同一序列，遇到第一个拒绝即停止：

```mermaid
flowchart TD
    A["add(claim, scope, text, ...)"] --> B{隐私扫描}
    B --拒绝--> R1["WriteGuardError<br/>code: privacy_rejected"]
    B --通过--> C{source 路径<br/>是否允许?}
    C --否--> R2["WriteGuardError<br/>code: privacy_rejected"]
    C --是--> D{共同 scope 内<br/>有精确匹配?}
    D --是--> R3["WriteGuardError<br/>code: duplicate<br/>+ Candidates"]
    D --否--> E{sidecar 存活?}
    E --否--> I[UpsertRuleVector<br/>+ InsertRecord]
    DEC{len duplicates > 0?}
    E --是--> F["embed.Embed(claim)<br/>store.RuleVectors(model)<br/>→ qvec, vectors"]
    F --> G{cosine >= duplicate_threshold?}
    G --否--> DEC
    G --是--> H["POST /relate<br/>（可选双向合并）"]
    H --contradiction >= min--> AD["advisory +=<br/>暴露给 LLM,<br/>不拒"]
    H --entailment >= min--> BLK["duplicates +=<br/>blocking 候选"]
    H --否则, cos >= high_cos--> BLK
    H --否则--> DEC
    AD --> DEC
    BLK --> DEC
    DEC --是--> R3
    DEC --否--> I
    I --> OK["AddResult{ id, confidence,<br/>similar: advisory }"]
```

### 各闸规格

| # | 闸        | 阈值     | 是否硬拒 | 是否依赖 sidecar | 抓什么                       |
| - | --------- | -------- | -------- | ---------------- | ---------------------------- |
| 1 | 隐私扫描 | 正则 + 字段分级 | 是（按 field/kind） | 否 | PII、密钥、凭据式数据；claim/reason 较松，text/evidence 较严 |
| 2 | source 路径 | 白名单 | 是       | 否               | 禁用路径、vault 外的写入       |
| 3 | 精确匹配  | 文本相同 + 共同 scope 标签 | 是 | 否    | 同一 claim，忽略大小写和首尾空白 |
| 4 | 余弦 | `duplicate_threshold`（默认 0.65） | 进入 relate 池 | 是 | 改述、句式重构 |
| 5 | relate | `relate_*_min` | entail → 拒写；contradiction → advisory | 是 | 对立政策 |
| 6 | 高余弦 | `duplicate_high_cosine_block`（0=关） | NLI neutral 但 cos 极高仍拒写 | 是 | 如 `%w`/gofmt 改述 |

**判定顺序（Go）：** contradiction ≥ `relate_contradiction_min` → advisory；否则 entailment ≥ `relate_entailment_min` → 拒写；否则若 `duplicate_high_cosine_block` > 0 且 cosine ≥ 该值 → 拒写。`relate_bidirectional: true` 时正反 `/relate` 取 max(contradiction/entailment) 再判定。阈值在 `~/.imprint/embed.yaml`；sidecar 只出分。`/relate` 报错或 relate 未启用时，只越过余弦阈值的候选不拒写；`duplicate_high_cosine_block` > 0 时高余弦仍拒写。此时记 telemetry `relate_unavailable`。

### 标定

`calibrate.py` 扫 T/C/E；`eval_gate.py --bidirectional --high-cos-block …` 在同一组 60 对样本上调 `duplicate_high_cosine_block`：`/relate` 正常时，0.80 能拦下全部 20 对重复且不误拦冲突，设为 0 会漏 2 对；但部分冲突对的余弦也超过 0.80，开启后一旦 `/relate` 不可用就会被误拒，所以默认为 0；`scripts/embed-eval-batch.py` 做真实 `add` 回归。换模型后三者至少跑前两个。

### Relate 闸 —— sidecar `POST /relate`

余弦过阈值之后，Go 把 claim 对 batch 到 sidecar；返回 cross-encoder 的
contradiction / entailment 等概率。relate 模型由 sidecar 自己的 `imprint.plugin.json`
`configSchema.relate_model.default` 声明。**阈值只在 embed.yaml**，sidecar 只出分。
`~/.imprint/embed.yaml` 把 `relate_model` 设为 `off`、`none` 或 `false` 时关闭 `/relate`。省略该键则按 schema 默认开启。

安装：clone [imprint-embed-sidecar](https://github.com/SteamedBread2333/imprint-embed-sidecar)，跑 `./scripts/setup.sh`，在 `~/.imprint/embed.yaml` 里 `package` 指向该目录（建议绝对路径）。项目 `imprint.yaml` 勿再写 `plugins.embed`。改模型后重跑 `calibrate.py`。

## Advisory 旁路 —— `AddResult.Similar`

相似度高但 `/relate` contradiction ≥ `relate_contradiction_min` 时，候选进 `AddResult.Similar` 而非 `duplicates`。**写入成功**，期待 LLM 暴露冲突并调 `link --conflicts`（或 `supersede` / `forget`）。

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

| `similar` 的消费者 | 做了什么                                              |
| ------------------ | ----------------------------------------------------- |
| LLM agent          | 问用户；同意则调 `link --conflicts`                    |
| `find` / `rankScore` | 忽略——advisory 只在写路径生效                        |
| Telemetry          | 发 `Op: "embed_advisory"`，附 rule-hit 数量           |

**没有自动裁决机制。** 极性闸的职责是阻止硬拒，不是替用户决策。

## 读路径的语义召回

`find --query "..."` 在词法零命中时落到一个地板分数。语义层在余弦 ≥ 0.55（低于去重阈值，因为召回不会拦截任何写入）时把地板抬起来——**词法命中永远排在语义命中前面**，这一层只救 BM25 漏的：

```mermaid
flowchart LR
    Q["query"] --> T1[BM25 over<br/>claim / scope /<br/>evidence / query_local / body]
    T1 --> R1[rankScore<br/>ss, qs]
    R1 --> C{qs == 0?}
    C --否--> DONE["词法排序,<br/>scope AND 过滤"]
    C --是--> F{sidecar 存活?}
    F --否--> FLOOR["0.3 * confidence<br/>(零命中地板)"]
    F --是--> S["embed.Embed(query)<br/>cosine(qvec, rule_vec)"]
    S --> T{cosine >= 0.55?}
    T --否--> FLOOR
    T --是--> LIFT["0.3 * cosine *<br/>confidence * confidence<br/>(抬离地板)"]
    LIFT --> DONE
    FLOOR --> DONE
    DONE --> P[penalizeConflicts<br/>较弱侧 x 0.5]
    P --> OUT[FindHit topK]
```

语义召回抬升**永远排在词法命中后面**。语义层只做"救援"，不抢词法风头。读路径**没有极性闸**——反义对给 agent 看是有用的上下文，让 LLM 仲裁"该信哪个"。

## 静默降级

每次 embed 调用受 `embedTimeout = 2s` 限制。语义：

| sidecar 状态                  | 写门禁行为                                       |
| ----------------------------- | ------------------------------------------------ |
| 启用 + 健康                   | 精确匹配 + 余弦 + relate                          |
| 启用 + 调用超时                | 仅精确匹配；telemetry `Op: "embed_unavailable"`   |
| 启用 + sidecar 中途崩         | 仅精确匹配（下一次调用重连或失败）               |
| 启用 + `/relate` 报错或未启用 | 精确匹配；`duplicate_high_cosine_block` > 0 时高余弦仍拒写；telemetry `relate_unavailable` |
| 禁用（`enabled: false`）       | 仅精确匹配；无 telemetry                          |

**写入永远不会因 sidecar 不可用而失败**——这是本子系统唯一的不变量。写入精度会降（改述和调换词序的重复会写成新规则），可用性永远保。

回归测试是 `TestEmbedUnavailableStillWrites` 与 `TestRelateTimeoutStillWrites`。

## 数据落在哪里

| 落在                                | 内容                                                        |
| ----------------------------------- | ----------------------------------------------------------- |
| `<vault>/vault.db`（表 `rule_vectors`；默认在 `~/.imprint/projects/<hash>/`） | (rule_id, model, dim, vec BLOB, updated_at)              |
| `~/.cache/imprint/models/`          | sidecar embed 与 relate 模型的 ONNX 权重                   |
| `~/.imprint/plugins/embed/venv`     | 含 fastembed + onnxruntime 的 Python venv                    |

向量随 vault 走（项目-local），所以门禁在 global + project vault 都生效。模型权重和 venv 在用户家目录下，所有 imprint vault 共享。

## 单实例约束

embed sidecar 是**单例**——一个进程、一个模型、一个端口（4174）。这是**架构上限**而不是 bug，但值得显式写下来，因为它界定了 embed 能做什么。

**所有 imprint vault 都共享：**

- 一个模型——id 来自 `GET /health`；每个 vault 的 `rule_vectors.model` 列等于这个 id
- 一个端口（4174）——同一时刻只能有一个 embed 进程在跑
- 一个向量空间——维数来自 embed 响应；cosine 比较假设两边向量出自同一模型

**为什么不会"项目间窜台"：**

1. sidecar 是纯推理服务。**它不读任何 vault，不查任何规则，不带任何项目状态**。两个不同项目目录的 CLI 调用，对同一段文本返回相同的向量。
2. 向量存在项目 vault 的 SQLite 文件中（表 `rule_vectors`；默认 `~/.imprint/projects/<hash>/vault.db`）。每个 vault 是独立的 SQLite 文件，向量不共用跨项目库。
3. 消费向量的 Go 代码（`mergeEmbedDuplicatesVec`、`rankScore`）**只读调用进程自己的 vault**——项目 A 的 `find` 永远不会看到项目 B 的 `rule_vectors`。

**单实例禁掉了什么 + 怎么绕：**

| 约束                                       | 绕法                                                                  |
| ------------------------------------------ | --------------------------------------------------------------------- |
| 不能给不同 vault 服务不同模型              | 所有 vault 共享 sidecar 的模型；换模型会让所有 vault 的 `rule_vectors` 全部失效，需全量 backfill |
| 不能在同一台机起两个不同模型的 embed       | 只有一个模型胜出；输的那个配的 embed 配置照常，但每次 embed 调用都拿 2s 超时错误 |
| 不能跨 vault 做向量查询（不同 vault 模型不同） | 不支持跨 vault find；想跨项目查，得动 **规则数据**本身（如全局 personal vault），不是动向量层 |

**运维铁律：**

- 一台机器只有一个 `imprint-embed-sidecar` 进程，不管用户家目录下挂了多少 vault 和项目。4174（或 `plugins.embed.config.port`）同一时刻只能有一个监听者。
- `imprint-mcp` **会复用**已健康的监听：启动时 health probe 通过就 return，不 fork。
- `imprint plugin start embed` **不会复用**：先停掉占着该端口的进程，再 fork 一个新的。
- `imprint up`、`imprint down` **都不碰** embed。起停只用 `imprint plugin start embed` / `imprint plugin stop embed`。
- 多模型意味着把 sidecar 改造成**路由器**——按模型分派或代理到子进程。当前不在范围。

## Trace 串链路

门禁发的每个事件都带 `trace_id`（crypto/rand 出的 12 hex 字符）。一次 `add` 的 trace 链：

```
add  trace=873d4cb1895d
├─ embed_unavailable     （sidecar 不健康时跳过）
├─ embed_advisory        （relate contradiction 高时）
├─ embed                 （健康路径总发）
└─ add                   （最终事件）
```

看到 `embed_advisory` 事件但没后续 `link` 事件——是 agent 跳过契约步骤的信号：反义对进了库但没立 `conflicts_with` 边，`find` 的冲突惩罚逻辑对该对静默。

## 调优

| 旋钮                                | 默认值 | 位置                          | 备注                                                       |
| ----------------------------------- | ------ | ----------------------------- | ---------------------------------------------------------- |
| `duplicate_threshold` | 0.65 | `~/.imprint/embed.yaml` | `calibrate.py` |
| `relate_contradiction_min` | 0.40 | `embed.yaml` | ≥ → advisory |
| `relate_entailment_min` | 0.35 | `embed.yaml` | ≥ → 拒写（contradiction 低时） |
| `relate_bidirectional` | true | `embed.yaml` | 正反 relate 合并 |
| `duplicate_high_cosine_block` | 0 | `embed.yaml` | **0** 关闭；`eval_gate.py` 调 |
| `relate_model` | 省略（sidecar schema） | `embed.yaml` | `off` / `none` / `false` 关闭 `/relate` |
| `timeout_seconds` | 5 | `embed.yaml` | 单次 HTTP |
| `port` | 4174 | `embed.yaml` | 与 sidecar 一致 |

embed 模型 id 是 sidecar `imprint.plugin.json` 里的 `configSchema.model.default`。`GET /health` 与 `POST /embed` 报告该 id，并作为 `rule_vectors.model` 的键。`embed.yaml` 放端口、超时和阈值。

缺省值见 `pkg/imprint/embed.go`。

## 重标定

1. `calibrate.py` — T/C/E  
2. `eval_gate.py --bidirectional --high-cos-block 0.80`  
3. `python3 scripts/embed-eval-batch.py` — vault 回归