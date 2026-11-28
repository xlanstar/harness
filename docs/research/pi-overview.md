# Pi：總覽與索引

> 研究對象：earendil-works/pi @ babe30a（2026-10-29，pi-coding-agent 1.4.0）。本系列只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。

## 1. 定位

Pi 是「最小、可擴充、可以變成你自己的」agent harness（TypeScript monorepo）。它內建一組強預設（read/bash/edit/write 工具、session 樹、壓縮、codemode、MCP），但**刻意不內建** sub-agent、plan mode、權限系統——這些交給 extension、Pi package，或交給容器/VM 隔離。

同一套 agent/session 機制供四種介面使用：interactive（TUI）、print/JSON、RPC（stdin/stdout JSONL）、TypeScript SDK。

## 2. Monorepo 分層

```
┌───────────────────────────────────────────────────────────────┐
│ pi-coding-agent  CLI：AgentSession、內建工具、session 樹、壓縮、   │
│                  extensions、packages、modes（TUI/print/RPC/SDK）│
├──────────────┬─────────────┬──────────────┬───────────────────┤
│ pi-tui       │ pi-codemode │ pi-mcp       │ pi-telemetry       │
│ 差異渲染 TUI  │ QuickJS 沙箱 │ 獨立 MCP client│ 廠商中立 telemetry │
├──────────────┴─────────────┴──────────────┴───────────────────┤
│ pi-agent-core  Agent + agentLoop：AgentTool、事件流、steer/follow │
├───────────────────────────────────────────────────────────────┤
│ pi-ai          統一 LLM API：API（線路格式）× provider × Models   │
└───────────────────────────────────────────────────────────────┘

另一條線（實驗中，與上面並行、不共用程式碼）：
  pi-durable  耐久 harness（先 commit 再顯示、crash 後接續）
  pi-env      遠端執行環境（SSH + Rust daemon），供 pi-durable 使用
  chord       多 process objects + hot reload 的 host runtime（v2 以 pi-durable 為範本）
```

依賴只往下：`pi-codemode`、`pi-mcp` 不依賴任何 pi 套件，彼此也互不認識；它們如何組合（例如「MCP 工具只讓 codemode 腳本呼叫」）由 coding-agent 決定。

## 3. 系列索引

| 文件 | 主題 | 一句話 |
|---|---|---|
| [pi-ai.md](pi-ai.md) | 統一 LLM API | API／provider／`Models` 三層；錯誤一律是串流事件；跨模型 hand-off 丟棄對方 thinking |
| [pi-agent-core.md](pi-agent-core.md) | Agent 與 agent loop | 低階 `agentLoop` + 高階 `Agent`；擴充點是可包裝的 callback 欄位；listener 是 barrier |
| [pi-coding-agent.md](pi-coding-agent.md) | Coding agent 核心 | `AgentSession` 以「包住前一個」疊 hook；system prompt 存在 transcript；不做權限系統 |
| [pi-session.md](pi-session.md) | Session 格式與樹狀分支 | JSONL entry 樹；leaf 不落盤；原始紀錄永不改，只 append 投影 entry |
| [pi-compaction.md](pi-compaction.md) | 壓縮 | 三個自動檢查點 + overflow/length recovery；累積式摘要；檔案操作從 tool 參數萃取 |
| [pi-extensions.md](pi-extensions.md) | Extension 與套件生態 | jiti 載入的 TS 模組；約 40 種事件歸成 6 種組合語意；reload 重建整個 runtime |
| [pi-interfaces.md](pi-interfaces.md) | 介面與整合 | 所有模式共用 `AgentSessionRuntime`；RPC 轉送 extension UI；stdout 擁有權 |
| [pi-codemode-mcp.md](pi-codemode-mcp.md) | Codemode 與 MCP | 巢狀呼叫走完整工具管線但不進 transcript；`ToolExposure` 分開宣告與可呼叫 |
| [pi-durable.md](pi-durable.md) | 耐久 harness 與 pi-env | 原子 commit + `adopt(seq)`；crash 與 close 可區分；tool intent 記錄當時的 replay 政策 |
| [pi-chord.md](pi-chord.md) | Chord host runtime | 一切狀態歸 object 所有；factory 只宣告；reload 原地換碼、native 才重啟 |
| [pi-tui-telemetry.md](pi-tui-telemetry.md) | TUI、telemetry、evals | 行式差異渲染 + CSI 2026；callback 結束的 span；以 counter 當成本守衛 |

建議閱讀順序：ai → agent-core → coding-agent → session → compaction → extensions，再依需要看 durable / chord。

## 4. 貫穿全系列的設計主軸

1. **錯誤是資料。** `stream()` 同步回傳，auth 與 SDK 載入失敗也只變成 `error` 事件；模型失敗編成帶 `stopReason` 的 assistant 訊息；工具 throw 由 loop 轉成 `isError` 結果。
2. **原始紀錄 append-only，改變以投影表達。** 壓縮、`context_edit`、system prompt 變動都是再 append 一筆「之後如何投影」的 entry；原始 entry 留給匯出、計費與分支。
3. **Prompt cache 穩定是硬約束。** system prompt 以 `sections` 差異與 `toolsAdded`／`toolsRemoved` 附加，不改寫前綴；Anthropic 用原生 tool addition/removal 加固定 placeholder 工具；codemode 描述依 exposure 而非目前工具集合；MCP 摘要變動以新段落附加。
4. **最小核心 + 用自己的公開 API 實作內建功能。** `codemode`、`tool-search`、`mcp` 都是可被取代的 extension，藉此證明 API 夠用；sub-agent、plan mode 只出現在 examples。
5. **組合順序 = 載入順序 + 註冊順序，沒有 priority。** 衝突只產生診斷，不讓啟動失敗（Chord 是例外：因 hot reload 會改變註冊順序，registry 改依 plugin 名稱排序再由 owner `compose`）。
6. **安全靠隔離，不靠 process 內確認。** Extension 與工具同 process、同 OS 權限，process 內對話框擋不住它們；project trust 只決定載入哪些專案資源，不是安全邊界。需要邊界就用 Gondolin micro-VM、Docker 或 OpenShell。
7. **耐久性分兩代。** coding-agent 的 session 檔是「記錄」，不是恢復協定；真正的「先 commit 再前進、crash 後接續」在 pi-durable，且兩者目前不共用程式碼。

## 5. 三方對照：Pi、DeepSeek Harness、本框架

| 面向 | Pi | DeepSeek Harness（[總覽](deepseek-harness-overview.md)） | 本框架（[design.md](../design.md)） |
|---|---|---|---|
| 擴充機制 | 同 process TS 模組 + `ExtensionAPI` 事件；`Agent` 上可包裝的 callback | Cordis：service、typed events、可逆 effect | Go interface、middleware、固定 hook 點 |
| 核心可否替換 | loop 與 `AgentSession` 固定，extension 圍繞它 | 連 loop 都是可換 plugin | Kernel（`agent`+`session`）固定 |
| 歷史結構 | entry 樹（id/parentId），leaf 不落盤 | 線性 append-only log + surface 投影；fork 開新 session | Step 樹，Path 決定狀態；`Checkout` 不是 Command |
| 模型歷史 | 從 active branch 投影；compaction entry 取代舊訊息 | 只有帶 `surfaceOp` 的事件成為 message | fold(Path)，Compaction Step |
| 「每個 tool call 有 result」 | 不是 transcript 不變量；送出前由 pi-ai 補 | 失敗 step 補記 missing tool result | Kernel 保證 Path 合法 |
| 耐久 | coding-agent：記錄檔；pi-durable：原子 commit | write-behind + checkpoint policy flush | 先 `Commit` 再前進；`RecoveryEquivalence` |
| 熱重載 | `/reload` 重建整個 runtime | 細粒度 effect 撤回（HMR） | 無；每次 `Open` 從 Path 重建 |
| 權限 | 不內建，交給容器 | sandbox fail closed、approval、permission presets | `policy.Gate`、`approval` Extension |
| 組合方式 | settings + packages（npm/git） | YAML profile/bundle/patch | 應用程式 Go 組合根 |

本框架從 Pi 借用並改造的部分（細節見各篇「對照本框架」）：

- `ai` 的 API/provider 切分、overflow 判斷、`Classifier` 演算法源自 pi-ai。
- `agent.Loop` 的設定形狀參考 `AgentLoopConfig`／`AgentTool`；但把「可包裝的 callback 欄位」換成固定 hook 點與 Command，讓 Extension 的操作成為值、在安全點套用。
- Session 樹與 `Checkout` 的語意與 Pi 的 leaf 相同；但把「每個 tool call 有 result」從送出前修補提升為 Kernel 不變量。
- 壓縮的 `reserveTokens`／`keepRecentTokens`、overflow/length recovery 參考 Pi，並由 Kernel 加上結構檢查（不切在 tool result、overflow 只重試一次）。

仍值得借鑑的點：

- 壓縮時從 `read`/`write`/`edit` 參數萃取檔案操作、跨多次壓縮累積，並用固定欄位的累積式摘要。
- pi-durable 的 tool intent 同時記錄「當時的 replay 政策」，恢復時要當時與現在都 `safe` 才重跑。
- pi-durable 區分 crash 與 close、`restarts` 計數與 `restartLimit`，保證 crash loop 一定會停。
- codemode 巢狀呼叫的有上限摘要（`nestedCalls`）與 usage 加總。
- system prompt 以差異附加在 transcript，維持 prompt cache 前綴。

## 6. 原始資料入口

- `packages/coding-agent/docs/how-pi-works.md`：最短的整體說明
- `packages/coding-agent/docs/{extensions,session-format,compaction,rpc,sdk,security}.md`
- `packages/agent/README.md`、`packages/ai/README.md`
- `packages/durable/README.md`、`packages/durable/docs/spec.md`
- `packages/chord/docs/next/design.md`、`packages/chord/docs/next/explainer/`
- `AGENTS.md`：開發規則（含 Chord v2 程式風格）
