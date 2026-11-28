# DeepSeek Harness：總覽與索引

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9（2026-10-28）。本系列只描述 DeepSeek Harness（`dsh`），不屬於本框架設計；本框架見 [design.md](../design.md)。

## 1. 定位

DeepSeek Harness 是 DeepSeek 開源的 agent harness（TypeScript、MIT、developer preview），口號是 **Everything is a Plugin**。它建立在 vendored 的插件框架 [Cordis](https://github.com/cordiverse/cordis) 之上：模型 adapter、tool registry、session log、agent loop 本身都是 plugin，都能從設定替換。沒有「不能 patch 的核心」，擴充方式只有「在旁邊再掛一個 plugin」，而每筆註冊都是會在 plugin 卸載時自動撤回的 effect。

同一套 runtime 以不同 profile 出貨：Web（瀏覽器 App）、Desktop（Electron 包同一個 Web App）、headless（一次性 runner）、SDK（stdio JSON-RPC，TS/Python 客戶端）、ACP（給自動化用的標準協定）、sdk-minimal（最小、不疊 `dsh-base` 的獨立組合）。

## 2. 一張圖看分層

```
┌──────────────────────────────────────────────────────────────┐
│ 外殼   Web / Desktop / headless / SDK / ACP（同一個 dsh launcher）│
├──────────────────────────────────────────────────────────────┤
│ 組合   profile = 有序 bundle + cordis.patch.yml + --patch        │
│        agent preset：每個 Session 自己的子樹（isolate realm）    │
├──────────────────────────────────────────────────────────────┤
│ 能力   capability seams：fs · subprocess · shell · terminals ·  │
│        sandbox · approval · credentials · web · lsp · subagent… │
├──────────────────────────────────────────────────────────────┤
│ 核心   core/session · core/system-prompt · core/tools ·        │
│        core/agent（介面） · core/agent-loop（預設 driver） · llm │
├──────────────────────────────────────────────────────────────┤
│ 框架   Cordis：Context · Service · inject · effect · Fiber ·    │
│        typed events（emit/waterfall/parallel/serial/bail）      │
└──────────────────────────────────────────────────────────────┘
```

Client（瀏覽器）端也是一棵 Cordis 插件樹，經 Typert RPC 與 Host 溝通，見 [remote](deepseek-harness-remote.md)。

## 3. 系列索引

| 文件 | 主題 | 一句話 |
|---|---|---|
| [deepseek-harness-cordis.md](deepseek-harness-cordis.md) | Cordis 插件模型 | Service + `inject` + 可逆 effect + 五種 dispatch mode；waterfall 是 around-middleware |
| [deepseek-harness-composition.md](deepseek-harness-composition.md) | 組合與啟動 | 空 root + 有序 patch 層；唯一 launcher；HMR、Plugin Manager、agent preset |
| [deepseek-harness-agent-loop.md](deepseek-harness-agent-loop.md) | Agent 與 Agent Loop | 介面與 driver 分離；durable inbox；Turn/Step；`agent/pre-step`、`agent/request-error` 同 Step 重試 |
| [deepseek-harness-session.md](deepseek-harness-session.md) | Session 日誌與持久化 | append-only log + surface 投影；Model-visible means logged；相鄰遷移鏈 |
| [deepseek-harness-llm.md](deepseek-harness-llm.md) | LLM 抽象與串流 | 中立詞彙由兩個 adapter 驗證；`prepareCall` 綁定 adapter generation；request header/context |
| [deepseek-harness-tools.md](deepseek-harness-tools.md) | 工具系統與執行管線 | canonical value 與 content 分離；step-admitted tool set；單調拒絕；native vs PTC |
| [deepseek-harness-context.md](deepseek-harness-context.md) | Context 組裝 | system prompt 是 surface 上的 `system/message` 節點；runtime context 只在值改變時附加 |
| [deepseek-harness-compaction.md](deepseek-harness-compaction.md) | 壓縮 | 在 pre-step 與 overflow 觸發；摘要請求重播前綴以命中 KV cache；generation 前進才重試 |
| [deepseek-harness-capability-seams.md](deepseek-harness-capability-seams.md) | Capability seams 與安全 | Definition/Provider/Consumer 三角色；fs 與 subprocess 同一執行世界；sandbox fail closed |
| [deepseek-harness-multi-agent.md](deepseek-harness-multi-agent.md) | 多 Agent 與長時工作 | subagent、Team、goal、jobs、schedule、webhook 全部只送進同一個 inbox |
| [deepseek-harness-remote.md](deepseek-harness-remote.md) | 遠端 API 與外殼 | Typert 由業務 Service 宣告契約；Peer/Principal；session follow |

建議閱讀順序：cordis → agent-loop → session → tools → llm → context → compaction，其餘依需要。

## 4. 貫穿全系列的設計主軸

1. **沒有特權核心。** 連 loop 都是可換的 plugin（`core/agent` 只定義介面與 `agent/*` 事件，`core/agent-loop` 是預設實作）。代價是正確性大量依賴「事件契約 + 生成目錄 + 規則文件」，而非型別或 kernel 檢查。
2. **事件分三個領域。** Session events 是 durable 事實（經 `session/event` 廣播）；`agent/*` 是帶著 live `Agent` 的在途控制；capability events（`fs/*`、`tools/*`、`telemetry/*`）把政策接到 seam 上而不 import loop。新增行為的第一個決定就是選對領域。
3. **Model-visible means logged。** 每一次模型請求都必須能從 log 逐 byte 重建；新的模型可見輸入就需要新的 session event。fork、resume、transcript、telemetry、持久化都從 durable 結算推導。
4. **Surface 是唯一的模型歷史來源。** 只有帶 `surfaceOp` 的事件會成為 message；`replace` 必須列出被遮蔽的原始事件，所以壓縮這類改寫可完整重放，原始事件也不刪。
5. **Prompt cache 是一級設計目標。** request series、`system/message` in-history 更新、runtime context 只在變動時附加、摘要請求重播前綴、fork 子 agent 共用工具 schema——多處設計都由「保住 KV cache 前綴」反推，且不少是事故修出來的。
6. **拒絕單調、失敗封閉。** tool guard 沒有 allow；approval 只有 `allowed-once` 放行、缺 answerer 即拒絕；sandbox 不可用就報錯而不靜默放行。
7. **耐久事實與 process-local 授權分開。** 重啟只恢復事實，不恢復「可以自動續跑」的授權（goal `armed`、activation、job registry 都不持久）。
8. **所有外部觸發只走 inbox。** continuable subagent、Team 訊息、goal round、job 喚醒、schedule、webhook 都只是把訊息送進 Agent inbox，維持單一排序依據。

## 5. 與本框架的總體對照

| 面向 | DeepSeek Harness | 本框架（[design.md](../design.md)） |
|---|---|---|
| 擴充機制 | Cordis：service registry、typed events、可逆 effect、HMR | Go 原生：interface、middleware、建構子注入，加固定數量 hook 點 |
| 核心邊界 | 無特權核心，loop 本身可換 | Kernel = `agent` + `session`，Extension 不能換 Loop |
| 結構檢查 | 多交給 plugin（如 core 只提供通用 surface replace，配對與重試次數由 plugin 決定） | Kernel 保留結構檢查（不切在 tool result、overflow 只重試一次、必須真的寫入 Compaction） |
| 狀態來源 | append-only log + surface 投影 + 多種 projection service | 狀態 = fold(Path)，每次 `Open` 從 Path 重建 |
| 操作模型 | `Agent` handle 方法（followup/steer/inject）+ durable inbox | 操作就是值：`Command`，由 Kernel 在安全點套用 |
| 耐久寫入 | write-behind 批次 + 由 checkpoint policy 決定何時 `flush` | 先記錄再前進：每個事實先 `Commit` 再前進 |
| 組合 | YAML profile/bundle/patch，可 dump、可 patch、可熱重載 | 應用程式在 Go 組合根以程式碼組合，無設定檔層 |
| 規模 | 數百個 package、完整產品（Web/Desktop/SDK/ACP） | 小 Kernel + 官方 Extension + examples |

值得借鑑的點（細節見各篇「對照本框架」）：

- 摘要請求重播原請求前綴以重用 KV cache（本框架 `compact.Model` 以 transcript 純文字送出，做不到）。
- runtime context 以「值變動才附加的 user-role 快照」呈現，避免改寫 prompt 前綴（含 thinking signature 失效問題）。
- tool 的 canonical value 與模型可見 content 分離；`tools/pre-execute` 不准改寫參數，讓歷史、稽核與 UI 一致。
- fs 與 subprocess 視為同一個「執行世界」，換 provider 時 Bash/PTY/LSP 一起搬家。
- session 格式以嚴格相鄰、串流式的 `vN→vN+1` 遷移鏈演進，並以型別指紋審查相容性。

刻意不採用的點：

- 把結構不變量交給 plugin（本框架寧可在 Kernel 多留幾條檢查，讓寫錯的 Extension 不會破壞 Path）。
- write-behind 持久化（與「先記錄再前進」衝突）。
- 以字串事件名與執行期 dispatch mode 作為主要擴充介面（本框架以型別化 hook 點與編譯期檢查取代）。

## 6. 原始資料入口

- `docs/architecture.md`：服務地圖、Turn flow、Session log、seams、「新行為放哪裡」表
- `docs/agent-lifecycle.md`、`docs/tool-execution-pipeline.md`：序列圖與工具管線圖
- `docs/event-producer-consumer.md`：所有事件的 dispatcher/listener 矩陣（生成）
- `docs/capability-seams.md`、`docs/module-graph.md`：能力圖與套件依賴圖（生成）
- `docs/subsystems/*.md`：每個子系統一頁，含生成的 Cordis API 參考
- `.agents/notes/{implemented,proposed}/`：設計決策紀錄
