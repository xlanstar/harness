# Pi：介面與整合模式

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

Pi 有四種 CLI 模式（interactive、print、JSON、RPC）與一個 in-process 的 TypeScript SDK。`docs/how-pi-works.md` 的一句話是整個設計的核心：「All interfaces use the same agent and session mechanisms.」本文說明這句話怎麼實作：模式只是疊在 `AgentSessionRuntime` / `AgentSession`（見 [pi-coding-agent.md](pi-coding-agent.md)）上的 I/O 轉接層，各自提供三樣東西：事件輸出、Extension UI、session 替換後的 rebind。

主要來源：`packages/coding-agent/docs/cli-integration.md`、`rpc.md`、`rpc-commands.md`、`rpc-extension-ui.md`、`json.md`、`sdk.md`、`examples/sdk/*`，以及 `src/main.ts`、`src/cli.ts`、`src/rpc-entry.ts`、`src/index.ts`、`src/modes/**`、`src/core/output-guard.ts`。

---

## 1. 總覽

| 介面 | 邊界 | 輸入 | 輸出 | 生命週期 | 實作 |
|---|---|---|---|---|---|
| Interactive | 終端機 | 鍵盤、編輯器 | pi-tui 畫面 | 到使用者離開 | `modes/interactive/interactive-mode.ts`（7,217 行） |
| Print（`-p`） | 子程序 | 啟動參數、piped stdin | 最後的 assistant 文字 | 一次 | `modes/print-mode.ts`（`mode: "text"`） |
| JSON（`--mode json`） | 子程序 | 啟動參數 | session header + 事件 JSONL | 一次 | 同一個 `runPrintMode`（`mode: "json"`） |
| RPC（`--mode rpc`） | 子程序 | stdin JSONL 指令 | stdout 回應 + 事件 + Extension UI 請求 | 長駐 | `modes/rpc/rpc-mode.ts` |
| SDK | 同一 process | 方法呼叫 | `subscribe` 事件 | 由宿主決定 | `core/sdk.ts`、`index.ts` |
| `RpcClient` | 子程序（TS 端） | 型別化方法 | 事件 listener | 由宿主決定 | `modes/rpc/rpc-client.ts` |

```
         ┌────────────┐ ┌───────────┐ ┌───────────┐ ┌─────────────┐
         │Interactive │ │Print/JSON │ │   RPC     │ │ SDK 宿主     │
         │ (pi-tui)   │ │           │ │  (JSONL)  │ │（自己的程式） │
         └─────┬──────┘ └────┬──────┘ └────┬──────┘ └──────┬──────┘
   subscribe / bindExtensions / setRebindSession（各模式各自實作）
               └─────────────┴──────┬──────┴───────────────┘
                          AgentSessionRuntime
                        （AgentSession + services）
                                    │
                         pi-agent-core Agent → pi-ai
```

選擇準則（`docs/rpc.md`）：Node/Bun 宿主要完整 API 用 SDK；其他語言、需要 process 隔離、IDE、自訂 UI 用 RPC；TypeScript 但想要子程序隔離用 `RpcClient`。

---

## 2. 進入點與啟動順序

| 檔案 | 作用 |
|---|---|
| `src/cli.ts` | `pi` 執行檔（`package.json` 的 `bin` 指向 bundle） |
| `src/rpc-entry.ts` | `./rpc-entry` export：設 `process.title = "pi-rpc"`，呼叫 `main(["--mode", "rpc", ...argv])` |
| `src/main.ts` | 所有模式共用的啟動流程 |
| `src/index.ts` | SDK 的公開 API（session、compaction、Extension 型別、工具工廠、`ModelRuntime`、`RpcClient`…） |

`resolveAppMode`（`main.ts`）：`--mode rpc` → rpc；`--mode json` → json；`-p` **或 stdin/stdout 不是 TTY** → print；否則 interactive。piped stdin 有內容時 interactive 也降為 print。因此 `echo "..." | pi` 與 `pi ... > out.txt` 不必加旗標就會變成 print。

`main()` 的順序反映了「cwd 決定一切」：

1. 解析參數；非 interactive 立刻 `takeOverStdout()`（§5）。
2. 以「未信任」的 settings manager 處理 package/auth 等子指令；再以 startup settings 查 `sessionDir`、選定 session（`--resume`、`--session`、`--fork` 可能指向別的專案）。
3. 由目標 session 決定最終 cwd，定義 `createRuntime` factory：解析 project trust → 建 `SettingsManager`（帶 `projectTrusted`）→ `createAgentSessionServices` → `createAgentSessionFromServices`。之後的 new/switch/fork 都重用這個 factory。
4. `createAgentSessionRuntime(createRuntime, …)`；非互動模式沒有模型時直接報錯。
5. 依模式分派：`runRpcMode(runtime)`、`new InteractiveMode(runtime, …)`、`runPrintMode(runtime, …)`。

trust 提示也依模式而不同：print/JSON/RPC 不能顯示內建的信任對話框，未決定時依 `defaultProjectTrust`（`ask` 視同拒絕），自動化應明確給 `--approve` / `--no-approve`（`docs/security.md`）。

---

## 3. 「共用同一套機制」怎麼做到

所有模式拿到的都是同一個 `AgentSessionRuntime`，然後做三件一樣的事，只是實作不同：

| 綁定 | Interactive | Print / JSON | RPC |
|---|---|---|---|
| `session.subscribe(listener)` | 更新 TUI 元件 | JSON：每個事件 `toJsonEvent` 後寫一行；text：不訂閱，結束時讀最後訊息 | 每個事件 `toJsonEvent` 後寫一行；`agent_settled` 時檢查是否要關閉 |
| `session.bindExtensions({ uiContext, mode, commandContextActions, shutdownHandler, onError })` | 真正的 TUI 對話框；`mode: "tui"` | 不給 `uiContext` → `noOpUIContext`、`hasUI = false`；`mode: "print"`/`"json"`；錯誤印到 stderr | 協定版 UI（§7）；`mode: "rpc"`；錯誤輸出 `extension_error` 事件 |
| `runtime.setRebindSession(fn)` | 重建畫面與訂閱 | 重新訂閱 | 重新訂閱、重新綁 Extension |

**為什麼 `commandContextActions`（`newSession`、`fork`、`switchSession`、`navigateTree`、`reload`、`waitForIdle`）由模式注入？** 這些動作會**替換** `AgentSession` 本身，而 `AgentSession` 不能替換自己，只有 `AgentSessionRuntime` 能；同時替換後模式必須 rebind 自己的訂閱。所以 Extension 的 slash command 呼叫 `ctx.newSession()` 時，實際走的是「模式 → runtime → rebind 模式」這條路。每個模式的實作幾乎逐字相同（`print-mode.ts` 與 `rpc-mode.ts` 的 `rebindSession`），差別只在 UI 與錯誤輸出。

**Extension 如何得知自己在哪個介面**：`ctx.mode`（`"tui" | "rpc" | "json" | "print"`）與 `ctx.hasUI`。RPC 的 `hasUI` 是 `true`，因為對話框經協定可用；只有 `ctx.mode === "tui"` 才能用 `custom()`、元件 factory、原始終端輸入（`docs/extensions.md` 的 ctx.mode 一節）。

**指令也共用**：RPC 的 `prompt`、`steer`、`follow_up`、`compact`、`set_model`… 幾乎是 `AgentSession` / `AgentSessionRuntime` 方法的一對一轉譯（`rpc-mode.ts` 的 `handleCommand`）。TUI 的鍵盤操作、SDK 的方法呼叫、Extension 的 `pi.*` API 也落到同一組方法，所以「使用者能做的，Extension 與外部程式也能做」。

---

## 4. Print 與 JSON 模式

`runPrintMode` 一個函式服務兩種輸出：

```
JSON 模式：寫 session header → rebind → prompt(initialMessage) → prompt(每個 messages[i]) → dispose
                                   └── 每個 AgentSessionEvent 一行 JSONL
text 模式：同上，但只在最後讀 state.messages 的最後一則 assistant，寫出其 text
```

| 面向 | text | JSON |
|---|---|---|
| 成功輸出 | 最後 assistant 的文字區塊 | 所有事件（含 header） |
| `stopReason` = `error`/`aborted` | 錯誤訊息到 stderr，exit 1 | 留在事件流中，exit 0（需自行檢查） |
| `stopReason` = `length` | 印出部分文字 + stderr 警告，exit 1 | 同上，exit 0 |
| 例外 | exit 1 | exit 1 |
| SIGTERM / SIGHUP | 殺掉追蹤中的 detached 子程序、dispose，exit 143 / 129 | 同左 |

`session.prompt()` 會等到 `agent_settled` 才 resolve（重試、compaction 恢復都包含在內），所以多個 prompt 只要依序 `await` 即可。

**JSON 事件的線路格式**（`modes/json-event.ts`）。問題：記憶體中的 `message_update` 帶著累積的 `partial` 訊息快照，原樣序列化會讓每個 delta 都重送整則訊息，輸出量是 O(n²)。做法：`toJsonEvent` 移除 `partial`，只留 delta 與固定大小的累積 `usage`；`toolcall_start` 補上 tool call 的 `id` 與 `toolName`（否則 client 拿不到）。重建規則因此是：`message_start` 給初始訊息、delta 累加、`message_end` 給權威的最終訊息（`docs/json.md`）。JSON 與 RPC 共用這個型別（`JsonAgentSessionEvent`），差別只是 JSON 有 session header（`{"type":"session","version":3,…}`），RPC 沒有、改用 `get_state`。

**Backpressure 傳回 agent loop**。JSON 與 RPC 模式除了 session 訂閱外，還在 `session.agent` 上掛一個 async listener：`await waitForRawStdoutBackpressure()`。`Agent` 會等待 listener，所以讀取端不讀 stdout 時，pipe 滿了就會讓 agent loop 停下，而不是在記憶體中無限累積事件。代價寫在文件裡：client 必須持續讀 stdout，否則會卡住 Pi。

---

## 5. stdout 的擁有權（output guard）

**問題**：在 print/JSON/RPC 模式，stdout 是協定或結果通道；但 Extension、第三方套件、甚至 Node 的 warning 都可能 `console.log`，一行雜訊就會讓 JSONL client 解析失敗。

**做法**（`src/core/output-guard.ts`）：

- `takeOverStdout()` 在非 interactive 模式啟動時就呼叫，把 `process.stdout.write` 換成寫到 stderr 的版本，同時保留原始的 write。
- 只有 `writeRawStdout()` 能寫真正的 stdout；寫入串成一條 promise 鏈保持順序，遇到 `EAGAIN`/`EWOULDBLOCK`/`ENOBUFS` 時 10ms 後重試。
- `flushRawStdout()` 在結束前等所有寫入完成；`waitForRawStdoutBackpressure()` 供 §4 的 backpressure 使用。
- `rpc-entry.ts` 另外把 `process.emitWarning` 設成空函式。

結果是一個簡單的合約：**stdout 只有協定紀錄，診斷與日誌一律在 stderr**，`docs/rpc.md`、`docs/json.md` 都把它寫成 client 可依賴的保證。

---

## 6. RPC 模式

### 6.1 紀錄種類

| 方向 | 紀錄 | 用途 |
|---|---|---|
| stdin | 指令（`type` + 選用 `id`） | prompt、查狀態、改設定、管 session |
| stdout | `response`（`command`、`success`、`data`/`error`，帶回 `id`） | 指令處理結果 |
| stdout | session 事件（無 `id`） | run、訊息、工具、佇列、compaction、retry |
| 雙向 | `extension_ui_request` / `extension_ui_response` | Extension 的對話框與通知（§7） |

RPC 專屬事件：`bash_execution_update`（帶原 `bash` 指令的 `id`，串流完整輸出；最終回應可能被截斷）、`extension_error`。

### 6.2 指令集（`modes/rpc/rpc-types.ts`）

| 類別 | 指令 | 對應 |
|---|---|---|
| Prompting | `prompt`（可帶 `streamingBehavior`）、`steer`、`follow_up`、`abort`、`clear_queue` | `AgentSession.prompt/steer/followUp/abort/clearQueue` |
| Session | `new_session`、`switch_session`、`fork`、`clone`、`get_fork_messages`、`set_session_name`、`export_html` | `AgentSessionRuntime.*`（替換後 rebind） |
| 狀態 | `get_state`、`get_messages`、`get_entries`（`since`）、`get_tree`、`get_last_assistant_text`、`get_session_stats`、`get_commands` | 唯讀查詢 |
| 模型 | `set_model`、`cycle_model`、`get_available_models`、`set_thinking_level`、`cycle_thinking_level`、`get_available_thinking_levels` | 模型與 thinking |
| 行為 | `set_steering_mode`、`set_follow_up_mode`、`compact`、`set_auto_compaction`、`set_auto_retry`、`abort_retry` | 佇列、壓縮、重試 |
| Shell | `bash`（`excludeFromContext`）、`abort_bash` | 先發 `user_bash` 給 Extension，未被接手才 `executeBash` |

### 6.3 關鍵行為與理由

- **指令並行處理，用 `id` 對應**：每一行都 `void handleInputLine(line)`，不等前一個完成；長的 `compact` 不會擋住 `get_state`。所以回應順序不保證，client 必須以 `id` 對應。
- **`prompt` 的回應在 preflight 之後、run 完成之前**：`prompt` 不等 run 結束（否則 RPC 無法在 run 中送 `steer`），但也不在收到時就回成功，而是透過 `PromptOptions.preflightResult` 回呼，在「已被 Extension 指令處理 / 已排入佇列 / 已開始 run」時才回 `{"disposition": "handled" | "queued" | "started"}`；在那之前丟出的錯誤（沒有模型、沒有 auth、compaction 中）就回 `success: false`。`handled` 表示不會有 run，client 不該等 `agent_settled`。
- **以 `agent_settled` 判斷完成**，不是 `agent_end`（後者之後還可能有重試、overflow 恢復、排隊訊息）。`RpcClient.promptAndWait()` 在送出前先掛 listener，避免快速完成時漏掉事件。
- **嚴格 LF 分框**：`jsonl.ts` 的 `attachJsonlLineReader` 只以 `\n` 切行、去掉尾端 `\r`，刻意不用 Node `readline`，因為它也會在 `U+2028`/`U+2029` 切行，而這兩個字元在 JSON 字串中合法。文件把這點寫成 client 端的要求。
- **解析失敗**：回 `{"type":"response","command":"parse","success":false}`，沒有 `id`。
- **關閉**：stdin EOF → 依序 dispose runtime、flush stdout、exit。Extension 呼叫 `ctx.shutdown()` 只設旗標，等目前指令處理完或 run 發出 `agent_settled` 才真正關閉，不在 run 中途切斷。

---

## 7. Extension UI 經 RPC 轉給外部前端

Extension 只認識 `ExtensionUIContext`（`ctx.ui.select/confirm/input/editor/notify/setStatus/setWidget…`），不知道背後是 TUI 還是外部前端。RPC 模式提供一個以協定實作的版本（`rpc-mode.ts` 的 `createExtensionUIContext`）：

```mermaid
sequenceDiagram
  participant X as Extension（tool_call handler）
  participant R as rpc-mode
  participant C as 外部 client
  X->>R: await ctx.ui.confirm("Allow?", cmd, {timeout: 10000})
  R->>R: id = randomUUID()，存入 pendingExtensionRequests
  R->>C: {"type":"extension_ui_request","id","method":"confirm",...,"timeout":10000}
  Note over X: tool 呼叫在此等待
  C->>R: {"type":"extension_ui_response","id","confirmed":true}
  R->>X: resolve(true)
```

| 類別 | 方法 | 行為 |
|---|---|---|
| 對話框 | `select`、`confirm`、`input`、`editor` | 發 request 並等待同 `id` 的 response；`timeout` 到期或 `signal` abort 時由 **Pi 端**以預設值 resolve（`undefined` / `false`），client 不必追蹤逾時 |
| 單向通知 | `notify`、`setStatus`、`setWidget`（只支援字串陣列）、`setTitle`、`set_editor_text` | 只發 request，client 可顯示或忽略 |
| 降級 / 無作用 | `custom()` 回 `undefined`、`onTerminalInput` no-op、`setFooter`/`setHeader`/`setEditorComponent` 等 no-op、`getEditorText()` 回 `""`、`setTheme` 回失敗 | 需要真實終端的能力 |

設計重點：

- **逾時在伺服器端**：client 掛掉或沒實作某個對話框時，Extension 不會永遠卡住；預設值都偏向「拒絕/取消」（`confirm` 預設 `false`）。
- `extension_ui_response` 在 `handleInputLine` 中先於一般指令處理，不產生 `response` 紀錄。
- 這個子協定讓「permission gate」類 Extension 在 IDE 或網頁前端也能運作，而 Extension 程式碼不需要知道自己在哪個介面。限制是：等待是同步的（在 `tool_call` handler 內 await），Pi process 必須活著直到回應抵達。

---

## 8. `RpcClient`

`RpcClient`（`modes/rpc/rpc-client.ts`，從套件根目錄匯出）是 TypeScript 端的參考 client：以 `spawn("node", [cliPath, "--mode", "rpc", …])` 啟動子程序，替每個指令產生 `id`、以 `pendingRequests` 對應回應，提供與 `RpcCommand` 一對一的型別化方法（`prompt`、`steer`、`getState`、`fork`、`getTree`…），加上 `onEvent`、`waitForIdle`、`collectEvents`、`promptAndWait`。它讓「TypeScript 但要 process 隔離」的宿主不必自己寫協定；`examples/rpc-client.ts` 與 `examples/rpc-extension-ui.ts`（搭配 `examples/extensions/rpc-demo.ts`）納入 repo 的型別檢查。

---

## 9. TypeScript SDK

```ts
const { session } = await createAgentSession();
session.subscribe((e) => { /* message_update、agent_settled… */ });
await session.prompt("What files are in the current directory?");
session.dispose();
```

SDK 不是一個「模式」，而是直接使用 CLI 用的同一批類別。`createAgentSession`（`core/sdk.ts`）的每個邊界都可注入，未注入時使用與 CLI 相同的預設：

| 選項 | 預設 | 替換用途 |
|---|---|---|
| `modelRuntime`、`model`、`thinkingLevel`、`scopedModels` | `ModelRuntime.create()`（`auth.json`、`models.json`） | 自帶憑證、執行時金鑰（`setRuntimeApiKey`） |
| `settingsManager` | `SettingsManager.create(cwd, agentDir)` | `SettingsManager.inMemory({...})` |
| `sessionManager` | 持久化到 session 目錄 | `SessionManager.inMemory()` |
| `resourceLoader` | `DefaultResourceLoader`（Extension、skills、prompts、themes、context files） | 自訂物件：宿主完全掌控資源（`examples/sdk/12-full-control.ts`） |
| `tools`、`noTools`、`excludeTools`、`customTools` | `defaultTools` 設定或 read/bash/edit/write | allowlist、denylist、額外工具 |
| `cwd`、`agentDir` | `process.cwd()`、`~/.pi/agent` | 多工作區宿主 |

幾個與 CLI 刻意不同之處：

- **SDK 不自動載入內建 Extension**（codemode、tool search、MCP）。宿主要自己把 `createMcpExtension()` 等放進 `DefaultResourceLoader` 的 `extensionFactories`，並呼叫 `session.bindExtensions()` 才會觸發 `session_start`、連上 MCP server（`docs/sdk.md` 的 Codemode and MCP）。文件沒有寫理由；推測是讓嵌入方明確選擇是否要網路連線與額外工具（未確認）。
- **`SessionManager` 是權威**：要還原外部歷史，就用含有那些 entry 的 manager 建 session；直接指派 `session.agent.state.messages` 不算數。
- **替換 session 要用 `AgentSessionRuntime`**：`createAgentSessionRuntime` + `createAgentSessionServices` + `createAgentSessionFromServices`，每次替換後重新 `bindExtensions` 與 `subscribe`（`examples/sdk/13-session-runtime.ts`），與 CLI 模式的 rebind 是同一個模式。
- 範例 `examples/sdk/01`–`14` 依主題拆分（模型、system prompt、skills、工具、Extension、context files、模板、憑證、設定、sessions、full control、runtime、codemode+MCP），全部納入型別檢查。

---

## 10. 與 pi-tui 的關係

Interactive 模式是唯一依賴 `@earendil-works/pi-tui` 的模式。pi-tui 是獨立套件：差異渲染、CSI 2026 同步輸出、main-screen 與 alternate-screen 兩種 renderer、元件（Editor、Markdown、SelectList…）。`modes/interactive/tui-renderer.ts` 的 `createInteractiveTui` 是組合根，依 `tuiMode: "regular" | "fullscreen"` 建 `TuiMainScreen` 或 `TuiAltScreen`；`interactive-mode.ts` 訂閱 `AgentSessionEvent` 更新元件，並提供真正的 `ExtensionUIContext`（含 `custom()`、自訂編輯器、footer/header、widget 元件）。TUI 本身的細節不在本文範圍。

關鍵是依賴方向：`AgentSession` 不認識 TUI（只有 `theme` 用於 HTML 匯出），TUI 只是另一個 subscriber + UI context 提供者，所以 print/RPC/SDK 不必載入任何終端程式碼。

---

## 11. CLI 整合的其他面向

- **改名 fork**：`package.json` 的 `piConfig: { name, configDir }` 改變 CLI 名稱、設定目錄（例如 `.my-agent`）與衍生的環境變數名（`docs/cli-integration.md`），讓下游產品直接 fork 而不用改程式。
- **RPC 拒絕 `@file` 參數**：`docs/rpc.md` 要求檔案內容改經 `prompt` 指令送；可視為讓 RPC 只有協定這一條輸入路徑（理由為推測，未確認）。
- **子程序識別**：`rpc-entry.ts` 設 `PI_CODING_AGENT=true`、`AI_AGENT=pi`，讓被呼叫的工具知道自己在 agent 中執行。

---

## 12. 設計取捨

| 取捨 | 得到 | 代價 |
|---|---|---|
| 模式 = 薄 I/O 轉接層，全部共用 `AgentSessionRuntime` | 行為一致；新介面只需實作 subscribe、UI context、rebind | 每個模式重複一份幾乎相同的 `rebindSession` |
| RPC 協定 ≈ `AgentSession` 方法的一對一轉譯 | 協定隨 API 自然成長、易懂 | 協定與內部 API 耦合；新增方法常要同步改 `rpc-types.ts`、`RpcClient` |
| 線路事件只送 delta，`message_end` 給權威快照 | 輸出量線性；client 容易校正 | client 必須自己累加；漏掉事件要等 `message_end` 才能修正 |
| stdout backpressure 回推到 agent loop | 不會無限緩衝 | 不讀 stdout 的 client 會讓 Pi 停住 |
| Extension UI 經協定同步等待，逾時由 Pi 端處理 | Extension 無需知道介面；client 故障不會卡死 | 等待期間 process 必須存活，無法跨 process 暫停 |
| SDK 預設不載內建 Extension | 宿主明確決定要哪些工具與連線（推測） | CLI 與 SDK 的預設行為不同，需看文件 |

---

## 對照本框架

- **「同一套機制」的位置不同**：pi 的共用點是一個長駐、可變的 `AgentSession` 物件，各模式以 subscribe + `bindExtensions` + rebind 接上；本框架的共用點是 `Command` 值與 `session.Session`（`Open`/`Do`/`Run`），這是借自 pi「TUI、RPC、print 與 Extension 都呼叫同一組 `AgentSession` 方法」。差別在本框架 `Open` 很便宜、狀態全在 Store，沒有「替換後要 rebind」的生命週期問題（第 10 章「Host / Session 生命週期」不做）。
- **不內建介面模式**：pi 自帶 interactive/print/JSON/RPC 與 `RpcClient`；本框架把 UI、slash 指令、對外 I/O 列為應用層（第 10 章），`examples/*` 各自是完整的組合根。pi 的 RPC 指令集可以當作「應用程式要對外暴露哪些 Command」的檢查清單。
- **事件與完成判斷**：pi 區分 `agent_end` 與 `agent_settled`，本框架以 `Settled` Step 與 `Run` 迭代器的 `Done` 表達同一件事，而且 `Settled` 寫在 Path 上、crash 後可判讀。pi 的 `Run` 對應物 `prompt()` 會等到 settled，與本框架 `Run` 直到停下的語意一致。
- **串流與 backpressure 取捨相反**：pi 線路只送 delta、讓 stdout backpressure 停住 agent loop；本框架 Observer 在 Kernel 事件鎖內執行，`extension/live` 合併 delta 後交給不阻塞的 `Publish`，滿了就丟棄並計數，`Progress` 是快照而非增量，寧可漏事件也不拖慢 loop。兩者都把「最終權威內容」放在別處（pi：`message_end`；本框架：Path）。
- **Extension UI 與審批**：pi 經 `extension_ui_request` 同步等待，逾時由伺服器端給預設值；本框架需要跨 process 暫停（例如審批時使用者離線），改成可恢復的 Gate 與 `extension/askuser`，暫停狀態寫在 Path，回應以 `Resume` 送回。
- **仍值得借鑑**：(1) stdout 擁有權（`takeOverStdout` 把雜訊導到 stderr）與嚴格 LF 分框（不用會在 `U+2028` 切行的 reader），任何以 JSONL 對外的應用都適用；(2) `prompt` 回應帶 `disposition`（`handled`/`queued`/`started`），讓 client 知道是否該等完成，本框架應用層的 `Do` 回應可參考；(3) Extension 以 `ctx.mode` / `hasUI` 判斷能力並優雅降級，對同時有 CLI 與 Backend 的應用程式很實用。
- 與 DeepSeek Harness 相比（見 [deepseek-harness-remote.md](deepseek-harness-remote.md)）：dsh 讓所有外殼（Web、Desktop、SDK、ACP）都是同一棵 Cordis 插件樹上的不同「對外介面」插件，經 Typert RPC 溝通；pi 是一個 CLI 程式內建四種模式加 SDK，結構較扁平。
