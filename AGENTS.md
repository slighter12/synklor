# AGENTS.md — Synklor 開發契約索引

本專案為 **Synklor**（Go 1.24+ 無雜音多代理迴圈調度引擎）。完整架構與模組介面定義請直接閱讀 `docs/SPEC.md`（單一事實來源），實作任何功能前請先讀取目標 `internal/<pkg>` 鄰近檔案並提出簡短變更計畫。

## 不可違背的工程紅線（Go 防漂移護欄）
1. **邊界與結構**：嚴守 `docs/SPEC.md` 定義的 `internal/` 套件邊界，不任意新增頂層目錄；禁止為單一實作造多餘 Java 風格 Interface / Factory。
2. **嚴禁靜默 Fallback**：必填設定（路徑、模型、Schema）缺失時必須顯式回傳 error，不得用靜默預設值掩蓋契約錯誤。
3. **資源與錯誤衛生**：禁止忽略 error、漏關 HTTP `resp.Body` 或造成 Goroutine 洩漏；子程序必須綁定 `context.Context` 與 Process Group (`Setpgid`) 強殺機制。
4. **OS 級沙盒與零憑證**：
   - 所有 Worktree 檔案讀寫強制使用 Go 1.24+ `os.OpenRoot(worktreePath)`，禁止以字串拼接路徑繞過。
   - 啟動外部 CLI 或 Tester 子程序時，必須透過 `internal/agent/env.go` 白名單重建環境變數，**嚴禁透傳完整 `os.environ`**。
   - 絕不匯出、代理或複製任何第三方 CLI 的 OAuth Token 給自製 HTTP Client。
5. **驗證完整性**：禁止修改既有驗收測試來湊綠燈、禁止新增 `t.Skip` 跳過失敗測試、禁止未經授權引入冷門第三方套件（優先使用 Go 標準庫）。
6. **最小化 Diff**：每次僅實作指定 Milestone 範圍，不夾帶無關重構；若有規格未明示的假設，於回報中顯式列出。

## 必跑驗證指令（透過 Makefile 單次執行）
- 格式化、靜態檢查與競態測試：`make check`（執行 `gofmt -l .`、`go vet ./...`、`go test -race ./...`）
- 語法現代化（限乾淨 Git 狀態獨立執行）：`go fix ./...`

## 關鍵文件索引
- 架構規格、Interface 定義與 Milestones：`docs/SPEC.md`
- 跨工具沙盒避坑參考（實作 `claude.go` / `codex.go` 時必查）：`docs/coding_agent_management_reference.md`
