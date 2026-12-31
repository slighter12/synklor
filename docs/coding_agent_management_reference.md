# Coding Agent 跨工具管理與治理參考清單

整理自 Claude Code 與 OpenAI Codex 的權限沙盒機制、Context／規則治理實證與跨工具管理取捨，方便依實際需求挑選採用。

## 1. 跨工具統一管理的分層原則（避免掉進設定轉譯陷阱）

各家 Coding Agent 的設定檔結構、沙盒語意與 Hook 行為仍在快速演進，直接替 `settings.json` 與 `config.toml` 寫統一轉譯層容易變成難維護的最大公約數。建議將治理拆成三層：

| 層級 | 負責內容 | 統一方式 | 關鍵原則 |
| :--- | :--- | :--- | :--- |
| **底層（OS／VM／Proxy）** | 硬性安全隔離、網路白名單、憑證保護 | 統一收斂在容器、獨立 VM 或外部 Proxy | 不依賴工具內建沙盒作為唯一防線，執行器可隨時替換 |
| **上層（Repo 契約與工具鏈）** | 設計原則、架構文件、硬性品質檢查 | `docs/` 單一事實來源 + `AGENTS.md` 索引 + linter／測試／git hook／CI | 「絕不能犯的錯」用確定性程式擋掉，不綁定任何一家的 Hook DSL |
| **中間層（Harness 專屬設定）** | 工具最小必要配置（權限、subagent、memory） | 維持極薄、各自獨立、可拋棄 | 只放該工具非設不可的開關，不把複雜商業邏輯寫死在 `.claude/` 或 `.codex/` |

## 2. 規則檔、Context 與 Memory 治理

### 2.1 `AGENTS.md` 與 `docs/` 設計原則（基於 ETH Zurich `arXiv:2602.11988v3` 實證）
- **不要直接跑 `/init` 生成長篇總覽**：實測顯示 LLM 自動產生的 Context File 平均反增 **+20%～23% 推理成本**且無顯著成功率提升；「資料夾樹狀總覽」並未縮短 Agent 定位目標檔案的步數。
- **嚴格壓在 200 行以內，只當「導覽索引」**：開源熱門專案（Stride 普查 7,370 個 5,000+ stars 活躍 repo）中位數為 **105 行（819 字）**。僅保留非顯而易見的專案不變量、特殊建置／測試／lint 指令，以及指向 `docs/`（如 `docs/PRINCIPLES.md`、`docs/PENDING-FIXES.md`）的指標。
- **區分「團隊契約」與「Agent 記憶」**：
  - `AGENTS.md` + `docs/`：由人類維護並進版控，過時文件移入 legacy 目錄避免被檢索干擾。
  - Claude Code Auto-Memory（`~/.claude/projects/<project>/memory/MEMORY.md`，上限 **200 行或 25 KB**）：由 Agent 動態寫入，須定期透過 `/memory` 盤點與修剪，避免舊決策腐化上下文。
- **把規則變更當作 Production Config**：調整規則、hooks 或 skills 時，用固定內部任務做前後對照（追蹤 pass rate、tool steps、token 成本），避免為「感覺安心」長期多付推理稅。

### 2.2 子目錄專屬規則差異與驗證技巧
- **Claude Code**：可集中管理於 `.claude/rules/`，搭配路徑條件套用。
- **OpenAI Codex**：不讀 `.claude/rules/`，而是從 Git root 一路往下走到當前 working directory，依序串接沿路的 `AGENTS.override.md` 或 `AGENTS.md`（同層 override 會取代而非合併 `AGENTS.md`，越靠近工作目錄優先度越高）。
- **生效驗證技巧**：設定完子目錄規則後，直接開新對話要求 Agent **「讀取目標子目錄中的某個具體檔案，並複述目前適用於該檔案的所有規則」**，當場確認 harness 是否真的載入，避免靜默失效。

### 2.3 Subagent 與自主工作流瘦身
- **Subagent 最小權限與 `omitClaudeMd`**：唯讀探勘型 Subagent 僅開放 `read`、`grep`、`glob` 等必要工具，並在 Claude Code 啟用 `omitClaudeMd` 剔除主專案規範，減少無關上下文與推理稅。
- **Plan-First 與大規模改動切分**：實作前先用 `/plan` 鎖定問題邊界；使用 Claude Code `/batch`（自動拆成 **5–30 個隔離 git worktree** 並行開發開 PR）前，優先審查「任務切分邊界」是否重疊，避免後續大量 merge conflict。

## 3. Claude Code vs OpenAI Codex 權限與沙盒避坑檢核表

| 檢核項目 | Claude Code（`settings.json`） | OpenAI Codex（`config.toml`） |
| :--- | :--- | :--- |
| **Fail-Closed 設定** | 設 `sandbox.failIfUnavailable: true` 與 `sandbox.allowUnsandboxedCommands: false`，防沙盒失效時降級裸跑 | 採 Beta Permission Profiles 並 `extends = ":workspace"`（macOS Seatbelt／Linux bubblewrap+seccomp）；**不可**與舊版 `sandbox_mode` 混用（混用會退回舊版） |
| **專案外檔案讀取** | 預設開 sandbox 仍可讀 home 目錄；須補 `permissions.blockReadsOutsideWorkingDirectories: true`（v2.1.257+）與 `permissions.deny: ["Read(...)"]` | 以 `":root" = "deny"`、`":minimal" = "read"` 起手，於 `":workspace_roots"` 下顯式封鎖 `**/.env`、`~/.ssh`、`~/.aws` |
| **憑證／檔案防護盲區** | `sandbox.credentials.files` **僅約束 sandboxed commands**，不會擋住內建 `Read` 工具或 unsandboxed retry | Linux/WSL/Windows 下 `deny` glob 僅於 **process 啟動當下做快照枚舉**，啟動後才新建的 `.env` 不會被已執行中的 watcher／dev server 攔截；無界 `**` 須設 `glob_scan_max_depth >= 1` |
| **網路外連隔離** | 透過 `sandbox.network.allowedDomains` / `deniedDomains` / `strictAllowlist` 控管 | **重大陷阱**：只設 `permissions.<name>.network.enabled = true` 不會啟動 proxy；必須額外開啟 `[features] network_proxy = true`，否則白名單**完全無效**（直接開放無限制外連）。Proxy 亦不管 hosted web search、MCP、Browser/Computer Use 與 Codex Cloud |
| **`.git` 寫入風險** | 可細分 `allow: ["Bash(git add *)", "Bash(git commit *)"]` 與 `ask: ["Bash(git push *)"]`；但允許 sandboxed command 寫入 `.git` 有惡意 git hook 逃逸風險 | `:workspace` 預設保持 `.git`、`.agents`、`.codex`、`.aws` 為 read-only，需要寫入須顯式覆寫 |
| **專案層級提權防護** | 專案內 `.claude/settings.json` 設 `auto` 或 `bypassPermissions` 會被系統忽略 | 專案標記 `trust_level = "untrusted"` 時會直接停用專案層級 config 與 hooks |

## 4. Hooks 的正確定位（為何不建議拿來模擬 `.claude/rules/`）

- **Codex Hooks 現況**：支援 12 種生命週期事件（含 `SessionStart`、`UserPromptSubmit`、`PreToolUse`、`PostToolUse`、`Stop`），可阻擋、修改或記錄行為。
- **不建議用 `PreToolUse` Hook 動態注入目錄規則的原因**：
  1. **觸發太晚且易弄髒上下文**：模型常在規劃完錯誤方案、準備改檔時才觸發讀寫；且需自行維護去重狀態避免重複塞入同一份規則。
  2. **Fail-Open 風險**：Codex Hook 腳本報錯、逾時或回傳格式異常時可能直接放行原動作。
  3. **膠水維護成本高**：跨工具維護路徑比對腳本容易隨版本迭代損壞。
- **建議分工**：Hook 只用來做**確定性攔截與驗收**（如 `PreToolUse` 擋憑證／禁區操作、`Stop` 或 `post-commit` 跑測試與文件衛生檢查），不要用來取代靜態規則索引。

## 5. 可複用的外部參考與開源 Skill 資源

- **官方文件參考**：
  - Claude Code：[Settings Reference](https://code.claude.com/docs/en/settings-reference) ｜ [Sandbox Reference](https://code.claude.com/docs/en/sandbox-reference) ｜ [Permission Modes](https://code.claude.com/docs/en/permission-modes) ｜ [Commands](https://code.claude.com/docs/en/commands)
  - OpenAI Codex：[Permissions](https://developers.openai.com/codex/permissions) ｜ [Hooks](https://developers.openai.com/codex/hooks) ｜ [Configuration Reference](https://developers.openai.com/codex/config-reference)
- **實證研究**：
  - [ETH Zurich & LogicStar.ai《Evaluating AGENTS.md》（arXiv:2602.11988v3）](https://arxiv.org/html/2602.11988v3)
  - [Stride《AGENTS.md vs CLAUDE.md: data from 7,370 repos》（2026-09-27）](https://www.stride.page/research/agents-md-claude-md-study-2026)
- **Google `google-gemini/demolab` 開源 Skills（Apache-2.0）**：
  - **純 Markdown、完全不綁模型**（Claude Code／Codex／Cursor／Antigravity 皆可直接裝）：[deep-research](https://github.com/google-gemini/demolab/blob/main/skills/deep-research/SKILL.md)（多子代理平行研究＋單執行緒降級 fallback）、`gemini-frontend-design`。
  - **附腳本且綁 Gemini API**（需 `GEMINI_API_KEY`）：`research-visuals`（無 key 時可降級純 HTML/SVG 渲染）、`nano-banana-parallax`。
