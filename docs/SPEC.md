# Synklor — Go Multi-Agent Loop Framework 架構企劃與技術規格書 (v0.2)

* **Repository Name:** `synklor`
* **GitHub Description (EN):** `Synchronized multi-model loop orchestrator in Go with clean-room CLI drivers, persistent decision ledgers, and supply-chain gated testing.`
* **GitHub Description (ZH):** `多模型同步迴圈調度引擎（Go）：整合無雜音 CLI 驅動、抗壓縮持久化決策帳本與供應鏈測試安檢。`
* **GitHub Topics:** `golang` `ai-agents` `agent-loop` `code-review` `sandbox` `llm-orchestration` `clean-room` `cli`

本規格書為 `synklor` 的單一事實來源（Source of Truth），設計融合自 [ABAgile/tokyo3-magi](https://github.com/ABAgile/tokyo3-magi) 實作分析、Verification Engineering 實證、Harness 消融研究與跨工具沙盒治理實務。專注解決**執行環境雜音污染**、**長迴圈 Context 壓縮失憶**、**假綠燈與消費端隔離**、**沙盒零憑證與不可竄改稽核**，以及**跨引擎額度備援（Fallback）**五大核心問題。

## 1. 專案目標與演進階段

### 核心設計原則

* **徹底零雜音（Clean-Room Execution）**：不論透過自製 Go Native Agent Loop 或外部 CLI Driver（[Pi CLI](https://pi.dev/docs/latest/cli)、[Claude Code CLI](https://code.claude.com/docs/zh-TW/cli-reference)、[Codex CLI](https://learn.chatgpt.com/docs/non-interactive-mode)），一律切斷宿主機全域（`$HOME`）與受測專案目錄（`cwd`）的自動外掛、Hooks、Skills 與規則檔載入。
* **Build to Delete（模組化可拔除外殼）**：前沿大模型在過度干預的外殼下反而會降分或浪費推理稅，而中小模型才需要結構化拐杖。`synklor` 的外殼元件（平行 Council、Middleware 提醒、`active-context.md` 注入）皆設計為可開關／可拔除模組，並避免 System Prompt、Memory 與 Middleware 三處重複催促收尾。
* **防失憶三層記憶（Event-Sourced Memory）**：將「不可異動規格（Immutable Spec）」與「中途決策軌跡（Append-Only Decision Ledger）」獨立於對話歷史之外，每輪編譯精簡版 `active-context.md` 注入頂層 Context，徹底免疫 Context Compaction 造成的授權失憶。
* **雙端硬隔離與沙盒內零憑證（Writer + Consumer Isolation）**：
  * **寫入端（Writer）**：利用 Go 1.24+ 標準庫 `os.Root`（`os.OpenRoot`）鎖死 Git Worktree 讀寫邊界；`.git` 對所有角色、所有階段一律不可讀寫，且引擎自身的 git 指令以 `core.hooksPath=/dev/null`、`core.fsmonitor=false` 執行，防惡意 git hook 逃逸。
    * **API 子集限制（實測 `go doc os.Root` 與 `$GOROOT/api/go1.24.txt`、`go1.25.txt`）**：Go 1.24 的 `os.Root` 只有 `Create/Open/OpenFile/OpenRoot/Mkdir/Remove/Stat/Lstat/FS/Name/Close`；`ReadFile/WriteFile/MkdirAll/RemoveAll/Rename/Readlink/Symlink/Chmod` 等自 Go 1.25 才提供。`go.mod` 宣告 `go 1.24.0`，因此只使用 1.24 子集，僅 `Readlink` 以 build tag 分流。
    * `os.Root` 會跟隨指向 root 內部的 symlink，因此工具層先自行解析 symlink，再以「真實路徑」比對隱藏與保護規則，避免以 alias 繞過 `ProtectedPaths`。
  * **消費端（Consumer / Tester）**：在 GCE Linux 環境以 `bubblewrap` 隔離 build／test 執行（隱藏 `$HOME`、預設斷網、白名單重建 `env`，**嚴禁透傳完整 `os.environ`**）。
  * **憑證合規**：絕不將第三方 CLI 的 OAuth Token 匯出或轉接至自製 HTTP Client；`NativeGoAgent` 僅使用標準 API Key／Vertex AI／合規端點，官方訂閱額度僅透過各家官方 CLI 二進位檔於沙盒外授權通道呼叫。
* **Checker 不可變與獨立稽核（Verification Integrity）**：驗收測試與 Linter 規則鎖定於 Base Branch 或外部唯讀路徑，禁止 Worker 修改或弱化測試斷言；Go 引擎獨立寫入不可竄改的 `tool-audit.jsonl`，Critic 驗收不單信 Agent 的最終回報。

### 階段演進路線（Roadmap）

| 階段 | 目標定位 | 核心能力 |
| :--- | :--- | :--- |
| **Stage 1 (Phase A)** | **多視角平行審查與共識迴圈（Read-Only Council Loop）** | Git Worktree 隔離、Go Native Agent + Pi Clean Driver、三層記憶帳本、`tool-audit.jsonl` 獨立日誌、平行 Reviewers (`errgroup`) + Synthesizer/Critic 收斂報告、Tester 按需執行唯讀測試與效能計時。 |
| **Stage 2 (Phase B)** | **自動改 Code 與驗收閉環（Actor-Tester-Critic Loop）** | 開放 Worker 在獨立 Git Worktree 內受限改檔，串接 `bubblewrap` 隔離 Tester、斷言弱化攔截（禁 `t.Skip`）、System One 供應鏈安檢 Gate、歷史峰值回滾（High-Water Mark Rollback）與 6 大熔斷檢查點。 |
| **Stage 3 (Future)** | **長時程任務圖（DAG / State Graph Engine）** | 將狀態機擴展為 30–60 分鐘可驗證子階段的 Graph Engine（跨階段重置 Context 防止峰值退化），並實作按相關性檢索壓縮 `decisions.jsonl` 的省 Token 機制。 |

## 2. 系統架構與 Go 專案目錄配置

採用標準 Go Modular Monolith 結構（Go 1.24+，以 `internal/` 強制邊界，禁止為單一實作造多餘 Java 風格 Factory）：

```text
synklor/
├── AGENTS.md                    # 極簡開發契約索引 (<100 行，所有 Coding Agent 共用)
├── CLAUDE.md                    # 指向 AGENTS.md 與 docs/SPEC.md 的超薄入口
├── Makefile                     # 複合確定性檢查指令 (check: gofmt + go vet + go test -race)
├── cmd/
│   └── synklor/
│       ├── main.go              # CLI 入口與 `tool` 橋接子指令
│       └── commands.go          # start, status, resume, approve, rollback 與 exit code
├── internal/
│   ├── workspace/               # Git Worktree (synklor-<id>)、PID Lock、檔案樹 Hash 指紋、峰值 Checkpoint Tag
│   │   ├── git.go               # 停用 hooks、白名單 env 的 git 執行器
│   │   ├── worktree.go
│   │   ├── fingerprint.go       # 檔案樹 SHA-256
│   │   ├── protect.go           # ProtectedPaths 比對 (工具層與 Integrity Guard 共用)
│   │   └── lock.go              # flock + PID (行程死亡自動釋放，無 stale lock)
│   ├── memory/                  # 防失憶三層記憶系統 + 獨立稽核日誌
│   │   ├── spec.go              # 第 1 層：Immutable Spec (spec.json) 讀寫與唯讀鎖定
│   │   ├── ledger.go            # 第 2 層：Append-Only Decision Log (decisions.jsonl)
│   │   ├── compiler.go          # 第 3 層：精簡 Active Context 編譯器 (active-context.md)
│   │   └── audit.go             # 不可竄改工具呼叫稽核日誌 (tool-audit.jsonl)
│   ├── agent/                   # 雙軌執行器與 Turn 級 Fallback 調度
│   │   ├── types.go             # Runner Interface, TurnRequest, TurnResult, ErrorKind
│   │   ├── fallback.go          # 錯誤分類器 (429/Quota/Timeout) 與 Turn 邊界 Fallback 切換器
│   │   ├── env.go               # 白名單乾淨環境變數建構器 (嚴禁透傳完整 os.environ)
│   │   ├── proc.go              # 子程序統一入口：Setpgid、context 取消即強殺整個 Process Group
│   │   ├── native/              # Track 1: 自製 Go 原生 ReAct Loop (Messages + Tool 迴圈)
│   │   │   ├── loop.go
│   │   │   └── provider.go      # Anthropic Messages 與 OpenAI 相容格式 (含 Vertex AI) HTTP Client
│   │   └── clidriver/           # Track 2: 外部無雜音 CLI 包裝器
│   │       ├── run.go           # 共用：白名單 env、隔離 HOME、輸出上限、失敗分類
│   │       ├── pi.go            # pi -p --mode json + 完整零雜音旗標 (見 3.2)
│   │       ├── bridge.ts        # Pi extension：把工具呼叫轉給 `synklor tool <name>`
│   │       ├── claude.go        # claude -p --bare|--safe-mode + Fail-Closed Sandbox 檢查 (僅唯讀角色)
│   │       └── codex.go         # codex exec --json --ignore-user-config + permission profile (僅唯讀角色)
│   ├── tools/                   # 極簡受控工具箱 (不常駐肥大 MCP，優先輕量 CLI / 3–5 核心工具)
│   │   ├── schema.go            # JSON Schema 子集驗證器 (不支援的關鍵字直接報錯)
│   │   ├── bridge.go            # `synklor tool` 的跨行程工具 Session (供 CLI Driver 橋接)
│   │   ├── registry.go          # 依角色 (Planner/Reviewer/Worker/Critic) 動態組裝可用 Tools
│   │   ├── fs_sandbox.go        # 基於 os.OpenRoot(worktree) 的 read_file, list_dir, search_text, apply_patch
│   │   └── control_tools.go     # submit_result (含 JSON Schema + implicit_decisions 驗證), ask_human, request_test
│   ├── tester/                  # 專屬 Tester (bubblewrap 消費端隔離 + 複合腳本 + 脫水小 Agent + System One 供應鏈安檢)
│   │   ├── runner.go            # 確定性複合指令、bubblewrap 隔離、Timeout 強殺 (Setpgid)、計時量測
│   │   ├── integrity.go         # Checker 不可變驗證：攔截修改 Base 測試檔、新增 t.Skip 或弱化斷言
│   │   ├── dehydrator.go        # 輕量摘要小 Agent 將萬行測試 Log 濃縮為結構化失敗摘要與行號
│   │   └── supplychain.go       # System One 外部 Gate：比對 lockfile diff、抽 metadata 來源標註與安檢
│   ├── engine/                  # 外迴圈狀態機與熔斷器 (Outer Loop & Circuit Breakers)
│   │   ├── orchestrator.go      # Stage A (Council Review) 與 Stage B (Write-Test-Critic) 主迴圈
│   │   ├── state.go             # state.json：狀態碼、步驟與跨行程續跑所需的進度
│   │   ├── turn.go              # 單一 Agent 的 Turn 序列 (ask_human / request_test 後續跑)
│   │   ├── prompts.go           # 各角色極簡 Prompt 與 submit_result Schema
│   │   ├── council.go           # 結構 2：使用 errgroup 併發執行多視角 Reviewers 與結果匯總
│   │   └── circuit_breaker.go   # 6 大 Checkpoint、峰值回滾與 Hash 綁定 Verdict
│   └── config/
│       └── config.go            # 模型備援鏈、外殼開關 (Build to Delete)、SYNKLOR_* 環境變數
├── docs/
│   ├── SPEC.md                  # 本架構規格書
│   ├── coding_agent_management_reference.md
│   └── config.example.json      # 可直接修改使用的設定範例 (由測試驗證可解析)
└── go.mod
```

## 3. 核心模組規格與 Go Interface 定義

### 3.1 防失憶三層記憶與不可竄改稽核 (`internal/memory`)

每個 Run 目錄（`.synklor/runs/<repo>/<run-id>/`）維護四份核心檔案（皆置於受測 Worktree 之外，Agent 不可直接修改）：

| 檔案名稱 | 讀寫權限 | 結構與用途說明 |
| :--- | :--- | :--- |
| `spec.json` | **Immutable（Checkpoint 1 確認後鎖死唯讀，並以 `spec.sha256` 封印，事後竄改會在載入時報錯）** | 記錄初始任務目標（`Goal`）、階段模式（`Mode: review` 或 `implement`）、角色與模型綁定、外殼模組開關（`HarnessFlags`）、驗收條件清單（`AcceptanceCriteria`）、受保護禁止修改路徑（`ProtectedPaths`）、人類於 Checkpoint 1 明確解除保護的檔案（`released_paths`，例如任務本來就要改既有測試時）以及 `AllowRepoContext: bool`。 |
| `decisions.jsonl` | **Append-Only（只准追加 Row）** | 每一行是一筆不可抹除的 `DecisionRecord`，記錄中途拍板事項（人類於 Inbox 的回覆、已批准的新增套件、已排除的假設、Fallback 切換紀錄）。 |
| `active-context.md` | **Derived（每輪啟動前由 Go 重新編譯）** | 由 `Compiler` 讀取 `spec.json` 與 `decisions.jsonl` 產生的**極簡** Markdown 區塊（嚴格控制長度避免推理稅），置頂注入每輪 System Prompt 尾端，繞過任何對話歷史壓縮。 |
| `tool-audit.jsonl` | **Append-Only（僅 Go 引擎寫入）** | 記錄每一次真實執行的 Tool Call、輸入參數雜湊、Exit Code 與變更檔案清單；每列含前一列雜湊（hash chain），修改、刪除或重排既有列會在驗證時報錯。Critic 驗收與人類審查以此為真相來源，防範模型提交不實回報。 |

```go
package memory

import "time"

type DecisionCategory string

const (
	CatHumanApproval   DecisionCategory = "human_approval"   // 人類明確同意之操作或架構選擇
	CatDependencyGrant DecisionCategory = "dependency_grant" // 批准安裝之外部套件
	CatScopeConstraint DecisionCategory = "scope_constraint" // 新增之注意事項或禁令
	CatCouncilRuling   DecisionCategory = "council_ruling"   // 解決平行 Reviewer 衝突之裁決
	CatFallbackEvent   DecisionCategory = "fallback_event"   // 模型額度耗盡切換紀錄
)

type DecisionRecord struct {
	ID        string           `json:"id"`
	Round     int              `json:"round"`
	Timestamp time.Time        `json:"timestamp"`
	Category  DecisionCategory `json:"category"`
	Question  string           `json:"question,omitempty"`
	Decision  string           `json:"decision"`
	Enforce   string           `json:"enforce"`
}
```

### 3.2 雙軌 Agent 執行器與 Turn 級 Fallback (`internal/agent`)

* **Fallback 嚴格限制在 Turn 邊界**：不在單一 Agent Loop 進行中透過 Gateway 逐筆 HTTP Request 動態換模，以維持 Prompt Cache 命中率與工具行為一致性；僅在整個 Turn 遭遇 `ErrQuotaExhausted` / `ErrAuthExpired` 時由 `FallbackRunner` 切換下一個 Backend。
* **白名單環境變數 (`internal/agent/env.go`)**：啟動任何外部 CLI 或 Tester 子程序時，一律從空環境出發，僅放行白名單變數（如 `PATH`、`HOME` 指向隔離目錄、`SYNKLOR_*`），**絕不透傳完整 `os.environ`**。

```go
package agent

import "context"

type ErrorKind string

const (
	ErrNone           ErrorKind = ""
	ErrTransient      ErrorKind = "transient"        // 網路瞬斷 / 502 / 503 -> 原地退避重試
	ErrQuotaExhausted ErrorKind = "quota_exhausted"  // 429 / 訂閱額度見底 -> Turn 邊界切換 Fallback Chain
	ErrAuthExpired    ErrorKind = "auth_expired"     // Token 過期 -> 嘗試下一個 Backend 或暫停
	ErrContextTooLong ErrorKind = "context_overflow" // 爆 Token -> 觸發強制脫水後重試
	ErrSchemaInvalid  ErrorKind = "schema_invalid"   // 輸出不符 JSON Schema -> 同一 Session 內打回重送
	ErrFatal          ErrorKind = "fatal"            // 設定錯誤或本機故障 -> 不重試、不切換
)

type TurnRequest struct {
	RunID        string
	Round        int
	Role         string         // planner, reviewer, worker, critic, tester_summarizer
	Label        string         // 區分同角色的平行 Agent，並作為結果檔名 (<label>-result.json)
	WorktreePath string         // 受 os.Root 保護的工作區路徑
	SystemPrompt string         // 極簡 Role Prompt + active-context.md
	UserMessage  string
	AllowedTools []string       // 依角色嚴格收窄
	ResultSchema map[string]any // submit_result 必須通過的 JSON Schema
	AllowRepoCtx bool           // 預設 false (屏蔽受測專案內的 AGENTS.md / CLAUDE.md)
}

type TurnResult struct {
	SubmittedJSON     []byte         // 通過 Schema 驗證的最終結構化輸出
	ImplicitDecisions []string       // 強制回報：AI 做了哪些使用者未明確指示的隱性決策
	AskHuman          *HumanQuestion // 若呼叫 ask_human 則填充此欄並觸發暫停
	TestRequest       *TestSpec      // 若呼叫 request_test 則填充此欄交由 Tester 執行
	BackendUsed       string         // 實際完成此 Turn 的 Backend 名稱
	ContentHash       string         // 綁定本輪 Worktree 完整內容雜湊 (SHA-256)
	TokenUsage        int
}

type Runner interface {
	Name() string
	ExecuteTurn(ctx context.Context, req TurnRequest) (*TurnResult, ErrorKind, error)
}
```

**`FallbackRunner` 行為**：

| ErrorKind | 處置 |
| :--- | :--- |
| `transient` | 同一 Backend 依設定的退避時間重試；次數用盡則回報，不切換 |
| `quota_exhausted` / `auth_expired` | 先寫入 `decisions.jsonl`（`fallback_event`），再把 Worktree 還原至 Turn 起點，由下一個 Backend 從頭執行整個 Turn；全鏈耗盡回報 `ErrChainExhausted` |
| `context_overflow` | 壓縮 `UserMessage` 後於同一 Backend 重試一次 |
| `schema_invalid` | 附上錯誤原因於同一 Backend 重試一次 |
| `fatal` | 立即停止 |

**`NativeGoAgent`**：支援 `anthropic`（`POST /v1/messages`）與 `openai`（`POST /chat/completions`，含 Vertex AI 相容端點）兩種格式。Assistant 訊息逐位元重播、歷史只追加；`max_tokens` 截斷或 `refusal` 的回應不執行任何工具；不跟隨 HTTP redirect（避免金鑰外洩）；拒絕 `sk-ant-oat*` 訂閱 OAuth Token。

#### 各家 CLI Driver 零雜音與避坑規範 (`internal/agent/clidriver/`)

以下皆以實際 CLI 對本機假 API 實測（`go test -tags realcli ./internal/agent/clidriver`，需自備 CLI）。

* **`PiCLIDriver` (`pi.go`，實測 pi 1.12.0，套件 `@earendil-works/pi-coding-agent`，需 Node ≥ 22.19)**：
  * `-p --mode json -ne -ns -np -nc` **不足以達成零雜音**：內建 `read/bash/edit/write` 仍啟用、agent 目錄的 `SYSTEM.md`／`APPEND_SYSTEM.md` 仍會載入、已信任專案的 `.pi/` 仍會載入。因此另加 `-na`（忽略專案信任）、`-nbt`（停用內建工具）、`-t <白名單>`、`--no-mcp`、`--no-themes`、`--no-session`、`--offline`、`--agent-dir`、`--system-prompt <檔案>`、`--append-system-prompt ""`。
  * **JSON 模式在模型請求失敗（如 429）時仍以 exit 0 結束**，必須讀最後一則 assistant `message_end` 的 `stopReason`／`errorMessage`。
  * 只以 `-e` 掛載工具橋接與 `SYNKLOR_PI_AUTH_EXT`；`cwd` 為隔離的空 `HOME`，不是 Worktree（[CLI](https://pi.dev/docs/latest/cli)）。
* **`ClaudeCLIDriver` (`claude.go`，實測 claude 2.1.358)**：
  * `--bare` **不讀取任何登入憑證**，只接受 `ANTHROPIC_API_KEY`；使用訂閱額度必須改用 `--safe-mode`。兩者由 `auth: api_key | subscription` 明確指定；訂閱模式禁止同時給 `ANTHROPIC_API_KEY`（它會無聲優先於訂閱）。
  * 失敗時輸出仍是 `"subtype":"success"`，只能信任 `is_error` 與 `api_error_status`。
  * Fail-Closed：`sandbox.enabled`、`failIfUnavailable: true`、`allowUnsandboxedCommands: false`、`permissions.blockReadsOutsideWorkingDirectories: true`（需 ≥ 2.1.257，舊版會無聲忽略，故啟動前檢查版本）。Linux 沙盒另需 `bwrap` 與 `socat`，缺少時 CLI 拒絕啟動，`Preflight` 會先行回報（[CLI](https://code.claude.com/docs/en/cli-reference)、[Sandbox](https://code.claude.com/docs/en/sandbox-reference)）。
* **`CodexCLIDriver` (`codex.go`，實測 codex 0.180.0)**：
  * `exec --json --ignore-user-config` **仍會載入受測專案的 `AGENTS.md`**，須再加 `-c project_doc_max_bytes=0`；另加 `--ignore-rules --ephemeral --strict-config`。
  * 使用 permission profile，禁止混用 `sandbox_mode`（`extra_config` 會拒絕此類保留鍵）。`network.enabled=true` 加網域白名單但沒有 `features.network_proxy=true` 時**白名單完全無效**（實測非白名單網域回 HTTP 200；加上後為 403），Driver 會同時設定兩者。
  * Codex 自身安裝目錄若不在 `/usr` 下，須列入 `read_paths`，否則 profile 內無法執行（[非互動模式](https://learn.chatgpt.com/docs/non-interactive-mode)、[Permissions](https://learn.chatgpt.com/docs/permissions)）。
* **Claude／Codex 的限制**：兩者用自己的讀檔工具，沒有工具橋接，所以只接受唯讀角色（Worker 會被拒絕）、不能呼叫 `ask_human`／`request_test`，其讀檔也不會出現在 `tool-audit.jsonl`；最終結果仍經由受稽核的 `submit_result` 驗證與寫入。
* CLI 本身需要網路與官方登入，因此不在 Tester 的 `bubblewrap` 沙盒內執行；Synklor 不讀取也不複製其憑證。

### 3.3 極簡受控工具箱 (`internal/tools`)

遵循極簡工具鏈原則，**不常駐 20+ 工具的肥大 MCP Server**（避免每次會話白耗 13K–18K Tokens），只提供 3–5 個高內聚核心工具，且全部自動寫入 `tool-audit.jsonl`：

1. **`read_file` / `list_dir` / `search_text`**：鎖死於 `os.OpenRoot(worktree)` 內；`AllowRepoCtx == false` 時過濾受測專案的 `CLAUDE.md`、`AGENTS.md`、`.cursorrules`（含 `CLAUDE.local.md`、`AGENTS.override.md`、`GEMINI.md`、`.windsurfrules`、`copilot-instructions.md` 與 `.claude/`、`.codex/`、`.cursor/`、`.pi/`、`.agents/` 目錄），讀取、列目錄、搜尋與寫入皆適用。
2. **`apply_patch`（僅 Stage B `Worker` 可用）**：以 `edits: [{path, op: create|update|delete, old_text, new_text}]` 表達，`old_text` 必須恰好出現一次，整批驗證通過才寫入（全有或全無）；檢查目標路徑是否觸碰 `ProtectedPaths`（預設鎖死 `.git/`、CI 設定與 Base Branch 驗收測試檔）。
3. **`request_test`**：傳入確定性測試規格（`TargetPackage`、`TestFilter`、`MeasureTiming`），由 Go Orchestrator 轉交 `Tester` 執行複合指令（如 `gofmt && go vet && go test -race`）一次回傳，避免無謂來回呼叫 LLM。
4. **`ask_human`**：先檢索 `decisions.jsonl` 去重；全新問題則暫停等待人類回覆。
5. **`submit_result`**：驗證 Payload 符合 `ResultSchema`（**必填 `implicit_decisions` 陣列**），失敗當場在 Tool Result 報錯要求修正，成功則寫入 `.synklor/runs/<repo>/<run-id>/rounds/round-NNN/<label>-result.json`，附帶結果 SHA-256 與提交當下的 Worktree 內容 SHA-256。

### 3.4 專屬 Tester：消費端隔離 ＋ Checker 不可變 ＋ System One 供應鏈安檢 (`internal/tester`)

```text
[Reviewer / Worker 呼叫 request_test]
        │
        ▼
[1. Checker 不可變檢查 (Integrity Guard)]
  ├─ 比對 Worktree 與 Base Commit：若 Worker 修改受保護測試檔、新增 t.Skip / @pytest.mark.skip 或刪減斷言
  └─ 直接紅燈退件 (不給跑測試，阻斷假綠燈)
        │
        ▼
[2. System One 外部供應鏈安檢 (Supply-Chain Gatekeeper)]
  ├─ 比對 lockfile diff (go.mod / go.sum / package.json / package-lock.json / requirements.txt；其他格式一律視為可疑)
  ├─ 無新增套件 ──► 直接放行 (使用共用本地唯讀 Cache)
  └─ 有新增套件 ──► 外部確定性程式抽取套件 metadata (來源、版本、install scripts)，不採信主模型 justification
                      ├─ 設定檔 trusted_packages 內且無任何風險標記 ──► 寫入 decisions.jsonl 並放行
                      └─ 非常見 / 可疑套件 ──► 觸發 [Checkpoint 2: WAITING_DEP_APPROVAL] 暫停等人確認
        │
        ▼
[3. 消費端沙盒 Script Runner (bubblewrap + 複合指令)]
  ├─ 在 GCE Linux 以 bubblewrap 隔離執行 (隱藏 $HOME、斷網、白名單 env、.git read-only)
  ├─ 單次執行複合確定性指令 (gofmt && go vet && go test -race) + 強制 context.WithTimeout / Setpgid 強殺
  └─ 完整原始 log 寫入 .synklor/runs/<id>/logs/test-round-N.log (不進主 Agent Context)
        │
        ▼
[4. 輕量摘要小 Agent (Log Dehydrator)]
  ├─ 由 Go 程式確定性地濃縮為 TestReport JSON (passed, duration_ms, failed_tests, locations, condensed_trace)
  └─ 若設定 tester_summarizer 角色，失敗時由小模型補上 summary 欄位；它無法更動 passed 或其他欄位
```

#### `bubblewrap` 沙盒（實測 bwrap 0.11.1 / Ubuntu 26.04）

* Ubuntu 的 `kernel.apparmor_restrict_unprivileged_userns=1` 會擋一般程式建立 user namespace，但發行版內建的 `/etc/apparmor.d/bwrap-userns-restrict` profile 允許 `/usr/bin/bwrap` 無特權執行。`Preflight` 會實際執行一次沙盒；**不可用時直接報錯，沒有「無沙盒」降級模式**。
* 每個指令各自在全新沙盒執行：`--unshare-all --unshare-user --disable-userns --cap-drop ALL --die-with-parent --new-session`，只掛載唯讀的 `/usr` 與必要的 `/etc` 檔案，`/etc/hosts`、`/etc/passwd` 為合成內容，`HOME=/home/tester` 為空目錄。
* Worktree 以 overlay 掛載於 `/workspace`：測試可寫入，但寫入內容於結束後丟棄、不會回到主機；`.git` 為唯讀。Repository 的 git 目錄不掛載（其 `config` 可能含憑證），因此測試內無法對本專案執行 git 指令，Go 專案須設 `GOFLAGS=-buildvcs=false`。
* 工具鏈與快取以 `mounts` 明確列出（`ro` 或 `overlay`）；等於或包含使用者家目錄的掛載會被拒絕。Go 安裝於 `$HOME` 下時需另列 `GOROOT`。
* 沙盒離線，核准的新套件須先由人類下載到共用快取。
* 限制：未設定記憶體與行程數上限；overlay 寫入佔用記憶體。

#### Checker 不可變守衛的判定

`protected_path`（CI／Linter 設定、Base 測試檔）、`new_skip`（Go 以語法樹判斷，含 `f := t.Skip`；Python／JS 以樣式判斷，含 `.only`）、`fewer_assertions`、`new_test_main`（可偽造 exit code）、`missing_test`（Base Commit 執行過的測試消失，涵蓋 build tag、巢狀 module、提早 `os.Exit`）。每項違規以 `kind:path` 為鍵，人類可逐項放行。`go test -json` 中有失敗測試時，即使 exit code 為 0 仍判定失敗。

### 3.5 外迴圈拓撲、峰值回滾與 6 大熔斷檢查點 (`internal/engine`)

#### 歷史峰值回滾（High-Water Mark Rollback）
* 每當某輪測試全數通過或通過率創高，Go 引擎自動記錄該 Worktree Commit 為 `high_water_mark`（git tag，並綁定內容 SHA-256）。改動前的基準測試（round 0）不算峰值；沒有任何測試執行到（例如停在 `gofmt`）時通過率為未知，不參與比較。
* 若後續輪次發生分數退步、連續空轉或乒乓死結，熔斷器停止空轉並提供 `synklor rollback <id>` 一鍵退回歷史峰值；尚無峰值時退回 Base Commit。回滾後會驗證 tag 與內容雜湊，不符即報錯。

#### 流程

```text
review:    plan → [Checkpoint 1] → council → synthesis → finish
implement: plan → [Checkpoint 1] → council → synthesis → baseline → ┌ worker → gate → test → critic ┐ → finish
                                                                    └──────── 未通過則下一輪 ────────┘
```

* `gate` 依序執行 Integrity Guard（Breaker 5）與供應鏈安檢（Checkpoint 2），**兩者都在執行任何被改動的程式之前**；Worker 以 `request_test` 要求的測試也先經過同一道 gate。
* 測試全數通過才會進入 Critic。Critic 必須逐條列出驗收條件；缺漏或未達成任何一條，即使 verdict 為 approve 也視為退件。核可只對「剛通過測試的那份內容 SHA-256」有效。
* Critic 取得的是引擎自己的稽核資料；`tool-audit.jsonl` 雜湊鏈驗證失敗，或有檔案變更卻沒有對應的編輯紀錄時，直接報錯停止。
* 唯讀步驟前後比對 Worktree 指紋，有變動即報錯。
* 使用者的 Repo checkout 不會被改動。`implement` 完成後移除 Worktree、保留分支 `synklor/<run-id>` 供人類自行合併；分支內的中間 commit 標示為 `not verified`，以 `report.md` 的結論為準。`review` 完成後連同分支一併移除。

#### 狀態持久化

`state.json` 於每個步驟與每個 Agent Turn 後以原子寫入更新；步驟完成後才推進，因此行程被強殺後以 `synklor resume <id>` 重做未完成的步驟（未提交的檔案先還原到 Turn 起點），已完成的 Reviewer 不會重跑。設定檔於 `start` 時複製進 Run 目錄。同一 Run 以 `synklor.lock` 保證單一行程。

除下表的停止狀態外，另有 `RUNNING`、`READY`（決策已記錄，等待 `resume`）、`FAILED`（技術性失敗或中斷，可 `resume`）與 `COMPLETED`。

#### 6 大硬性停頓與熔斷檢查點

| 編號 | 觸發條件 | 停止狀態碼 | 恢復（`synklor resume`）行為 |
| :--- | :--- | :--- | :--- |
| **Checkpoint 1** | Planner 產出初始 `spec.json` 後（以 `--criterion` 給定驗收條件時略過 Planner，仍須確認） | `WAITING_SPEC_APPROVAL` | 確認或直接編輯 `spec.json` 後執行 `synklor resume <id>`，驗證內容、鎖定唯讀並開跑。 |
| **Checkpoint 2** | System One 供應鏈安檢攔截到不在 `trusted_packages` 或具風險之新增套件 | `WAITING_DEP_APPROVAL` | `--approve-dep <pkg>` 只核准該版本（可重複）；或以 `-m "理由"` 拒絕，捨棄該輪修改並開始下一輪。 |
| **Checkpoint 3** | 任一 Agent 呼叫 `ask_human`（且不在 `decisions.jsonl` 中） | `WAITING_HUMAN_ANSWER` | `-m "回覆內容"` 寫入 `decisions.jsonl` 並重編譯 `active-context.md`；多個平行提問依序回答，相同問題一次解決。 |
| **Breaker 4** | **乒乓死結／峰值退化**：Worktree 內容 SHA-256 與先前輪次重複、連續兩輪測試失敗摘要相同、或通過率低於歷史最佳 | `HALTED_OSCILLATION` | 顯示與歷史峰值差異；`synklor rollback <id>`，或以 `-m` 寫入新指導後繼續（清除重複偵測的歷史，保留峰值）。 |
| **Breaker 5** | **範圍膨脹／Checker 違規**：變更檔案數或行數超標、修改受保護檔案、新增 `t.Skip`、弱化斷言，或 Base 測試消失 | `HALTED_SCOPE_CREEP` | `--allow-scope` 只接受**當下列出**的違規（超標時上限放寬到目前大小，再增長會再次停止）；或以 `-m` 捨棄該輪修改。兩者擇一。 |
| **Breaker 6** | **平行 Council 平手且證據無法裁決 / Council 反對實作該目標 / 達最大輪數 / 全備援額度耗盡** | `HALTED_DEADLOCK` / `PAUSED_QUOTA` | 平手先重審至 `max_council_rounds`，之後由人類以 `-m` 裁決並寫入 `decisions.jsonl`；達最大輪數時 `-m` 再給一份輪數額度。額度耗盡時保留已完成節點，直接 `resume` 續跑。 |

#### CLI

| 指令 | 作用 |
| :--- | :--- |
| `synklor start --repo <dir> --mode review\|implement --goal <text> [--criterion <text>]… [--base HEAD]` | 建立 Run，執行到 Checkpoint 1 |
| `synklor status [<id>]` | 列出所有 Run，或顯示單一 Run 的狀態與下一步 |
| `synklor resume <id> [-m <text>] [--approve-dep <pkg>]… [--allow-scope]` | 套用決策並續跑 |
| `synklor approve <id> [--dep <pkg>]… [--scope]` | 只記錄核准，不續跑 |
| `synklor rollback <id>` | 退回歷史峰值，等待 `resume` |

* Exit code：`0` 完成或停在 Checkpoint、`1` 錯誤、`2` 用法錯誤、`3` 熔斷停止或額度暫停。
* `start` 需要設定檔：`--config` 或 `SYNKLOR_CONFIG`，缺少即報錯。狀態目錄為 `--state-dir` 或 `SYNKLOR_STATE_DIR`，未指定時為目前目錄的 `.synklor`。

#### 外殼開關（Build to Delete）

設定檔的 `harness` 必須明確給出三個開關，缺任何一個即報錯：

| 開關 | 關閉時 |
| :--- | :--- |
| `council` | `review` 改由單一 Reviewer 涵蓋所有觀點；`implement` 略過 Stage A |
| `middleware` | `NativeGoAgent` 不注入剩餘步數等提醒 |
| `active_context` | 不編譯、不注入 `active-context.md`；帳本仍照常寫入 |

#### 相依與限制

* 唯一第三方套件為 `golang.org/x/sync` v0.19.0（`errgroup`），是仍支援 Go 1.24 的最後一版；它要求 `go.mod` 寫成 `go 1.24.0`。
* Tester 沙盒內禁止再建立 user namespace，因此 Synklor 自己的沙盒測試無法在 Synklor 的 Tester 內執行。

## 4. 實作順序（Milestones）與雙環境協作流程

### 本地端 (`agy`) → GitHub Public Repo → GCE Ubuntu 沙盒 (`claude remote-control`)
1. **本地端 (`agy`)**：建立 `synklor` 初始目錄結構、`go.mod`、`.gitignore`、`Makefile`、`AGENTS.md`、`CLAUDE.md` 與 `docs/SPEC.md`，推送至 GitHub Public Repo。
2. **GitHub 權限更新**：在現有的 GCE **Fine-grained PAT** 中勾選加入 `synklor`（不需在 GCE 執行全域 `gh auth login`）。
3. **GCE Ubuntu 沙盒 (`~/workspace/synklor`)**：啟動 VM、`git clone` 專案、確認 `bubblewrap` 與 Go 1.24+ 就緒，接著由既有的 `systemd` `claude-rc.service` 依下列 4 個 Milestone 推進開發：

#### Milestone 開發清單
1. **Milestone 1：地基、三層記憶與防穿越沙盒 (`internal/workspace` + `internal/memory` + `internal/tools/fs_sandbox.go`)**
   * Git Worktree（`synklor-<id>`）、PID Lock、檔案樹 SHA-256 指紋與峰值 Commit 標記。
   * `spec.json`、`decisions.jsonl`、`active-context.md` 編譯器與 `tool-audit.jsonl` 寫入器。
   * 基於 `os.OpenRoot` 的唯讀／受限寫入工具與 `submit_result`（含 `implicit_decisions`）驗證器。
2. **Milestone 2：雙軌 Agent 執行器、乾淨 Env 與 Turn 級 Fallback (`internal/agent`)**
   * `env.go` 白名單環境建構器、`NativeGoAgent` ReAct Loop、`PiCLIDriver`（零雜音旗標見 3.2）與 `FallbackRunner`。
3. **Milestone 3：消費端隔離 Tester 與 System One 供應鏈安檢 (`internal/tester`)**
   * Checker 不可變守衛（攔截 `t.Skip` 與修改 Base 測試檔）、`lockfile` diff 安檢、`bubblewrap` 複合腳本執行器與 Log 脫水摘要器。
4. **Milestone 4：外迴圈狀態機、平行 Council 與 CLI (`internal/engine` + `cmd/synklor`)**
   * Stage A 平行 Council Review、Stage B Worker-Tester-Critic 閉環、6 大 Checkpoints／峰值回滾與 `synklor` CLI 指令。