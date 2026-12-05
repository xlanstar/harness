# DeepSeek Harness：工具系統與執行管線
> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 的「工具」這條垂直切面：工具怎麼宣告、怎麼被一個 step 看見、由誰排程、經過哪些政策層、結果怎麼正規化與落盤，以及大輸出、逾時、審批、UI 呈現這些橫切關注點如何以 plugin 掛上去。主要來源是 `docs/subsystems/tools.md`、`docs/tool-execution-pipeline.md`、`packages/core/tools/README.md`，以及 `.agents/notes/` 下的設計決策。

---

## 1. 元件與責任劃分

dsh 建在 Cordis（plugin／service／event／effect 框架）之上，工具系統拆成「registry + 共用管線」「executor」「可選 capability seam」「政策 plugin」四類，彼此只透過 `ctx.*` service 與 `tools/*` 事件耦合。

| 元件（package） | 角色 | 擁有什麼 |
|---|---|---|
| `dsh-tools`（`packages/core/tools`） | Registry + 共用管線 | `ctx.tools`、`ToolDefinition`／schema DSL、scope 分層、restriction、guard、step admission、`ToolExecutionPipeline`、批次排程器 `executeToolBatch`、`tools/*` 事件、presentation 詞彙 |
| `dsh-tool-executor-native` | Executor | 模型直接呼叫每個可見工具；整份檔案只有 35 行，全部委派給共用管線 |
| `dsh-tool-executor-ptc` | Executor | `run_code` transport、SDK 產生（TS／Python）、巢狀 sub-call 排程、`tool/ptc-dispatch*` 事件 |
| `dsh-ptc-runtime` ＋ `dsh-ptc-runtime-node` | Capability seam | `ctx.ptcRuntime`：執行一段程式、橋接 binding、回報 `{ value, logs, error }`；完全不認識工具 |
| `dsh-user-approval` | Seam（單 package） | `ctx.approval`、`approval/request` answerer waterfall、`approval/asked`／`approval/decided` 稽核事件、session 級 `ask`／`never` 政策 |
| `dsh-tool-call-timeout-policy`（`packages/guard/timeout-policy`） | 政策 plugin | 以 `tools/execute` 包住宣告了 `timeoutMs` 的工具 |
| `dsh-repeat-tool-reminder` | 政策 plugin | 在 `tools/post-execute` 偵測完全相同的重複呼叫，附加提醒 context |
| `dsh-spill` ／ `-local` ／ `-policy` | Seam + 政策 | `ctx.spillStore.saveText()`；policy 在 post-execute 把超量結果換成頭尾預覽 + locator |
| `dsh-agent-loop` | 呼叫端 | 每個 step `resolve` 工具集、呼叫 `ctx.tools.execute()`、把 `additionalContexts` 排入下一個 step |
| `dsh-agent-tool-presentation` | 已棄用 | 舊的 per-preset `mode: native|ptc` 選擇器；新設定直接掛 executor（`packages/core/agent-tool-presentation/README.md`） |

```
            ┌──────────────── agent-loop（每個 step）────────────────┐
            │ resolve(toolSet) → assemble(prompt, toolSet) → model   │
            │ → ctx.tools.execute({calls, agent, log, toolSet})      │
            └───────────────────────────┬────────────────────────────┘
                                        │ 依 scope 鏈選最近的 executor
                 ┌──────────────────────┴───────────────────────┐
         NativeToolExecutor                               PtcExecutor
                 │                                    run_code ─► ctx.ptcRuntime
                 │                                         │ bindings（tools.*）
                 └──────────► ToolExecutionPipeline ◄──────┘（sub-call 也走同一條）
                     prepare（pre-execute → ask → guards）
                     dispatch（tools/execute → body）
                     complete（projectContent → post-execute → finalizeContent → tools/result）
                                        │
        政策 plugin：timeout-policy / spill-policy / repeat-reminder / hooks 橋接 / approval answerers
```

設計主軸：**registry 只管「哪些工具、長什麼樣」，executor 管「模型如何呼叫、如何排程與落盤」，政策全部是 waterfall listener 或 guard**。工具本體不該內建部署政策（`docs/cookbook/adding-a-tool.md`「Execution policy and observation」）。

---

## 2. `ToolDefinition`：一個工具的契約

`ToolDefinition` 繼承 model-facing 的 `ToolSchema`，再加上只存在於 host 端的欄位（`docs/subsystems/tools.md`）。依「誰會讀到」分層如下：

| 層 | 欄位 | 讀者 | 備註 |
|---|---|---|---|
| Model-facing | `name`、`description`、`parameters`、`deferLoading?` | 模型（經 prompt assembly） | `schemas()` 以 **allowlist** 投影，其他欄位絕不上線 |
| 執行 | `execute(args, exec)` | 管線 | 只回傳一個 canonical JSON value |
| 輸出契約 | `output: { schema, render, presentationMeta? }` | 管線、PTC、UI | **必填**；`render` 把 value 投影成 `ContentBlock[]` |
| 排程 metadata | `isConcurrencySafe?(args)`、`timeoutMs?` | 排程器、timeout plugin | 都不送給模型 |
| 內容掛勾 | `projectContent?`、`finalizeContent?` | 管線 | 見下文 |
| 呈現 | `presentCall?`、`presentResult?` | Host 端 UI 消費者 | 純函式，replay 時也會被呼叫 |

### 2.1 Canonical value 與 content 分離

工具本體**不再回傳 content blocks**，而是回傳一個符合 `output.schema` 的 lossless JSON value；registry 依序做 snapshot → schema 驗證 → deep-freeze → `render(args, value)`（`.agents/notes/archived/architecture/2026-07-20-canonical-tool-output-contract.md`）。

- **為什麼**：PTC 程式需要穩定的領域值（job id、路徑、structured result），不該從 prose 裡刮；若讓工具同時回傳 value 和 content，兩者可能不一致，政策也無法判斷誰是權威。
- **落盤只存 content**：`tool/result` 事件只保存 `content`、`error`、`meta`；`value` 是 execution-local，replay 無法重建。這是刻意的：中間值不是模型歷史，不該變成 session format 的承諾。
- **content 替換 ≠ 遮蔽**：post-execute 只替換 content 時，PTC 程式仍拿得到 value；需要保密就 block 或替換 value。

### 2.2 Schema DSL

`ValueSchemaSpec` 是參數與輸出共用的一套詞彙：`string`、`number`、`integer`、`boolean`、`null`、`array`、`object`、author-only `json`、exact-one `oneOf`。`defineTool()` 讓三件事看同一份宣告（`packages/core/tools/src/schema.ts`）：

1. `InferArgs`／`InferValue` 推導 TypeScript 型別（16 層容器內精確，之後退回 `JsonValue`，避免型別實例化爆棧）；
2. 編譯成 raw JSON Schema 給模型；
3. 執行期 `validateArgs()`（失敗 → `ToolArgsError`／`INVALID_ARGS`）與輸出驗證（`ToolOutputError`／`INVALID_TOOL_OUTPUT`）。

Raw schema（MCP、subagent、workflow、動態註冊）走「enforced subset」：`assertSupportedJsonSchema()` 對不支援的 keyword **拒絕**而非默默忽略——宣告了就一定被執行驗證。物件明確宣告 `additionalProperties`；參數根則是隱式開放物件、以 per-property `required: true` 標示必填。

### 2.3 `projectContent` 與 `finalizeContent`

兩個都是工具自有的「content 改寫點」，位置不同、保證不同：

| | `projectContent` | `finalizeContent` |
|---|---|---|
| 時機 | dispatch 之後、`tools/post-execute` **之前** | 所有政策之後、`tools/result` 之前 |
| 何時跳過 | 繞過 post-execute 的管線失敗 | **從不**：每個正規化結果恰好呼叫一次，包括參數無效、被拒、管線失敗 |
| 可改什麼 | 只換 content；政策之後仍可覆蓋 | 只換 content；必須同步、total、不得 throw |
| 典型用途 | MCP 把執行時準備好的真實圖片 block 裝進結果（`packages/mcp/mcp-client/src/tools.ts`） | 工具自己的輸出位元組上限：`tool-terminal`、`tool-jobs` |

兩個 callback 都在呼叫開始時就被 snapshot，所以中途 hot-reload 換掉定義也不影響進行中的呼叫。

### 2.4 條件工具（`when`）

`ctx.tools.register(definition, { when })` 的條件在**每個 step 評估一次**，輸入是 `{ agent, modelSelection, signal }`（`packages/core/tools/README.md#conditional-tools`）。false 時工具同時從宣告、PTC binding 與執行中消失；條件 throw 會讓 step 準備失敗（`TOOL_ACTIVATION_FAILED`），不當成「不可用」。典型用途是依當前模型能力開關工具（例如影像輸入）。

---

## 3. Registry：scope、restriction 與 step-admitted tool set

### 3.1 分層可見性

Registry 以 `ScopedLayers` 存放 deployment（global）→ preset → agent 的分層（`packages/core/tools/src/index.ts`）：

- **Scoped 註冊遮蔽 global 同名工具**；同一層重名、或使用保留名 `run_code` 會直接失敗。
- **`restrict({ allow, deny })` 只作用於繼承來的工具**（global 與祖先 scope），多個 restriction 取交集；scope 自己註冊的工具豁免，讓被委派的 child 一定保有它回報結果所需的工具。deny-only 會放行之後新增的未列名工具，allow-list 則排除。
- 所有註冊都是 Cordis effect：plugin 卸載即自動反註冊。
- 註冊、反註冊、restriction 變更發出 `tools/change`；executor 變更**不**發。

### 3.2 每個 step 的 admission

`ctx.tools.resolve()` 產出一個 `ResolvedToolSet`，它是一個 step 的「工具快照」：

```mermaid
sequenceDiagram
  participant L as Agent loop（preStep）
  participant T as ctx.tools
  participant P as systemPrompt
  participant X as executor
  L->>T: resolve({agent, modelSelection, signal})
  T-->>L: toolSet（逐一評估 when）
  L->>P: assemble({..., toolSet}) 宣告與 executor sections
  L->>L: agent/pre-step → 模型串流
  L->>T: execute({calls, toolSet, log})
  T->>X: 同一個 toolSet 套用到每個 call（含 PTC sub-call）
  L->>T: toolSet.dispose()（批次 settle 後，finally）
```

關鍵不變量（`packages/core/agent-loop/src/agent.ts` 的 `preStep`／`turn` 與 `ResolvedToolSet.view`）：

- **宣告的就是能執行的**：同一個 set 決定該 step 的宣告、executor section、以及整批（含巢狀）呼叫。沒有 set 的呼叫只看得到無條件工具，條件工具回 `UNKNOWN_TOOL`。
- **身分比對**：`view()` 每次都重新比對目前註冊的 definition 與 registration 物件是否仍是 admission 當下那一個；同名替換、新 restriction 或 dispose 之後，**尚未開始**的呼叫都會失敗為 `UNKNOWN_TOOL`，已開始的保留原本的決定。所以 hot reload、MCP 重連在 step 中途重新註冊，只會讓本 step 未開始的呼叫失敗，下一個 step 宣告並使用新版本。
- **只認原 scope**：`view(scope)` 對其他 scope 一律回傳空集合。
- 同一個 step 內的模型重試沿用同一個 set，不重新評估條件。

工具清單在對話中途變動時，loop 比對前後 `request/header.tools`，產生 `tool-registry` 來源的 `developer/message`（加入／移除），再由 adapter 依 provider 能力投影成 DeepSeek 的 `tool_addition`／`tool_removal` 等（`.agents/notes/implemented/architecture/2026-09-20-dynamic-tool-updates.md`）。這屬於 request 組裝，此處只點到為止。

---

## 4. `ToolExecutor`：誰決定「模型怎麼呼叫工具」

```ts
interface ToolExecutor {
  readonly sections?: readonly ToolPromptSection[]   // executor 自有的 prompt 段落
  describe(tools: readonly ToolDefinition[]): ToolModelInput  // 要宣告給模型的 schemas
  execute(input: ToolBatchInput): Promise<ToolBatchResult>    // 整批原始 tool-call
}
```

- **選擇**：`setExecutor()` 掛在 deployment、preset 或 agent scope；每個 scope 最多一個，`ctx.tools.execute()` 在**每批開始時**沿 scope 鏈選最近的。
- **卸載不 fallback**：executor 卸載後該 scope 的選擇變成 unavailable，新批次 reject，而不是默默落到另一個 executor（例如 PTC 卸載不會退回 native）；已接受的批次仍由原 executor settle。
- **共用管線是選配**：自訂 executor 只需實作 `describe` 與 `execute`；內建兩個都重用 `ToolExecutionPipeline` 與 `executeToolBatch`，並可透過 `ToolExecutionSource.get/reject` 微調查找與「政策之前的拒絕」。

### 4.1 Native vs PTC

| 面向 | Native | PTC（Programmatic Tool Calling） |
|---|---|---|
| 模型看到 | 每個可見工具的 schema，無額外段落 | 只有 `run_code` schema + `tools:ptc-only` 規則 + `tools:sdk` 產生的 `.d.ts`／Python 宣告 |
| 模型直接呼叫其他工具名 | 正常 | executor 的 `reject` 在政策前回 `UNKNOWN_TOOL`（宣告面＝可呼叫面） |
| 根層排程 | parallel／exclusive 混合 | `run_code` 沒有宣告 `isConcurrencySafe`，一律 exclusive |
| 中間結果 | 每個 `tool/result` 都回到 context | 只有程式 `return`／`console.log` 的內容回到 context；成功的圖片 sub-result 例外 |
| 巢狀並行 | — | `maxParallelSubCalls`（預設 10），同一套 classifier |
| 依賴 | 只需 `ctx.tools` | `ctx.ptcRuntime`、`ctx.systemPrompt`；缺 runtime 時啟動失敗 |

每個 agent 只能選一種形式；原本的 `both` 混合模式已刪除，理由是它重複宣告同一份能力、多出第三種 admission 情況，卻沒有新的執行能力（`.agents/notes/implemented/simplification/2026-10-05-native-or-ptc-presentation.md`）。

### 4.2 PTC 的運作

`run_code` 是 executor 持有的保留 transport：以一般 `ToolDefinition` 形式走完整管線（所以 permission plugin 可以在執行前檢查程式文字），但不在可過濾的能力層內，restriction 無法誤刪唯一入口（`.agents/notes/implemented/feature/2026-06-15-ptc.md`）。

```mermaid
sequenceDiagram
  participant M as 模型
  participant P as Pipeline
  participant R as run_code.execute
  participant RT as ctx.ptcRuntime
  M->>P: run_code({code, description})
  P->>R: pre-execute / guards / tools/execute 之後進入本體
  R->>RT: run(resolve({program, bindings: [tools], cwd, timeoutMs, sandboxPolicy, signal}))
  RT->>R: tools.bash(args)（binding 呼叫）
  R->>P: sub-call：callId = <parent>:ptc:<n>, parent = 外層 token
  Note over R,P: append tool/ptc-dispatch-start → prepare → dispatch → complete → append tool/ptc-dispatch
  P-->>R: 成功 → canonical value；失敗 → ToolCallError
  RT-->>R: {value, logs, error?}
  R->>R: 中止並排空未完成 sub-call 後才 settle
  R-->>P: {logs, result} → render → tool/result
```

設計重點：

- **Runtime seam 不認識工具**：`PtcRunRequest` 只有程式、具名 async bindings、cwd、`timeoutMs`、`sandboxPolicy`、`signal`；`resolve()` 驗證並補預設、`run()` 只執行完整輸入。失敗是結果欄位而不是 reject，種類彼此正交：`exception`、`timeout`、`abort`、`worker-exit`、`invalid-output`、`output-limit`、`protocol`、`sandbox-unavailable`（`docs/subsystems/ptc-runtime.md`）。
- **Sub-call 走完整管線**：每個 binding 呼叫各自有不可變的 execution 身分，帶 `parent` token；政策、guard、approval 對它們同樣生效。
- **Context 經由父呼叫延後**：在 `run_code` 尚未結束時注入會破壞 call/result 相鄰性，所以 sub-call 的 `additionalContexts` 透過 `exec.deferContext()` 收集，等外層結果與同批其他結果都落盤後才附加；成功且含圖片的 sub-result 以 `source.kind: 'ptc-mode'` 轉成延後 context。外層 post-execute 若 block，丟棄工具延後的 context。
- **觀測**：每個 sub-call 寫入 log-only 的 `tool/ptc-dispatch-start` 與 `tool/ptc-dispatch`，不進模型歷史；`tools/ptc-dispatch-log` waterfall 只能改寫**落盤副本**的 content（spill policy 用它截短），程式拿到的值與模型看到的外層結果不受影響。
- **授權**：`sandbox_permissions` 放寬需附 `justification` 並在程式啟動前經 approval；grant 只涵蓋這一次執行。Session 的 `sandbox/mode` 變更會立即取消受影響的呼叫，後續呼叫等前一個清理完才解析新政策（`packages/core/tool-executor-ptc/src/ptc-calls.ts`）。失敗的程式**絕不自動重跑**，因為前面的副作用可能已經提交。
- **型別化回傳**：SDK 從 `parameters` 與 `output.schema` 產生 `ToolArgsMap`／`ToolOutputMap`，程式拿到的是政策之後的 canonical value；失敗只暴露 `ToolCallError` 的 `name`、`toolName`、`message`，不暴露內部錯誤碼。
- **成本**：SDK 宣告可能和 native schema 一樣大，文件明言不承諾必然省 token，只靠前綴穩定吃 provider cache。

---

## 5. 排程：barrier、bounded rolling pool、model-order 結果

`executeToolBatch`（`packages/core/tools/src/batch.ts`）在完整 assistant message 結束後才開始（不在串流中途啟動，以免改變 assistant 訊息的權威性與 replay）。

```
model order: [read(A)∥, read(B)∥, write(A)⊥, read(C)∥]
groups:      [read(A), read(B)] → [write(A)] → [read(C)]
             ↑ rolling pool ≤ maxParallelToolCalls   ↑ exclusive = 只有一個的 pool + barrier
```

- **分類**：`executionMode(exec)` 只有 `isConcurrencySafe(args) === true` 才是 `parallel`；未知工具、未宣告、參數無效、classifier throw 一律 `exclusive`（fail-closed）。classifier 是**一元、純、同步**的，只看本次參數，不做資源比對。
- **延遲重新分類**：每個 barrier 之後、每次補位之前都重新分類，registry 的變動因此只影響尚未開始的呼叫。
- **只有 dispatch 與本體會重疊**：`tools/pre-execute`（含 approval、guard）與 `tools/post-execute` 一律依 model 順序逐一執行，因為 middleware 可能維護有順序的狀態；`tools/execute` wrapper 因此必須可重入。
- **落盤順序**：每個呼叫在 **開始時**（pre-execute 之前）append `tool/call`；commit 游標只在下一個 model-order slot 就緒時才 append `tool/result` 並收集 `additionalContexts`。即時 UI 可以同時顯示多個 pending，歷史永遠是 model order。
- **上限**：`maxParallelToolCalls` 是 agent-loop 設定（預設 10，`1` = 序列），每批讀一次；PTC 的 sub-call 另有 `maxParallelSubCalls`。
- **中止**：停止補位 → 等已開始的呼叫 settle 並依序 commit → 對未開始的呼叫補上 `ABORTED_BEFORE_DISPATCH` 的合成 call/result 對。
- **排程器內部失敗**：停止派發、等所有已開始的 dispatch settle 後，以 `ToolBatchExecutionError`（附已 commit 的部分結果）reject；step 的 `ToolCallRecovery` 對缺結果的 call 補上 `TOOL_OUTCOME_UNKNOWN`（已開始）或 `TOOL_NOT_STARTED`（`packages/core/session/src/repair.ts`）。刻意不把排程器錯誤轉成普通 `ABORTED`，因為 loop 無法得知本體是否已被呼叫。

PTC 的巢狀排程器（`packages/core/tool-executor-ptc/src/ptc.ts`）重用同一套規則：所有有序階段（start 事件、prepare、complete、context 延後、settle 事件）都在**單一 driver lane** 內執行，只有 around-dispatch／本體並行；exclusive 的 barrier 一直持有到它的 post-execute commit 完成。另外對尚未寫完的 dispatch log 做 backpressure，避免慢速儲存讓記憶體無上限成長。

---

## 6. 呼叫管線：prepare → dispatch → complete

`ToolExecutionPipeline` 把一次呼叫切成三個階段，讓排程器能「有序地 prepare／complete、並行地 dispatch」（`packages/core/tools/src/pipeline.ts`）。

| 階段 | 內容 | 可能的提早結果 |
|---|---|---|
| `prepare` | 建立 token、snapshot 並 freeze 參數、snapshot `projectContent`／`finalizeContent`；`tools/pre-execute` waterfall → `ask` 則呼叫 `ctx.approval` → `checkGuards()` | `final-result`（參數非 lossless JSON、executor reject、管線例外）、`post-result`（deny、cancel、approval 失敗、已取消） |
| `dispatch` | `tools/execute` waterfall 包住 `dispatchToolBody`：融合呼叫端 signal、查 executable、呼叫 `execute`、驗證並 render | 本體或未知工具的錯誤正規化為 `post-result`；wrapper 自身例外為 `final-result` |
| `complete` | `projectContent` → `tools/post-execute` → 取消覆寫 → `finalizeContent` → 物化並 freeze → `tools/result` | 任何失敗都轉成 `isError`，仍會經過 `finalizeContent` |

```mermaid
flowchart TD
  call["tool/call（開始時落盤）"] --> pre["tools/pre-execute<br/>allow / deny / cancel / ask"]
  pre -->|ask| ap["ctx.approval.request<br/>只有 allowed-once 放行"]
  pre -->|allow| gd["guards（單調，只能拒絕）"]
  ap -->|allowed-once| gd
  ap -->|rejected / cancelled / unavailable| den["deny 結果（本體不執行）"]
  pre -->|deny| den
  gd -->|reason| den
  gd -->|undefined| ex["tools/execute（around：timeout、metrics）"]
  ex --> body["execute(args, exec) → value → render"]
  body --> pc["projectContent"]
  den --> pc
  pc --> post["tools/post-execute<br/>accept / replace content|value / block / 附 context"]
  post --> fin["finalizeContent（必經）"]
  fin --> res["tools/result（凍結、只觀察）"]
  res --> tr["tool/result（依 model order 落盤）"]
```

### 6.1 Decision 型別

| Waterfall | 回傳 | 語意 |
|---|---|---|
| `tools/pre-execute` | `PreToolDecision` | `allow`、`deny{reason, info?}`、`cancel`、`ask{reason?, displayReason?}`；**不能改寫參數** |
| `tools/execute` | `ToolExecutionResult` | around-dispatch；只能替換 `exec.signal`，不能移除 |
| `tools/post-execute` | `PostToolDecision` | `accept`（可擇一替換 `content` 或 `value`）、`block{feedback}`；兩者都可附 `additionalContexts` |
| `tools/result` | （emit） | 觀察凍結後的最終結果，listener 失敗被吸收 |
| `tools/ptc-dispatch-log` | `ContentBlock[]` | 只改 sub-call 落盤副本 |

這四個事件都是 scope-filtered：agent scope 的 listener 只收到該 agent 的呼叫。

### 6.2 為什麼 pre-execute 不能改寫參數

參數在 pre-execute 之前已經被三方讀過：`assistant/message`（模型歷史）、`tool/call`（稽核）、UI（`presentCall` 與卡片）。只改執行用的參數，會讓「畫面上顯示的指令」與「實際執行的指令」不同。所以 registry 把參數 deep-freeze、身分欄位設為唯讀，連測試 shim 都不提供；Claude Code hook 的 `updatedInput` 目前只記 warning、不宣稱已套用。正式設計留在提案階段：改寫必須在建立 `ToolExecution` 身分**之前**、對三個讀者原子地生效（`.agents/notes/proposed/feature/2026-06-30-pre-tool-input-rewrite.md`）。

### 6.3 Guard 與 approval

- **Guard**（`ctx.tools.guard(fn)`）是同步、scope-aware 的最終檢查，回傳型別刻意**沒有 allow**：`undefined` 表示維持原判、回傳字串表示拒絕，所以 listener 的順序無法把拒絕翻成允許。實例：subagent 在 structured output 已記錄後拒絕再執行任何工具（`packages/subagent/subagent/src/structured.ts`）、liveshare 的 fork enforcement。
- **Approval** 的結果是封閉集合 `allowed-once | rejected | cancelled | unavailable`，只有 `allowed-once` 放行且只放行這一次；沒有 approval service、沒有 answerer、沒有 agent、answerer throw 或回傳非法值，全部 fail closed（`docs/subsystems/approval.md`）。`ctx.approval.request()` 必須在開啟的 turn 內呼叫，因為 `approval/asked`／`approval/decided` 稽核對必須落在 durable commit 邊界內；session 政策 `never` 在 waterfall 之前就判定 `rejected`，後註冊的 answerer 也繞不過。Answerer 是 `approval/request` 的 listener（例如 ACP bridge 轉成 `session/request_permission`）。
- 順序是 **pre-execute → ask 解決 → guards**：需要固定順序、不可被重排的 owner 政策寫成 guard，可擴充的 allow/deny/ask 放在 waterfall。

### 6.4 取消與錯誤正規化

- `ToolExecutionInput.signal` 是**必填**的呼叫端 signal；registry 不提供預設 controller（`.agents/notes/implemented/architecture/2026-07-19-cooperative-tool-cancellation.md`）。
- Signal 的可變性跟著階段走：只有 `tools/execute` 拿到可替換 signal 的 `ToolDispatchExecution`，其他階段都是唯讀 view；呼叫本體前 registry 會把 wrapper 的 signal 與原呼叫端 signal **重新融合**，wrapper 無法切斷呼叫端取消。
- 取消碼記錄「本體是否已被呼叫」：`ABORTED_BEFORE_DISPATCH`（沒有副作用）vs `ABORTED`（可能有副作用）；deny、wrapper 失敗、工具失敗、`TOOL_TIMEOUT` 都比泛用取消更具體而優先。
- **不 race、不放棄**：已開始的本體一定 await 到 settle（quiescence），不合作的工具會讓呼叫一直 pending——這是刻意選擇，否則會回報完成但副作用仍在跑。
- 未知工具（`ToolNotFoundError` → `UNKNOWN_TOOL`）與 throw 的工具都變成結構化錯誤結果，**不會結束 turn**。模型看到的固定是 `Error: <message>`；`ToolErrorInfo{name, code, reason?}` 進 durable 事件但不進模型內容。
- 物化失敗（content、error、context、meta 非 lossless JSON）也轉成 `isError`，再交給 `finalizeContent`，確保 `tools/result` 看到的必然能安全寫入 `tool/result`。

### 6.5 `additionalContexts`、`concludeTurn` 與工具自有事件

- **`additionalContexts`**：post-execute 或 `exec.deferContext()` 附加的 `UserMessage`，依 model order 收集；loop 把它們排到 inbox 的 next-step 佇列，下一個 step 以 `user/message` 出現在**所有**本批 tool result 之後（`packages/core/agent-loop/src/agent.ts`）。各自保留來源 metadata，例如 repeat-tool-reminder 的提醒。
- **`concludeTurn()`**：只能附在成功結果上（型別上 failure 不可能帶），批次 commit 後 loop 結束這個 turn；PTC 外層只轉送權威的巢狀成功結果。
- **工具自有 session 事件**：工具可以用 `exec.agent.session` 寫自己的事件，例如 `todo/write`、`fs/observed`、`hook/invoked`／`hook/result`、`tool/ptc-dispatch`（`docs/tool-execution-pipeline.md`）。`tool-fs` 的寫入另外經 `fs/write-intent`／`fs/edit-intent` capability 事件，read-before-edit 政策掛在那裡而不在通用管線。

---

## 7. 橫切政策：以 plugin 實作

| 關注點 | 掛點 | 做法 |
|---|---|---|
| Timeout | `tools/execute` | 讀 `ctx.tools.get(name, agent)?.timeoutMs`；用 `deadline()` 產生融合 signal、在 `finally` 換回原 signal；只在**自己的**計時器觸發時把結果換成 `TOOL_TIMEOUT`，外層 deadline 視為一般取消 |
| Retry | `tools/execute`（文件指名的用途） | 事件註解列為 timeout/retry/metrics 的位置；repo 內未見第一方 tool retry wrapper（未確認） |
| Wrapper 組合 | 註冊順序 | timeout 註冊在外 = 涵蓋整個 retry；註冊在內 = 每次嘗試各自計時 |
| 落盤先於副作用 | `tools/execute` | `session-checkpoint-policy` 在根層 dispatch 前 `ctx.sessions.flush()` |
| 大輸出 spill | `tools/post-execute`（prepend 後先 `next()`）＋ `tools/ptc-dispatch-log` | 超過 `maxInlineTokens` 時保留頭尾、存全文、附 locator |
| 重複呼叫 | `tools/post-execute` | 計數完全相同的呼叫（含被拒的），在 3／5／8 次附提醒；只建議、不阻擋 |
| 外部 hook 橋接 | `tools/pre-execute`／`post-execute` | `hooks-claude-code`、`hooks-codex` |

Timeout 的設計立場是「工具宣告自己的預算，政策 plugin 負責執行，capability 負責真正終止」（`packages/guard/timeout-policy/README.md`、`.agents/notes/implemented/architecture/2026-07-07-tool-call-timeout-policy.md`）：沒宣告 `timeoutMs` 的工具（`bash`、`read`、`write`、`edit`）沒有 deadline，也沒有全域預設；deadline 只是通知，不合作的工具不會被硬殺。

### 7.1 Spill：大輸出外存

拆成三個 package（`docs/subsystems/spill.md`、`.agents/notes/implemented/architecture/2026-07-08-tool-output-spill-files.md`）：

- **Seam `ctx.spillStore`**：唯一操作 `saveText({owner, source, suggestedName, content}) → {locator, bytes, retrievalHint}`。`locator` 是 branded、不透明的 model-facing handle；消費者搭配 `retrievalHint` 呈現，不假設一定能用 `read`。儲存失敗必須 reject，由呼叫者決定如何降級。
- **Local backend**：`<root>/session-<sha256 前綴>/<random>-<safeName>`，root 權限 0700，以 `open(path, 'wx', 0o600)` 排他寫入，防止預先放置的 symlink 改寫路徑。
- **Policy**：文字與圖片共用一個估算 token 預算；超量時保留有序頭尾、圖片整張保留或整張省略，附 `Omitted N bytes ... stored at <locator>` 提示。**Best-effort**：沒有 backend、儲存失敗、缺圖片計價時保留原結果，不把成功的呼叫變成錯誤。`read` 的結果略過，避免 read→spill→read 迴圈。
- **分工**：取得上限（provider 的 byte cap）是 canonical value 的真實限制，屬於工具；純格式的分頁上限屬於 `render`（例如 `glob`／`grep` 的 value 保留全部、native 投影只留第一頁並自行 spill）；通用的 context 預算屬於 policy。

---

## 8. Tool presentation

- **Render-intent union**：`presentCall(args)` 回傳 `ToolCallView`（`generic`／`terminal`／`diff`），`presentResult(args, result)` 回傳 `ToolResultView`（另有 `read`、`search`、`web`）。詞彙在 `dsh-tools` 內、與任何 client 協定無關（`packages/core/tools/src/presentation.ts`）。
- **純函式**：live 與 replay 都會呼叫，只能依賴 `args` 與 durable 結果；不得做 I/O、讀 session 狀態、用時鐘或亂數。`defineTool` 對舊的或格式錯的參數回傳 `undefined`（generic fallback），顯示永遠不能讓 replay crash。
- **`presentationMeta`**：從同一個 canonical value 投影出可 replay 的 JSON，存進 `tool/result.meta`（例如 `write`／`edit` 套用後的 hunks），讓卡片不必保存 canonical value 也能重現。巢狀 PTC 呼叫也會投影，結果存進 `tool/ptc-dispatch`（`packages/core/tools/src/pipeline.ts` 的 `createSuccessResult` 不分巢狀與否；`docs/cookbook/adding-a-tool.md` 仍寫「巢狀呼叫跳過」，與程式碼不符）。
- **Web Client 不用 Host presenter**：Session 的 `page`／`follow` 只傳原始 `tool/call`／`tool/result` 事件，client 以 `tool.call.toolview` keyed slot 依工具名選 renderer，自己從參數、content、error、meta 推導卡片（`.agents/notes/implemented/architecture/2026-08-23-client-derived-tool-presentation.md`）。理由：避免 history 讀取耦合 registry 與 preset scope、避免同一事件有兩種詮釋、避免 `tool/result` 反查 `tool/call` 的二次掃描。`presentCall`／`presentResult` 保留給 Host 端的其他消費者。
- **三階段 UI**：client 以 callId 把一個工具節點分成 `preparing`（串流中已知名稱與 id）→ `start`（`tool/call`）→ `result`（`tool/result`）；preparing 只是 live 呈現，不落盤、不代表已執行（`.agents/notes/implemented/architecture/2026-09-22-tool-call-three-phases.md`）。

---

## 9. Tool catalog 概況

`docs/tool-catalog.md` 是**產生的**文件：`scripts/gen-tool-catalog.ts` 以預設設定實際啟動每個 tool plugin、讀 `ctx.tools.schemas()`，因為 schema 無法靜態得知（執行期 enum、設定決定的名稱、MCP raw schema）。完整性檢查掃描 `packages/*/tool-*`，漏列的 package 會讓 doc-sync 失敗。目前的 Tool Package Map 約 35 個 package，涵蓋 shell（`bash`／`pwsh` 與 persistent 版本）、檔案（`read`／`write`／`edit`／`read_image`、`glob`／`grep`、`str_replace_editor`）、web、lsp、terminal、jobs、subagent、workflow、goal、schedule、todo、ask-user、plan mode、plugin manager、MCP resources、`run_code` 等；每列記錄需要的 `ctx.*` 與會寫入的事件。

---

## 10. 關鍵不變量一覽

1. 模型宣告只來自 allowlist 投影；`execute`、`output`、`timeoutMs`、`isConcurrencySafe`、presenter 永不上線。
2. 一個 step 的宣告、section 與所有（含巢狀）呼叫共用同一個 `ResolvedToolSet`；admission 以物件身分比對，替換後的未開始呼叫為 `UNKNOWN_TOOL`。
3. 每個 tool-call 都有恰好一個 `tool/result`，依 model order 落盤；被拒、取消、未派發、排程器失敗都有對應結果。
4. 執行身分（callId、name、arguments、agent、token、parent、signal）在進入政策前 freeze，任何階段都不可改；只有 around wrapper 可暫時替換 signal 且一定與呼叫端 signal 融合。
5. 拒絕單調：guard 沒有 allow；approval 只有 `allowed-once` 放行；缺服務即拒。
6. 已開始的本體一定等到 quiescence；取消碼區分是否已派發。
7. `finalizeContent` 對每個結果恰好執行一次；`tools/result` 看到的必可 lossless 落盤。
8. Canonical value 不落盤；content 替換不等於隱藏 value。
9. Context 只在整批結果落盤之後注入，維持 call/result 相鄰。

---

## 11. 擴充點總表

| 想做的事 | 擴充點 |
|---|---|
| 新增工具 | `ctx.tools.register(defineTool(...), { when? })` |
| 依 agent 收斂可見工具 | `ctx.tools.restrict({ allow, deny })`（在 agent／preset scope） |
| 換呼叫形式 | 實作 `ToolExecutor` 並 `setExecutor()` |
| 換程式執行環境 | 實作 `PtcRuntime`（`ctx.ptcRuntime`） |
| allow／deny／ask 政策 | `tools/pre-execute` |
| 不可被推翻的最終拒絕 | `ctx.tools.guard()` |
| 人機審批通道 | `approval/request` answerer |
| timeout、retry、metrics、落盤前置 | `tools/execute` |
| 改寫結果、block、附 context | `tools/post-execute` |
| 工具自有內容上限 | `finalizeContent`；執行時準備內容用 `projectContent` |
| 只觀察最終結果 | `tools/result` |
| 改 PTC sub-call 落盤副本 | `tools/ptc-dispatch-log` |
| 換外存後端 | 實作 `SpillStore`（`ctx.spillStore`） |
| UI 卡片 | Host：`presentCall`／`presentResult`；Web：`tool.call.toolview` keyed slot + `presentationMeta` |

---

## 對照本框架

- **管線形狀相近、拒絕語意更細**：dsh 的 `tools/pre-execute` → guards → `tools/execute` → `tools/post-execute` 對應本框架的「驗證 → ToolGate → WrapTool → Tool」（design.md 第 8 章）。差異在 dsh 把「可擴充的判斷」（waterfall）與「單調的最終拒絕」（沒有 allow 的 guard）分成兩種掛點；本框架的 Gate 依註冊順序執行、靠「安全類先註冊」的組合紀律達到同樣效果，不需要第二種 API。
- **參數改寫：刻意相反**：本框架的 `Verdict.Args` 允許 Gate 改寫參數並重新驗證；dsh 以「歷史、稽核、UI 必須一致」為由完全禁止，提案要求在建立身分之前原子地更新三方。本框架改寫發生在 `ToolStarted` 寫入之前，順序上接近 dsh 提案的方向，但 assistant 訊息中的原始參數與執行參數仍會不同，值得在 design.md 明確寫出這個取捨。
- **Value 與 content 分離：方向一致**：dsh 的 canonical `value`（不落盤）＋ `render` 出的 `content`（落盤）＋ `presentationMeta`（落盤給 UI），幾乎一一對應本框架 `Result.Data`／`Content`／`Detail`。dsh 多了強制的輸出 schema 驗證與「value 為唯一權威、content 是它的投影」的規則，可作為 `agent/tool` 型別化工具的借鏡；本框架讓工具直接填 `Content`，彈性較大但沒有一致性保證。
- **並行規則：dsh 更積極**：dsh 以 per-call 的 `isConcurrencySafe(args)` 分組成 barrier + rolling pool，混合批次也能部分並行；本框架是「整批全部可並行才並行」，並以 `ReadOnly`／`Parallel` 的靜態標示判斷。兩者都讓 Gate／pre-execute 依原始順序執行、結果依 model order 寫入。dsh 的參數敏感分類器（同一個工具讀寫分流）在不增加 Kernel 狀態的前提下可考慮引入。
- **Admission 與 Loadout**：dsh 每個 step 以 `resolve()` 快照工具集，替換即讓未開始呼叫失敗；本框架以 Path 上的 `Loadout`（含 `Disabled` 保留宣告）決定 `Loadout.IsCallable`，狀態可由 Path 重建、跟著分支走。dsh 的條件工具（依模型選擇開關）在本框架需由 Extension 以 `SetTools` Command 表達，而且會寫入 Path——這符合「狀態 = fold(Path)」，不建議引入不落盤的 per-step 條件。
- **取消與結果不明**：dsh 以 `ABORTED_BEFORE_DISPATCH`／`ABORTED`、`TOOL_NOT_STARTED`／`TOOL_OUTCOME_UNKNOWN` 區分副作用可能性，也不放棄已開始的本體；本框架以 `ToolStarted` 先寫入、`Replay` 與 `AmbiguousResult` 達到同樣目的，而且能在 crash 後由 Path 判定。dsh 沒有本框架的 `Suspend`／`Resume`：approval 是 turn 內同步等待的 `ctx.approval.request()`，process 重啟後不能接續等待中的審批。
- **PTC vs codemode**：兩者都是「模型寫程式、只有輸出回到 context、巢狀呼叫走完整管線」。dsh 把它做成 executor（每個 agent 二選一、只宣告 `run_code`）並以 OS sandbox 的 Node process 執行；本框架的 `extension/codemode` 是一個普通工具（goja、無 I/O），可與 `Exposure: Deferred` 並存。dsh 的「sub-call 的 context 延後到外層結果之後」與「sub-call 落盤副本可另行改寫」兩點值得參考；把整個 agent 鎖成單一形式則不必採用。
- **大輸出與逾時都是政策 plugin**：dsh 的 spill（seam + backend + policy，best-effort、略過 `read`）對應本框架的 `extension/toolresult`；dsh 的 timeout plugin 只對宣告 `timeoutMs` 的工具生效，本框架的 `extension/limit` 則以 `ToolTimeout` 統一套用，並把非唯讀工具逾時記為結果不明。dsh 把 spill locator 設計成不透明 handle 加 `retrievalHint`，讓遠端儲存也能使用，值得借鑑。
