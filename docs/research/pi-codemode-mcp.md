# Pi：Codemode 與 MCP

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

## 1. 問題與定位

**問題一：工具結果全部流經 context。** 模型想「列出 30 個 issue、各自讀內容、只留下標了 `bug` 的」，傳統 tool calling 要跑 30 多個來回，每份結果都進 context，模型自己做過濾。成本高、慢，也容易被大量中間結果淹沒。

**問題二：工具宣告本身就佔 context。** 接上幾個 MCP server 後，動輒上百個工具宣告會一直附在每次請求裡；server 晚一點連上、工具清單變動時，宣告改變還會讓 prompt cache 失效。

**Pi 的解法**分成兩條獨立的線，再由 coding-agent 接在一起：

| 層 | 位置 | 責任 |
|---|---|---|
| `@earendil-works/pi-codemode` | `packages/codemode/` | 在 QuickJS（WASM）VM 中執行模型寫的 JavaScript；腳本**唯一的能力是呼叫注入的工具**。沒有任何 pi 依賴 |
| `@earendil-works/pi-mcp` | `packages/mcp/` | 不依賴官方 MCP SDK 的小型 client：transport-neutral 核心、stdio／Streamable HTTP／in-memory transport、OAuth 子集。沒有任何 pi 依賴 |
| codemode extension | `packages/coding-agent/src/extensions/codemode/` | 把沙箱包成內建的 `codemode` 工具：描述生成、worker 准入、store 持久化、輸出整形 |
| 巢狀呼叫 | `packages/coding-agent/src/core/nested-tool-calls.ts` + `agent-session.ts` | `ctx.executeTool()`：讓任何工具（不只 codemode）經由完整工具管線呼叫其他工具 |
| MCP extension | `packages/coding-agent/src/extensions/mcp/` | 讀 `mcp.json`、背景連線、把 server 工具註冊成 `mcp__<server>__<tool>`、`/mcp` 管理介面、OAuth 登入 |
| MCP 設定核心 | `packages/coding-agent/src/core/mcp-servers.ts` | 設定驗證、`McpExposure`、`pi.registerMcpServer()` 的 registry；**只驗證與儲存，不連線** |

```mermaid
flowchart TB
  LLM[模型] -->|codemode 呼叫: JS 原始碼| CM[codemode tool<br/>extensions/codemode]
  CM -->|execute code| SB[CodemodeSandbox<br/>packages/codemode]
  SB -->|worker thread + QuickJS wasm| VM[(VM: tools / text / image / store)]
  VM -->|call 訊息| SB
  SB -->|CodemodeTool.execute| CM
  CM -->|ctx.executeTool| NR[NestedToolCallRunner<br/>core/nested-tool-calls.ts]
  NR -->|runToolCall + tool_call/tool_result hooks| TP[工具管線]
  TP --> BT[內建工具 read/bash/...]
  TP --> MT[mcp__server__tool<br/>extensions/mcp/tools.ts]
  MT --> MC[McpClient<br/>packages/mcp]
  MC --> TR[Stdio / StreamableHttp transport]
  CM -->|只有腳本輸出| LLM
```

關鍵在於兩個套件**彼此不知道對方**：`pi-codemode` 只看到一組 `CodemodeTool { name, execute }`，`pi-mcp` 只是一個 JSON-RPC client。把 MCP 工具「藏起來、只讓腳本呼叫」這件事，是 coding-agent 透過 `ToolExposure` 組合出來的。

## 2. pi-codemode：Host 與 VM 的分離

### 2.1 一個 execution 的生命週期

`packages/codemode/src/runtime/execution.ts` 的 `Execution` 類別是所有沙箱共用的 **host 端**。它擁有腳本不能影響的一切：工具表、呼叫紀錄、輸出、deadline、abort signal，以及對 VM 回報內容的解碼。VM 跑在哪裡由 `VmLauncher` 決定：

```ts
type VmLauncher = (data: VmStartData, events: VmEvents) => VmChannel | Promise<VmChannel>;
```

| 沙箱 | Launcher | VM 所在 | 終止方式 |
|---|---|---|---|
| `CodemodeSandbox` | `runtime/host.ts` | 每次 execution 一個 worker thread | 設 `SharedArrayBuffer` 中斷旗標 + `worker.terminate()` |
| `InlineCodemodeSandbox` | `runtime/inline.ts` | 呼叫端的 thread | interrupt budget（計算 QuickJS 輪詢次數） |
| `RemoteCodemodeSandbox` | `runtime/remote.ts` | 另一個 isolate（Cloudflare Durable Object），經 RPC | 下一次 exchange 回 `{type:"stop"}`；計算中靠對方的 budget |

三者只透過 `runtime/protocol.ts` 的訊息交談，所以「差別只在 transport 與終止，不在行為」：

```
VM → host:  call{id,target,name,args} | output{item} | done{ok,value|error,writes}
            | crash{message} | started{fingerprint} | idle{seq,issued}
host → VM:  result{id,ok,payload,seq?,now?,properties?}
```

工具參數、結果、回傳值一律以 **JSON 字串**跨越邊界，worker 從不在 VM 外建構結構化值。`Execution` 的規則是「第一個終止事件獲勝」：`done`、`crash`、launcher 失敗、deadline、abort 之一先到，`finish()` 就 abort 所有進行中的工具呼叫（未 await 的呼叫記為 `cancelled`）、要求 channel 停止，之後的事件一律忽略。`execute()` **永不因腳本失敗而 reject**，失敗以 `error.kind`（`script`／`timeout`／`aborted`／`sandbox`）回傳，且保留已產生的 `output` 與 `calls`。

### 2.2 VM 內部：prelude 與 bridge

`runtime/vm.ts` 的 `startVm()` 建立 QuickJS VM（`quickjs-wasi`），它的 import 只有一個 WASI shim（clock、random、stdout/stderr 寫入，**直接丟棄**以免汙染 TUI）和一個 host-call 入口 `bridge`。接著執行 `runtime/prelude-source.ts`：

- **bridge 藏在 closure 裡**，腳本不能直接呼叫；`tools`、`ALL_TOOLS`、`text`、`image`、`exit`、`console`、`store`/`load` 與 host 提供的 globals 都建在它上面。
- **lockdown**：先凍結所有可從內建 global 到達的物件。原因是 prelude 與腳本共用同一組內建物件——腳本若改掉 `Array.prototype.toJSON`，就能讓 prelude 送給 host 的資料變形。為避免凍結造成的 "override mistake"（`this.name = "MyError"` 會丟錯），常被覆寫的屬性改成 accessor。即使如此，host 仍把無法解碼的 payload 視為 `BridgeError` → `sandbox` 錯誤（「bridge broken，腳本可能改了內建物件」）。
- 腳本被包成 `(async (tools, console) => {<code>\n})`，前綴與第一行同一行，所以堆疊的**行號**與原始碼一致。
- **stalled 偵測**：VM 沒有 timer 也沒有 I/O，若腳本仍未結束而沒有任何待決的 host 呼叫，就不可能再被喚醒，立刻失敗而不是掛到 timeout。

工具名稱同時以原名與識別字暴露：`toCodemodeIdentifier` 把非法字元換成 `_`，所以 `mcp__dev-radius__search` 也是 `tools.mcp__dev_radius__search`。

### 2.3 為什麼每次 execution 一個新 worker

`runtime/host.ts` 的註解說明了取捨：QuickJS 是同步執行的，若跑在 host thread 上，一個 `while(true){}` 就會卡住 event loop，連 deadline timer 都無法觸發。每次一個新 worker：

- 終止簡單：失控腳本（包含只會轉 microtask 的 `while (true) await null`）直接 `terminate()`，不會汙染下一次執行。
- 但 Bun 的 `terminate()` 停不了在 wasm 裡空轉的 thread，所以 host 先設 `SharedArrayBuffer` 中斷旗標，VM 的 `interruptHandler` 輪詢它；`drain()` 每執行 `JOBS_PER_POLL = 50` 個 promise job 也檢查一次（QuickJS 自己的輪詢是按 opcode 計數，對每輪只跑幾個 opcode 的 job 迴圈太稀疏）。
- 停止「只要求、不等待」worker 結束，並在 `terminate()` 後 `unref()`；需要精確計算並行數的 host 用 `onWorkerStarted(exited)` 或 `acquireWorker()` 追蹤**實際**的 worker 壽命，而不是結果何時 settle。

代價是每次約 20 ms 的啟動（含建立 VM），以及 QuickJS 是直譯器、重運算比 V8 慢。設計上腳本只做「膠水與過濾」，這個代價可接受。

### 2.4 資源限制一覽

| 限制 | 值 | 位置 |
|---|---|---|
| 套件預設 timeout | 300 s（`timeoutMs: Infinity` 關閉） | `execution.ts` `DEFAULT_TIMEOUT_MS` |
| VM heap | `memoryLimitBytes`；coding-agent 設 256 MB | `extensions/codemode/execute.ts` |
| 堆疊 | QuickJS stack guard（預設 512 KiB；inline 用較小的 `INLINE_MAX_STACK_SIZE`）→ 可捕捉的 `RangeError` | `vm.ts`、`inline.ts` |
| 輸出 | 16 Mi 字元（文字 + base64 圖）、100,000 個 item；超過拋 `RangeError` 且**捕捉了也一樣失敗** | `prelude-source.ts` |
| store | 單值 256 Ki、總計 1 Mi 字元 JSON | `prelude-source.ts` |
| Inline／Remote 的 CPU | `DEFAULT_INTERRUPT_BUDGET = 100_000` 次輪詢（M 系列約 2 s、Cloudflare 約 10 s） | `inline.ts` |

輸出上限存在的理由寫在註解中：host 在腳本結束前保留所有輸出，沒有上限的話，迴圈列印會讓 host 記憶體一路長到崩潰。

### 2.5 Store 與 `@options`：沙箱只報告，呼叫端決定

`store`/`load` 是同步的：host 把目前的值以 `options.store` 傳入（序列化成 JSON 字串快照），腳本成功時 `result.storeWrites = { set, delete }` 回報變更；**失敗的執行不回報任何寫入**。沙箱本身不持久化任何東西。

`parseCodemodeSource()`（`src/source.ts`）解析第一行的 `// @options: {"max_output_tokens":…, "timeout_ms":…}`，該行被換成空行以維持行號；未知欄位、非第一行出現、無效 JSON 都拋 `CodemodeSourceError`。沙箱**不執行**這些選項，交給呼叫端。另外提供 `CODEMODE_SOURCE_GRAMMAR`（Lark 語法），讓支援 grammar-constrained 輸入的 provider 直接產生原始 JS，而不是 JSON 跳脫過的字串。

### 2.6 決定性執行：`start()`

`sandbox.start(code, options)` 讓 host 能在重啟後重播腳本（例如從呼叫結果的耐久 log 恢復）。VM 只在 host 交付東西時執行、沒有 timer，因此只需固定剩下的非決定性來源：時間（虛擬時鐘，從 `startedAt` 開始、只隨結果的 `now` 前進且不倒退）、亂數（`seed` 的 mulberry32）、時區（UTC）、GC（移除 `WeakRef`／`FinalizationRegistry`）、結果順序（`seq` 嚴格遞增，早到的先緩衝）。VM 啟動時回報 fingerprint（引擎版本、prelude hash、限制），讓重播能拒絕不同的 VM。coding-agent 目前用的是 `execute()`，`start()` 是給 durable 執行環境的擴充點（未確認 pi 內有使用者）。

### 2.7 Cloudflare：為什麼要另外部署一個 Worker

**問題**：Workers 沒有 worker thread，也不能在執行期編譯 WASM。把 VM 放在 session 的 Durable Object 裡，計算中的腳本會卡住該 object 的所有請求（包括使用者的 abort）。README 記錄的實測（2026-10）：計算 10 秒的腳本，在 session object 內或其載入的 Dynamic Worker 內都會讓其他請求延遲 10 秒；放在**另外部署的 Worker** 的 Durable Object 中只延遲約 50 ms。

**解法**：`RemoteCodemodeSandbox` 讓呼叫端保留 host 角色（工具、呼叫紀錄、deadline、abort），遠端（`CodemodeSandboxDurableObject`，`src/cloudflare.ts`）只跑 VM：

```
client                                remote (pi-codemode-sandbox Worker)
remote.execute(request, exchange) ──▶ 以 inline launcher 啟動 VM（含 interrupt budget）
                                  ◀── exchange([...outputs, call])   每個工具呼叫一次
跑工具、回傳 result ─────────────────▶ VM 繼續
                                  ◀── exchange([...outputs, done])   終止訊息
```

輸出在遠端緩衝、隨下一次 call 或終止訊息送出，避免每行一次 RPC。範例 `packages/codemode/examples/cloudflare/` 有兩個 Worker：`sandbox/` 只 re-export `CodemodeSandboxDurableObject`；`agent/` 的 `Session` Durable Object 持有工具（一個存在 session 記憶體中的計數器），以 `getByName(sessionId)` 讓同 session 的腳本輪流共用一個 sandbox object。遠端以子類別覆寫 `maxInterruptBudget`、`maxMemoryLimitBytes` 為**上限**，不論 client 要求多少。

## 3. coding-agent 的 codemode 工具

### 3.1 工具定義（`extensions/codemode/tool.ts`）

`createCodemodeExtension()` 以 `defaultActive: false` 註冊，用 `--tools`、`defaultTools: ["+codemode"]` 或 MCP extension 自動啟用。值得注意的欄位：

| 欄位 | 值 | 理由 |
|---|---|---|
| `exposure` | `"model-only"` | 宣告給模型但**不可被呼叫**：腳本不能啟動其他腳本 |
| `prepareLoadout` | `prepareCodemodeLoadout` | 依 loadout 重寫自己與其他工具的描述（見 3.3） |
| `reachesTools` | `getScriptReach(code)` | 用到 `searchTools`/`ALL_TOOLS` 等 discovery global 時回傳 `"all"`，否則回傳原始碼中的單字；MCP extension 據此只等待腳本可能用到的 server |
| `constrainedSampling` | `{ type: "grammar", variants: { openai_lark: CODEMODE_SOURCE_GRAMMAR } }` | 有能力的模型直接寫原始 JS |
| `execute` | 經 `execute.lazy.ts` 載入 | worker 與 QuickJS wasm 在第一次呼叫才載入，不拖慢啟動 |

### 3.2 一次執行的流程（`extensions/codemode/execute.ts`）

1. `parseCodemodeSource` 取出 `max_output_tokens`（預設 10,000）與 `timeout_ms`（**預設不設**：圖片生成可能要幾分鐘）。
2. **Worker 准入**：整個 process（跨 session）最多 2 個 worker（`PI_CODEMODE_MAX_WORKERS`）。依到達順序排隊，等待時間計入 deadline，60 秒內拿不到就失敗且「腳本未執行」。上限 2 而非 1 的理由寫在註解：被取消的 worker 退出前仍佔名額，留一個給替補；60 秒上限則防止「持有 worker 的腳本在等另一個腳本」（例如 in-process subagent）造成的死鎖。
3. 由 `ctx.tools` 建立 `CodemodeTool`：每個 `execute` 呼叫 `ctx.executeTool(name, args, { signal })`，再以 `toScriptValue` 轉換——有 `outputSchema` 的工具回傳 `structuredContent`（MCP 的 `isError` 結果也是 resolve 而非 reject），其他回傳文字，失敗則 reject 並帶工具的錯誤文字。
4. globals：`searchTools`（BM25，與 `tool_search` 共用 `Bm25Ranker`）、`describeTool`、`describeNamespace`，以及 `models.*`（分類器與圖片模型，每腳本同時最多 4 個呼叫，用量計入 codemode 結果）。
5. `store` 從目前**分支**上的 `codemode-store` custom entry 重建；成功且有寫入時 `pi.appendEntry("codemode-store", {set, delete})`。因此 resume 後值仍在，且每個分支只看到自己路徑上的寫入。
6. 輸出整形：多個 text item 加 `==> text N/M <==`、`console` 集中到 `<console_output>`；超過 token 預算時保留頭尾、全文寫到暫存檔；每張圖也存檔並在圖前標出路徑（模型沒有其他方法拿到圖片的位元組）。結果以 `Script completed`／`Script failed` 開頭；失敗時列出「失敗前已做的呼叫（不會撤銷）」。

### 3.3 工具曝光與描述的穩定性

`ToolExposure`（`core/extensions/types.ts`）把「宣告給模型」與「可被呼叫」拆開：

| Exposure | 宣告給模型 | 可經 `ctx.executeTool()` 呼叫 | codemode 描述列出 |
|---|---|---|---|
| `direct` | 作用中時 | 作用中時 | `mode: only` 時列出 |
| `model-only` | 作用中時 | 否 | — |
| `codemode` | 否（除非明確啟用） | 註冊即可 | 是（受 budget 限制） |
| `deferred` | `tool_search` 載入後 | 註冊即可 | **否** |
| `hidden` | 否 | 否 | 否 |

設計重點：

- **描述依 exposure 決定，而不是依作用中集合**。`tool_search` 載入工具不會改變 codemode 描述，因此不會重新宣告 codemode、不破壞 prompt cache。`deferred` 工具（包括預設 exposure 的 MCP 工具）完全不出現在描述中，MCP server 陸續連上時描述也不變。
- **inline budget**：列出的 TypeScript 宣告共用約 3,000 token（`codemode.inlineBudget`）。`selectCatalog` 仿 OpenCode：每輪每個 namespace 放入自己最便宜的一個工具，放不下的 namespace 退出，確保「每個 namespace 都有代表，才有 namespace 被列完」。
- **`codemode.mode`**：`on`（預設）時已宣告的工具描述加上「`tools.x(args)` 會 resolve 成什麼」；`only` 時隱藏 `direct` 工具的宣告、全部改列在 codemode 描述中，逼模型透過腳本呼叫。
- 列出的宣告會附上該工具的 prompt guidelines，因為系統提示裡的規則只涵蓋已宣告的工具。

### 3.4 巢狀呼叫：`NestedToolCallRunner`

`ctx.executeTool()` 是 session 層的通用能力，codemode 只是使用者。`AgentSession._executeNestedToolCall()`（`core/agent-session.ts`）在第一次使用時建立 `NestedToolCallRunner`：

```
model-issued call "c1" (codemode)
 ├─ c1/1  read        ─┐ 經 runToolCall()：參數驗證、beforeToolCall/afterToolCall
 ├─ c1/2  mcp__gh__x   │  → extension 的 tool_call / tool_result（帶 parentToolCallId）
 └─ c1/3  bash        ─┘ → 發出 tool_execution_start/update/end（帶 parentToolCallId）
toolResult(c1).nestedCalls = { calls:[…], complete }   ← message_start 時掛上
toolResult(c1).usage      += 巢狀結果的 usage 總和
```

不變量與取捨：

- **巢狀呼叫不進 transcript**：結果只交給呼叫它的工具；agent loop 不知道它們的存在。為了可觀察性，在 toolResult 的 `message_start` 事件時把**有上限的摘要**掛到 `nestedCalls`（最多 256 筆；每筆參數 8 KB、合計 32 KB，超過只記位元組數並標 `complete: false`；錯誤文字 500 字元）。
- **用量不能遺失**：因為巢狀結果不持久化，usage 只能經 recorder 加總到外層結果的 `usage`。
- **權限一致**：permission gate 等 `tool_call` handler 對巢狀呼叫一樣生效，可以用 `parentToolCallId` 區分來源。
- **序列化規則**：agent 設為 sequential 或工具標 `executionMode: "sequential"` 時，巢狀呼叫透過 `queueTail` 互斥；持有佇列的呼叫自己的巢狀呼叫標 `holdsQueue`，不必再等自己，避免死鎖。
- 可呼叫的工具 = 作用中的 `direct` + 所有已註冊的 `codemode`／`deferred`。所以 codemode 呼叫不依賴作用中集合，`/tree`、resume、fork 後仍可用。

## 4. pi-mcp：不依賴官方 SDK 的小型 client

### 4.1 Transport-neutral 核心

```ts
interface McpTransport {           // packages/mcp/src/transports/transport.ts
  start(): Promise<void>;
  send(message: JsonRpcMessage, options?: { signal?: AbortSignal }): Promise<void>;
  close(): Promise<void>;
  onMessage(l): () => void; onError(l): () => void; onClose(l): () => void;
  setProtocolVersion?(version: string): void;
}
```

責任劃分很乾淨：**transport 負責 framing 與 I/O，逐則交付 JSON-RPC 訊息；`McpClient`（`src/client.ts`）負責其餘一切**——request id 關聯、`initialize` 握手與版本協商、逾時、取消（`notifications/cancelled`，規格禁止取消 `initialize`）、progress（帶 `progressToken`，收到 progress 就重設逾時）、server 端請求（內建 `ping`、有設定 `roots` 時的 `roots/list`）、分頁 `listAll`（防重複 cursor、最多 1,000 頁）、結果驗證。`send` 的 `signal` 在請求不再被等待時 abort，transport 承諾不再送出（例如 OAuth refresh 後的重試）。

| Transport | 檔案 | 重點 |
|---|---|---|
| `StdioTransport` | `transports/stdio.ts` | `cross-spawn`；server 自成 process group；關閉依規格：關 stdin → 500 ms 後 SIGTERM → SIGKILL，對**整個 group** 送，所以 `npx`／`uvx` 包裝的 server 不會殘留；host `exit` 時的 hook 清掉存活的 group；Windows 用 `taskkill /T /F`；stderr 保留尾端 64 KB |
| `StreamableHttpTransport` | `transports/streamable-http.ts` | 自寫 SSE 解析（單一事件大小上限）；`Mcp-Session-Id`；server→client 的 GET stream 斷線重連（指數退避，預設最多 5 次）；以 `Last-Event-ID` 續接中斷的回應串流；可注入 `fetch`；`AuthProvider` 提供 token |
| `InMemoryTransport` | `transports/in-memory.ts` | `createInMemoryTransportPair()`；`structuredClone` + `queueMicrotask` 模擬非同步交付；可手動 `emitError` 模擬故障。由 `@earendil-works/pi-mcp/testing` 匯出 |

支援範圍刻意收斂：協定 `2025-11-25`（可接受 `2025-06-18`、`2025-03-26`、`2024-11-05`）；不做 batch、舊版 HTTP+SSE、server 端、sampling、tasks（`packages/mcp/README.md`）。`toLlmContent()` 把 `CallToolResult` 轉成 pi-ai 形狀的文字與圖片，音訊、resource link、二進位資源變成短的文字占位。

為什麼不用官方 SDK？README 只陳述「不依賴官方 SDK 或其他 pi 套件」，沒有寫出理由（未確認）。從程式可推知的收益是：transport 介面小到能自己控制取消語意（`send` 的 signal）、程序群組清理、SSE 上限等細節，且 OAuth 只取需要的子集。

### 4.2 OAuth

`AuthProvider`（`src/auth-provider.ts`）只有兩個方法：`token()` 與選用的 `onUnauthorized({ response, serverUrl, fetch, token })`。帶著 `token` 是為了判斷「別的請求已經 refresh 過了」，讓並行的 401 共用一次 refresh。`@earendil-works/pi-mcp/oauth`（改編自官方 TypeScript SDK v1.29.0，MIT 授權附於 `LICENSES/`）提供：protected-resource（RFC 9728）與 authorization-server（RFC 8414）discovery、PKCE、dynamic client registration、token refresh、`insufficient_scope` 的 step-up、loopback 的 `OAuthCallbackServer`。**套件不開瀏覽器、不決定憑證存哪**——`McpOAuthStateStore` 由應用注入。

## 5. coding-agent 把 MCP servers 接成工具

### 5.1 設定與來源

- 使用者層 `~/.pi/agent/mcp.json`、專案層 `.pi/mcp.json`（**需先信任專案**）；同名時專案覆寫。只含 `enabled`／`exposure`／`toolExposure` 的專案 entry 是「覆寫旗標」，保留使用者層的 `env`、`headers`、`auth`。
- `env`、`headers` 支援 `${VAR}` 與整值的 `!command`；`command` 不是 shell 字串；`sse` 被拒絕。無效 entry 回報後略過，不影響其他 server。
- Extension 以 `pi.registerMcpServer(name, config)` 加入 session 級 server（`core/mcp-servers.ts` 的 `McpServerRegistry` 只驗證、儲存並發出 `mcp_servers_change`）；檔案設定的同名 server 優先。
- **整個 MCP 支援可被替換**：已安裝的 extension 若註冊 `/mcp`（例如 `pi-mcp-adapter`），內建支援就不讀 `mcp.json`；註冊同名 `codemode`／`tool_search` 也會取代內建工具，只要宣告 `reachesTools`。

### 5.2 連線生命週期（`extensions/mcp/index.ts`、`runtime.ts`）

| 時機 | 行為 | 理由 |
|---|---|---|
| `session_start` | 依設定立刻啟用 `codemode`／`tool_search`；等一個 event loop 後才 lazy 載入 MCP runtime 並背景連線 | 沒有 server 的 session 不付成本；先讓第一次 render 發生 |
| `before_agent_start` | 只等 `direct` 工具的 server，最多 10 秒；更新 `mcp_servers` 系統提示 section | `direct` 工具必須出現在第一次請求的宣告中；慢的 server 不能卡住 prompt |
| `tool_call` | 依 `reachesTools` 等待腳本可能碰到的 server（或全部）；直接 MCP 呼叫只等自己的 server | 延遲到真正需要時才等 |
| `notifications/tools/list_changed` | 新工具註冊；撤下的工具**以 `hidden` 重新註冊** | 工具無法反註冊 |
| 傳輸中斷 | 顯示 disconnected，下次呼叫重連；HTTP 的 408／429／5xx 連線重試兩次 | 唯讀的 resource 請求重試一次；**工具呼叫不重試**，因 server 可能已執行 |

`mcp_servers` section 改變時（例如 server 連上後有了 instructions 的摘要），Pi 把新 section **附加到對話**，而不是改寫工具宣告，讓先前的訊息仍能命中 cache。

### 5.3 命名、曝光與結果

- 名稱 `mcp__<server>__<tool>`，非字母數字底線改 `_`；清洗後衝突或過長（上限 64 字元）的名稱**全部**加 hash 後綴（`sha256(server\0tool)` 前 8 個 hex；仿 Codex，與清單順序無關）。`-` 與 `_` 只差的 server 名視為同一個。
- `McpExposure`（`codemode`／`deferred`／`direct`／`hidden`，預設 `codemode`）直接映射到 `ToolExposure`；`toolExposure` 以精確名稱或 `*` pattern 逐工具覆寫（精確優先，pattern 取第一個符合）。
- 每個 server 是一個 `ToolNamespace`（名稱、alias、description、server instructions），供 `describeNamespace()` 與 `searchTools({namespace})` 使用。Server instructions **不放進任何工具描述**，腳本自己讀。
- 結果分兩條路（`extensions/mcp/tools.ts`）：給模型的文字超過 20 KB 時保留頭尾、中段截掉並把全文存檔；給腳本的是**完整、未截斷**的 `CallToolResult`（去掉 `_meta`），因為每個 MCP 工具都宣告了 `CallToolResult` 形狀的 output schema，經 `structuredContent` 流向腳本。
- server 的 `annotations`（`readOnlyHint`、`destructiveHint` 等）原樣交給 `pi.getAllTools()`，權限類 extension 據此決定是否要確認。Resource 工具（`list_mcp_resources` 等）的 exposure 取所有有 resources 的 server 中**最寬的**一個。

### 5.4 OAuth 整合（`extensions/mcp/oauth.ts`）

連線**從不自行啟動瀏覽器流程**：帶已存的 access token，401 後試 refresh token，不行就以 `McpOAuthAuthorizationRequiredError` 失敗，等使用者在 `/mcp` 或 `pi mcp login` 登入。憑證存在 `~/.pi/agent/mcp-auth.json`，以「server 名稱 + URL」為 key（同 URL 不同名稱各自登入），以 `proper-lockfile` 保護並行寫入。支援 CIMD（`clientRegistration: "cimd"`，以 `https://pi.dev/oauth/client.json` 為 client ID）、手動 `clientId`、`authServerMetadataUrl` 覆寫錯誤的 discovery；只對沒有 `Authorization` header 的 HTTP server 啟用。

## 6. 安全邊界

| 威脅 | Pi 的處理 | 不處理的部分 |
|---|---|---|
| 腳本存取檔案、網路、process | VM 是獨立的 wasm instance，只有 WASI shim（輸出丟棄）與 bridge；沒有 timer、`fetch`、`require`、模組、`WebAssembly`；`eval` 只產生同一 VM 內的程式碼 | — |
| 腳本繞過權限 | 每個巢狀呼叫走 `runToolCall` 與 `tool_call`／`tool_result` hooks，permission gate 一樣生效 | **工具本身**的能力不受限：腳本呼叫 `bash` 就有 `bash` 的權力 |
| 腳本竄改 host 通訊 | prelude lockdown；bridge 在 closure；host 驗證所有訊息，不合法即 `sandbox` 錯誤 | — |
| 失控 CPU／記憶體 | worker + 中斷旗標、heap 上限、stack guard、輸出上限、process 級 worker 上限 | Bun 上不輪詢 interrupt 的內建函式可能讓 worker 在結果回傳後繼續算 |
| 圖片外洩管道 | `image()` 拒絕遠端 URL | — |
| 惡意專案設定 | 專案 `.pi/mcp.json` 需專案信任；建議憑證只放使用者層 | stdio server 一旦被信任就是任意程式執行 |
| 副作用的不可逆 | 失敗訊息明列「已做的呼叫不會撤銷」；MCP 工具呼叫不重試 | 不提供交易或補償 |

換言之，codemode 是**能力邊界**（腳本只能做工具做得到的事），不是權限系統；權限仍由工具管線上的 extension 負責。

## 7. 設計取捨總結

| 決策 | 理由 | 代價 |
|---|---|---|
| 兩個零依賴套件 + extension 組合 | 沙箱與 MCP client 可單獨使用（Cloudflare、其他 agent）；coding-agent 用 exposure 把它們拼起來 | 整合邏輯分散在 extension 與 session |
| QuickJS wasm 而非 Node `vm` | 真正的隔離（獨立線性記憶體、可設 heap 上限、可中斷）；同一份 VM 可跑在 Node、Bun、Workers | 直譯器較慢；每次約 20 ms 啟動 |
| 每次 execution 一個 worker | 終止簡單、不互相汙染 | 需要 process 級准入與實際壽命追蹤 |
| 巢狀結果不進 context、只記摘要 | 減少 context；仍可觀察、可計費 | 重播或審計看不到巢狀結果全文 |
| MCP 預設 `codemode` exposure，描述不列 | 宣告穩定 → prompt cache 穩定；大量工具不佔 context | 模型必須先 `searchTools()` 才知道有哪些工具 |
| 背景連線、依 `reachesTools` 等待 | 啟動不被慢 server 卡住 | 第一次用到某 server 的腳本可能要等 |
| 自寫 MCP client | 小、可控的取消／終止語意，可在非 Node 環境重用（未確認是否為主因） | 協定新功能要自己追 |

## 對照本框架

- **同樣的核心架構，不同的 VM**：本框架的 `extension/codemode` 同樣讓 `tools.<name>(args)` 經 `agent.ExecuteTool` 走「驗證 → Gate → WrapTool → Tool」，只有輸出進 context，`store`/`load` 也照 Pi 的 `codemode-store` 做法以 Custom step 跟著分支走（design.md 第 8 章）。差別在 VM：本框架用 goja 在 process 內直譯，以 `vm.Interrupt` 綁 ctx 終止，**沒有記憶體上限**（`extension/codemode/codemode.go` 明文要求不可信工作負載放在可重啟的 process）；Pi 以 QuickJS wasm + 每次一個 worker 換得 heap 上限與硬終止。
- **Exposure 簡化**：本框架只有 `ExposureDirect`／`ExposureDeferred`，把 Pi 的 `codemode` 與 `deferred` 合併成 `ExposureDeferred`，並以 `codemode.Declared` 指定要寫進描述的工具；不要的工具不註冊，所以沒有 `hidden`；沒有 `model-only`，改由 codemode 自己排除自己。Pi 把「描述依 exposure 而非作用中集合決定」作為 cache 穩定的不變量，本框架 7.1 也有同樣的考量。
- **巢狀呼叫的並行與暫停**：兩者都讓巢狀呼叫繼承同一批的並行規則並避免「持有名額的呼叫等自己的子呼叫」死鎖（Pi 的 `holdsQueue`、本框架的每層各自計算）。本框架額外規定巢狀呼叫不能 `Suspend`（Gate 要審批時改為錯誤），因為本框架的暫停是可跨 process 恢復的；Pi 的確認是同步等待 UI，沒有這個問題。
- **MCP client 的選擇相反**：本框架 `extension/mcp` 以官方 Go SDK 實作協定與 transport，且連線是應用程式在 `Open` 前做的 I/O，Extension 只註冊工具；Pi 自寫 client，並由 extension 在 session 中背景連線、依 `reachesTools` 延遲等待。本框架因此沒有 `list_changed` 動態更新與 OAuth 登入流程，換來 Kernel 無背景 goroutine 的單純性。
- **結果不明的語意是本框架的補強**：Pi 只說「MCP 工具呼叫不重試」；本框架把送出後的逾時／斷線記為 `ErrOutcomeUnknown`，唯讀或冪等工具標 `ReplaySafe`，與 crash 恢復整合。
- **仍值得借鑑**：(1) 有上限的巢狀呼叫摘要（`nestedCalls`：256 筆、參數 8/32 KB）掛在外層結果上，兼顧審計與 Store 大小；(2) inline budget 的 round-robin 目錄選擇，讓每個 namespace 都有代表；(3) 「server 摘要改變就附加到對話而不改宣告」的 cache 友善做法；(4) 腳本 stalled 偵測與輸出上限「捕捉了也失敗」的設計；(5) `CODEMODE_SOURCE_GRAMMAR` 讓模型免 JSON 跳脫直接輸出原始碼。
- 與 DeepSeek Harness 對照（見 [deepseek-harness-tools.md](deepseek-harness-tools.md)）：dsh 把 `run_code` 做成 executor、以 OS sandbox 的 Node process 執行；Pi 與本框架都把 codemode 當成普通工具，Pi 的隔離強度介於兩者之間。
