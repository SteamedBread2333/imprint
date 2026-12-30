# imprint MCP 服务

> **上手：** [README.zh.md](../README.zh.md#快速开始) — 安装、`imprint init`、可选 MCP。  
> 本文是**参考**（工具列表、参数、挂载示例）。

**imprint-mcp** 经 [MCP](https://modelcontextprotocol.io/)（stdio）暴露 vault + shelves 操作。**CLI 可读写 vault；要完整使用 shelves（文档召回、规则↔文档关联），必须挂载 MCP。**

## MCP vs CLI

| 能力 | MCP（shelves 开） | CLI `imprint --json` |
| --- | --- | --- |
| 写规则 + `sources` | `add` / `supersede` | `add` / `supersede` `--sources '[{"path":…,"heading":…}]'` |
| 写代码前召回 | `find(scope, query[, query_local][, paths])` → rules + **documents** + **links** | `find --json` → 与 MCP `full:true` 相同的结构；可选 `--paths` |
| 查规则文档依据 | `get r-…` → 紧凑来源指针；`full:true` → 正文 | `get r-…` → vault only |
| 查 chunk 被哪些规则引用 | `get <chunk-id>` → **referenced_rules** | 不支持 |
| 规则关系图 | desk `/` | host `GET /graph` |

**CLI** `find` / `get`：vault 字段（见上表）。**智能体**写代码前召回：MCP。

## 关联方式

### 规则 ↔ 规则（vault，持久）

| 字段 | 方向 | 写入 | 读取 |
| --- | --- | --- | --- |
| `supersedes` | 新 → 旧 | `supersede` | `get`, `/graph`, desk `/` |
| `related` | rule → rule | `link`、`add`（Go API） | 同上 |
| `conflicts_with` | rule → rule | `link`、`add`（`conflicts`） | 同上 |
| `referenced_by` | 反向 | 自动 | `get r-…` |

### 规则 ↔ 文档（持久）

| 名称 | 方向 | 写入 | 读取（MCP / host / desk） |
| --- | --- | --- | --- |
| **`sources`** | rule → doc | `add` / `supersede` 传 `[{path, heading?, chunk?}]` — 只写 vault | `get r-…` → **`resolved_sources`** |
| **`referenced_rules`** | doc → rule | 自动（vault `sources` 反查） | **`get <chunk-id>`** |

### `find` 的 `links`（当次有效，不持久）

| `kind` | 含义 |
| --- | --- |
| `sources` | vault `sources` 指向本次命中的 chunk |
| `co_search` | 同 query 下 rules 与 documents BM25 共现 — 辅助判断，**不写回 vault** |

详见 [imprint-shelves-linking.zh.md](imprint-shelves-linking.zh.md)。

## 架构

```mermaid
flowchart LR
  subgraph host [MCP 宿主]
    Agent[智能体]
  end
  subgraph proc [imprint-mcp]
    MCP[MCP stdio]
    Vault[Vault]
    Shelves[Shelves 索引]
    MCP --> Vault
    MCP --> Shelves
  end
  subgraph disk [磁盘]
    Memory["~/.imprint/projects/…/vault.db"]
    Cache["…/state/shelves.db"]
    Roots["roots 下 .md"]
  end
  Agent <-->|find · add · get| MCP
  Vault --> Memory
  Shelves --> Cache
  Shelves -.->|rebuild| Roots
```




| 层级        | 作用                                                                            |
| --------- | ----------------------------------------------------------------------------- |
| **宿主**    | Cursor、Claude Desktop 等启动 `imprint-mcp`，经 stdin/stdout 通信。                    |
| **工具**    | vault 命令对应 MCP 工具（`find`、`add` …）。shelves 开时 MCP 与 CLI 的 `find` 共用同一 enrich 流程；**MCP** 还会 enrich `get`，**CLI** `get` 仅 vault。 |
| **Vault** | 默认 `~/.imprint/projects/<hash>/vault.db`（SQLite）；`find`/`get`/`add` 读写 claim、evidence、**sources**。 |
| **Shelves** | 读 `imprint.yaml` 的 `roots`；`find`+query 时 BM25 文档（`find_top_k` 截断、查询窗口 snippet）并返回 `documents`、`links`；`get chunk` 返回 `referenced_rules`。 |
| **判断**    | 新增 / 强化 / 替换 / 忽略 与是否写 **sources** 均由智能体负责。 |


日志只写 **stderr**，stdout 留给 MCP 帧。

## 安装

```bash
go install github.com/SteamedBread2333/imprint/cmd/imprint-mcp@latest
```

可执行文件在 **`$(go env GOPATH)/bin`**（常见 `~/go/bin`）。终端 CLI 需把该目录加入 shell 的 `PATH`。**Cursor  spawn MCP 时不读 `.zshrc`**，若 `command` 写 `"imprint-mcp"` 常会 **`spawn imprint-mcp ENOENT`**。解决：在 `.cursor/mcp.json` 里写 **绝对路径**（如 `/Users/you/go/bin/imprint-mcp`），或在条目上加 `"env": { "PATH": "/Users/you/go/bin:…" }`。

发行包中 `imprint-mcp` 与 `imprint` 并列。从源码构建需要 **Go 1.25+**（MCP SDK 依赖）。

## 服务参数

进入 MCP 模式前解析（未知参数会报错）：


| 参数               | 作用                                                                 |
| ---------------- | ------------------------------------------------------------------ |
| `--project PATH` | 项目根。vault 默认 `~/.imprint/projects/<hash>`；插件读 `imprint.yaml`。**Cursor 多根工作区请用这个。** 别名 `--root`。 |
| `--vault PATH`   | vault 目录。配合 `--project` 时，相对路径挂在项目根下。                              |
| `--global`       | 找不到 `imprint.yaml` 时对 cwd 使用同一套 `~/.imprint/projects/<hash>` 布局。 |
| `--version`      | 打印版本并退出。                                                           |
| `-h`, `--help`   | 打印用法并退出。                                                           |


环境变量：`IMPRINT_PROJECT`（同 `--project`）、`IMPRINT_VAULT`（无 `--project`/`--vault`/`--global` 时 CLI  walk-up）。

## 工具

每个工具返回 **格式化 JSON** 文本。失败时 `isError` 为 true。隐私或重复写入错误还会返回结构化 `code`、候选规则 id（如有）和处理 `hint`。


| 工具          | 对应 CLI              | 说明                                                                                    |
| ----------- | ------------------- | ------------------------------------------------------------------------------------- |
| `find`      | `imprint find`      | 默认紧凑返回规则 claim/计数和 `{rules,documents,links,conflict_set}`；可选 `query`、`query_local`、`top_k`（规则）。文档条数用 `shelves.config.find_top_k`（默认 2），snippet 为查询窗口（`snippet_runes` 默认 80）。仅审计时用 `full:true`。查询最多补一条降权 dormant `wake_candidate`；明确 `reinforce` 才唤醒。embed sidecar 开启时，零词法命中的规则仍会按语义召回（余弦 ≥ 0.55 抬离地板）；词法命中永远排在前面。 |
| `add`       | `imprint add`       | 必填 `claim`、`scope`、`text`；可选 `confidence`、`query_local`、`conflicts`、`sources`。疑似敏感数据、禁用 source 路径会被拒绝；与 active 规则重复也会被拒绝，包括共同 scope 内相同的 claim，以及 embed sidecar 开启时的改述。embed sidecar 开启时，结果里的 `similar` 列出咨询性近邻（同主题、极性相反）——先与用户确认，再二选一：`link`/`conflicts` 记录对立并共存，或 `supersede`。 |
| `reinforce` | `imprint reinforce` | `id` 与必填非空 `evidence`；可选 `query_local`。find 命中永不加分。 |
| `supersede` | `imprint supersede` | `old_id`、`claim`、`scope`；可选 `reason`、`text`、`query_local`（省略则继承）、`sources`（省略则继承）。新规则 **confidence** 按 `imprint.yaml` 的 `supersede.inheritance_alpha` 对高出 0.6 的缺口衰减（默认 0.20）。 |
| `link`      | `imprint link`      | `id` 加 `related` 和/或 `conflicts`（逗号分隔的已存在规则 id）。事后补边，幂等；`conflicts_with` 会让 find 降权对立对中较弱一侧。链接前先与用户确认对立关系。 |
| `forget`    | `imprint forget`    | `id`。 |
| `get`       | `imprint get`       | 规则默认折叠 evidence 与来源正文；`include_evidence:true` 搭配 `evidence_limit`（默认 3），`full:true` 仅用于审计。chunk get 不变。 |
| `list`      | `imprint list`      | 可选 `status`、`scope`、`query`、`min_confidence`、`since`、`limit`。   |
| `show`      | `imprint show`      | 可选 `limit`。                                                                           |
| `sweep`     | `imprint sweep`     | 可选 `decay_days`、`decay_amount`、`dormant_threshold`。                                   |


**未暴露：** `init`（一次性设置）、`export`、`report`（CLI 审计）、`clear`（不可逆；若确需请用 CLI 并加 `--confirm --yes`）。

### 智能体流程

1. **确认 MCP 已挂载**（shelves 开）— 否则只有 vault，无 documents / links / resolved_sources。
2. **源码：** Grep → Read，find 不过滤。**shelves 文档：** 先 Grep（完整 `-l` 名单）。**`find_top_k`** 限制 **`find` 文档条数**并在已索引命中超过 k 时触发 **`paths`**；**不限制 Read 篇数**。**grep ∩ documents** 非空 → **全文 Read 交集中全部 path**；否则文档证据按 **宿主 agent 默认** search→read（imprint 不设 Read 上限）。**只对政策：** 无 paths 的一次 find。每用户消息至多一次 find。
3. 基于该 find 分析；分类 **新增 / 强化 / 替换 / 忽略**。
4. **新增** 且 document 命中 → 同轮 `add` 带 **`sources`**；若已提炼本地检索词，同轮写入 **`query_local`**（落库）。
5. 不重复已有 imprint；只记录用户**原话**。vault 还会独立拒绝重复或敏感写入。
6. 用户说忘记 / 不要记 → `forget` 或跳过。
7. 用户要看存了什么 → `show` 或 desk（`/`、`/docs`、`/unified`）。



## 挂载示例



### Cursor — 项目 vault

复制或合并到项目根 `.cursor/mcp.json`。推荐 **`--project ${workspaceFolder}`**，多根工作区时也不依赖 Cursor 的 spawn cwd。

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

见 [docs/examples/cursor-mcp.json](examples/cursor-mcp.json)。`go install` 后 **Cmd+Q 完全退出再开**（仅 Reload 可能仍用旧 spawn 命令）。

### Cursor — 全局 vault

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

见 [docs/examples/cursor-mcp-global.json](examples/cursor-mcp-global.json)。

### Cursor — 环境变量指定路径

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



### Cursor — 克隆仓库内 `go run`（开发）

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

编辑 `~/Library/Application Support/Claude/claude_desktop_config.json`（macOS）或各平台对应配置：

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

修改 MCP 配置后重启宿主。手动合并 [docs/examples/cursor-mcp.json](examples/cursor-mcp.json) 到 `.cursor/mcp.json` — `imprint init` 只写编辑器规则。

## 验证

```bash
go build -o imprint-mcp ./cmd/imprint-mcp
imprint-mcp --version
go test ./internal/mcp/...
```

在 Cursor：设置 → MCP → 确认 **imprint** 已连接；让智能体对你 vault 里某个 scope 执行 `find`。

## Cursor 工具目录

Cursor 会把 `tools/list` 快照写到项目 MCP 缓存（例如 `~/.cursor/projects/<id>/mcps/<server>/tools/*.json`）。重载服务后快照可能仍是旧的，智能体看到的 schema 会缺少 `query_local` / `sources`，即使正在运行的 `imprint-mcp` 已经接受这些字段（`go test ./internal/mcp -run Schema`）。重载后开**新的 agent 对话**，或删掉该缓存目录，让目录与 `ListTools` 一致。宿主若不剥离多余参数，调用仍可能打到服务端。

## 参见

- [README.zh.md](../README.zh.md) — vault 布局、CLI、Cursor 规则
- [correction.zh.md](correction.zh.md) — 写入循环与场景示例
- [README.md](../README.md) — English main doc
- [docs/mcp.md](mcp.md) — English version of this page

