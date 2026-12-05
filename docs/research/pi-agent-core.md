# Pi：pi-agent-core 的 Agent 與 agent loop

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

`@earendil-works/pi-agent-core`（`packages/agent`）是 Pi 的 agent runtime 核心：一個「模型 ⇄ 工具」迴圈，加上一個持有狀態的 `Agent` 外殼。它刻意很小：1.0.0 把實驗性的 harness（session、儲存、durable runtime、compaction、skills、system prompt helper…）整批移出（`packages/agent/CHANGELOG.md`），現在只剩 `Agent`、agent loop、proxy stream 與型別，共約 2,500 行（`src/agent-loop.ts`、`src/agent.ts`、`src/types.ts`、`src/proxy.ts`、`src/stream-fn.ts`）。

主要來源：`packages/agent/README.md`、`packages/agent/src/*`、`packages/agent/examples/mcp-codemode/`、`packages/coding-agent/docs/message-types.md`，並以 `packages/coding-agent/src/core/agent-session.ts`、`packages/ai/src/api/transform-messages.ts` 核對上下游如何使用。

---

## 1. 分層：低階 loop 與高階 Agent

```
┌───────────────────────────────────────────────────────────────┐
│ pi-coding-agent  AgentSession：session 檔、compaction、Extension、  │
│                  TUI / RPC；透過 Agent 的 hook 欄位「疊」上去       │
├───────────────────────────────────────────────────────────────┤
│ pi-agent-core    Agent（狀態、佇列、abort、訂閱、生命週期）          │
│                  ───────────────────────────────────────────  │
│                  agentLoop / runLoop（純流程，無持久狀態）           │
├───────────────────────────────────────────────────────────────┤
│ pi-ai            Message、TranscriptContext、streamSimple、         │
│                  validateToolArguments、transcript replay helpers   │
└───────────────────────────────────────────────────────────────┘
```

| 層 | 擁有 | 不擁有 |
|---|---|---|
| 低階 loop（`agent-loop.ts`） | 一次 run 的流程：turn 排程、呼叫模型、工具執行、事件順序 | 跨 run 的狀態、佇列、abort controller、persist |
| `Agent`（`agent.ts`） | transcript、tools、model、thinking level、steering / follow-up 佇列、`AbortController`、listener 集合、「同時只有一個 run」 | provider 目錄、session 檔、compaction 策略 |
| `AgentSession`（coding-agent） | session tree、compaction、Extension 事件、prompt 組裝 | loop 本身 |

幾個值得注意的切法：

- **loop 不認識 provider**：模型呼叫是注入的 `StreamFn`（`types.ts`），`Models.streamSimple` 剛好符合其形狀。沒傳時用 `setDefaultStreamFn()` 安裝的預設值（`stream-fn.ts`），讓「有預設 runtime 的宿主」能補上，而 agent-core 不必依賴 provider 目錄。這是 module-level 可變狀態，屬於少數的全域點。
- **loop 是函式、Agent 是物件**：`runAgentLoop(prompts, context, config, emit, signal, streamFn)` 不持有任何東西；所有可變的東西（佇列、狀態）都經由 `config` 的 callback 由 `Agent` 提供。所以同一個 loop 可以被 `Agent`、測試或其他宿主（例如 `pi-durable`）重用。
- **兩種事件出口**：`agentLoop()` / `agentLoopContinue()` 回傳 `EventStream`（`push` 不等消費者，README 稱為 *observational*）；`runAgentLoop()` / `runAgentLoopContinue()` 接受 `emit` sink，每個事件都 `await`。`Agent` 用後者，因此 listener 能當 barrier（第 6 節）。

---

## 2. AgentMessage：自訂訊息與 LLM 邊界

**問題**：應用程式的 transcript 裡不只有 LLM 看得懂的 `user` / `assistant` / `toolResult`。例如 coding-agent 有使用者用 `!` 直接跑的 shell 指令、Extension 注入的訊息、分支摘要、壓縮摘要；有的要送給模型、有的只給 UI。

**解法**：transcript 的元素型別是 `AgentMessage`，不是 pi-ai 的 `Message`：

```ts
export interface CustomAgentMessages {}          // 空的，供 declaration merging
export type AgentMessage = Message | CustomAgentMessages[keyof CustomAgentMessages];
```

應用程式以 `declare module "@earendil-works/pi-agent-core" { interface CustomAgentMessages { ... } }` 加入新 role，型別系統就會在所有接受 `AgentMessage` 的地方（state、事件、`convertToLlm`）認得它們。coding-agent 加了四種（`packages/coding-agent/src/core/messages.ts`、`docs/message-types.md`）：

| role | 用途 | 送給模型時 |
|---|---|---|
| `bashExecution` | 使用者直接執行的 shell 指令 | 轉成 user 文字；`excludeFromContext`（`!!`）則丟棄 |
| `custom` | Extension 的 `sendMessage()` | 轉成 user；`details` 不送、`display` 只管 UI |
| `branchSummary` | 回到分支點時的摘要 | 包成 `<summary>` 的 user 文字 |
| `compactionSummary` | 壓縮摘要 | 同上 |

轉換只發生在**呼叫模型的那一刻**（`streamAssistantResponse`）：

```
AgentMessage[] ─transformContext?─▶ AgentMessage[] ─convertToLlm─▶ Message[] ─normalizeContext─▶ StreamFn
   (loop 內部一律保留原型別)      (可選，AgentMessage 層級)    (必填；Agent 有預設)
```

設計重點：

- **轉換是純投影，不回寫**：loop 內部 `context.messages`、事件、`newMessages` 全是 `AgentMessage`；`convertToLlm` 的輸出只活在那一次請求中。自訂訊息因此能原樣持久化與重播。
- **`Agent` 的預設 `convertToLlm`** 只保留四個標準 role，自訂 role 一律濾掉（`defaultConvertToLlm`），所以「忘了處理」的結果是模型看不到，而不是 provider 報錯。coding-agent 的版本用 `never` 做窮舉檢查，新增 role 而沒處理會編譯失敗。
- **System message 也是 transcript 的一部分**：`SystemMessage` 帶 `sections`、`toolsAdded`、`toolsRemoved`，依序重播得到目前的 prompt 與工具宣告（`message-types.md`）。因此 `AgentState.systemPrompt` 是唯讀的衍生值（`getCurrentSystemPrompt(messages)`），要改 prompt 就附加一則 system message。
- 下游要容忍未知 role：`message-types.md` 明說接受來自「被擴充過的宿主」的訊息時，consumer 應該容忍不認得的 custom role。

---

## 3. Loop 主流程

`agentLoop(prompts, …)` 先把 prompts 當作新訊息發出（`message_start`/`message_end`），再進 `runLoop`；`agentLoopContinue(context, …)` 不加訊息，直接從現有 context 繼續，前提是最後一則不是 `assistant`（否則直接 throw）。兩者共用 `runLoop`：

```mermaid
flowchart TD
  S[agent_start / turn_start<br/>poll steering] --> IN
  subgraph inner[內層：有工具結果或 pending 訊息就繼續]
    IN[prepareNextTurn（非第一個 turn）<br/>必要時再 poll steering → turn_start] --> PM[發出 pending 訊息<br/>declareToolChanges 補 system 差異]
    PM --> PR[prepareRequest]
    PR --> ST[streamAssistantResponse]
    ST -- stopReason error/aborted --> HX[finishTurn → turn_end → agent_end（硬結束）]
    ST --> TC{有 toolCall?}
    TC -- stopReason=length --> FL[全部以錯誤結果回填，不執行]
    TC -- 是 --> EX[executeToolCalls]
    TC -- 否 --> FT
    FL --> FT
    EX --> FT[finishTurn → turn_end]
    FT -- end --> AE[agent_end]
    FT --> PS[poll steering]
  end
  PS -- 有工具結果（非全 terminate）或 steering --> IN
  PS -- 否 --> FU{poll follow-up}
  FU -- 有 --> IN
  FU -- 無 --> EC{finishTurn 要求 continue?}
  EC -- 是 --> IN
  EC -- 否 --> AE
```

一個 turn = 一次 provider 回覆 + 它的所有工具結果。README 把單一 turn 的生命週期寫成：*selected input events → prepareRequest → provider response → tool results → finishTurn → turn_end → continuation scheduling 或 agent_end*。

### 3.1 呼叫模型（`streamAssistantResponse`）

1. `transformContext(messages, signal)` → `convertToLlm` → `normalizeContext`。
2. `getApiKey(provider)` 每次請求重新解析：OAuth token 可能在長時間的工具執行中過期。
3. 呼叫 `StreamFn`，合併 `identity`（1.4.0 新增的 attribution）。
4. 收到 `start` 時把 partial assistant message **直接放進 loop 的 `context.messages`**，之後每個 delta 原地替換最後一則並發 `message_update`；`done`/`error` 時換成 final message 並發 `message_end`。final message 會被補上 `thinkingLevel`（記錄**要求的**等級，不論哪個 stream function 回應）。

`StreamFn` 的合約是**不得 throw**：請求、模型、runtime 的失敗都必須編碼在串流裡，以 `stopReason: "error" | "aborted"` 加 `errorMessage` 的 final message 結束（`types.ts`）。所以 loop 對模型錯誤只有一條路：記錄這則 assistant、`finishTurn`、`turn_end`、`agent_end`，不 poll 佇列。

### 3.2 工具宣告差異（`declareToolChanges`）

**問題**：`context.tools` 是 runtime **能執行**的工具；transcript 中的 system message 宣告的是模型**能呼叫**的工具。兩者可能不同步（例如應用程式在 run 之間改了 `agent.state.tools`）。

**解法**：每次要把 pending 訊息寫入 context 前，算出「transcript 重播出的工具」與「`context.tools`」的差異，寫成一則帶 `toolsAdded` / `toolsRemoved` 的 system message（若 pending 中已有 system message，就把它的工具欄位改寫為正確差異）。不變量是「重播 transcript 永遠得到 `context.tools`」，而且 prompt 前綴不變、prompt cache 不失效。

### 3.3 截斷的工具呼叫

`stopReason === "length"` 時，串流中的 tool call 參數是以 best-effort JSON salvage 解析的，可能**能通過驗證但內容不完整**。loop 不執行這批中的任何一個，全部回填錯誤結果，請模型重送（`failToolCallsFromTruncatedMessage`）。

---

## 4. AgentLoopConfig：擴充點一覽

`AgentLoopConfig extends SimpleStreamOptions`，所以模型參數（`reasoning`、`sessionId`、`transport`、`thinkingBudgets`…）與 hook 放在同一個物件。依呼叫時點排列（`types.ts`、`agent-loop.ts`）：

| Hook | 時點 | 能做什麼 | 合約 |
|---|---|---|---|
| `getSteeringMessages` | run 開始、每個 turn 結束後、`prepareNextTurn` 之後（若前一次沒拿到） | 回傳要插入的訊息 | 不得 throw；沒有就回 `[]` |
| `prepareNextTurn` | `turn_end` 之後、下一個 turn 開始前 | 換 context、model、thinking level；附加訊息（走正常事件） | — |
| `prepareRequest` | **每次**對話請求前，含第一次；pending 訊息已寫入 | 換 context、model、thinking level（本次與之後） | 不 poll 佇列 |
| `transformContext` | 每次請求，`convertToLlm` 之前 | 回傳**這次請求用**的 `AgentMessage[]`（剪裁、注入） | 不得 throw |
| `convertToLlm` | 每次請求 | `AgentMessage[]` → `Message[]` | 不得 throw；**必填** |
| `getApiKey` | 每次請求 | 動態金鑰 | 不得 throw；沒有回 `undefined` |
| `beforeToolCall` | 參數驗證後、執行前 | `{ block, reason, terminate }` | 要自己尊重 `signal` |
| `afterToolCall` | 執行後、`tool_execution_end` 前 | 逐欄位覆寫結果（不 deep merge） | 同上 |
| `finishTurn` | assistant 與所有工具結果都發出後、`turn_end` 前；error/aborted 也會呼叫 | `{action:"end"}` 或 `{action:"continue"}` | 無條件 `continue` 會無限迴圈 |
| `getFollowUpMessages` | loop 即將停下時 | 回傳後續訊息 | 不得 throw |

三個「改 context」的 hook 容易混淆，差別在**是否持久**與**時點**：

| | 影響範圍 | coding-agent 拿它做什麼 |
|---|---|---|
| `transformContext` | 只影響這一次送出的內容，loop 的 context 不變 | 送出前隱藏被 `prepareLoadout` 藏起的工具宣告、套用強制 system prompt（`_installHiddenDeclarationsProjection`、`_installAgentForcedPromptProjection`） |
| `prepareRequest` | 取代 loop 的 runtime context，之後的請求延續 | 每次請求前以 session projection 重建「canonical」context、處理 virtual model 路由 |
| `prepareNextTurn` | 同上，另可附加訊息 | 回合間自動 compaction、重算 system prompt 與工具 loadout，附加差異 system message |

`finishTurn` 取代了舊的 `shouldStopAfterTurn`。`continue` 的語意是「**保證**還有一次 provider 請求」：若工具結果、steering、follow-up 本來就會觸發請求，就不再多發；否則多跑一次只帶現有 context 的 turn。coding-agent 用它把 Extension 的 `turn_end` 邊界決定接進 loop（`_installAgentBoundaryHooks`）。

**錯誤分界**：hook 與 `convertToLlm` 的合約都是「不得 throw」，因為 throw 會打斷低階 loop、事件序列不完整。`Agent` 為此兜底：`runWithLifecycle` 捕捉例外，合成一則 `stopReason: "error"`（或 `aborted`）的空 assistant，補發 `message_start/end`、`turn_end`、`agent_end`（`handleRunFailure`）。工具與工具 hook 則相反：throw 被 loop 吃下，轉成錯誤結果（第 5 節）。

---

## 5. AgentTool 與工具執行

### 5.1 定義

`AgentTool<TParameters, TDetails> extends Tool<TParameters>`（pi-ai 的宣告：`name`、`description`、TypeBox `parameters`），再加上 runtime 才需要的欄位：

| 欄位 | 意義 |
|---|---|
| `label` | UI 顯示名稱 |
| `execute(id, params, signal, onUpdate)` | 執行；`params` 型別由 `Static<TParameters>` 推導 |
| `prepareArguments` | 驗證前的相容性 shim（修補舊格式的原始參數） |
| `outputSchema` | 成功結果中 `structuredContent` 的 schema |
| `executionMode` | `"sequential"` / `"parallel"`，覆寫全域設定 |
| `replay` | `"never" \| "safe"`：「已有 durable intent、但結果不明」時能否重跑。agent-core 本身不讀它（`rg` 只在型別定義出現）；`pi-durable` 的 harness 有同名的 `replay`（`packages/durable/src/harness/types.ts`），兩者如何銜接（未確認） |

結果 `AgentToolResult` 把**給模型的**、**給 UI 的**、**給程式的**分開：`content`（文字/圖片，送模型）、`details`（任意結構，給 log 與 UI，寫進 transcript 但不送模型）、`structuredContent`（符合 `outputSchema`，給程式化呼叫者，不送模型）、`usage`（工具內部的模型用量，不計入主 context）、`isError`、`terminate`。宣告（pi-ai `Tool`）與執行（`AgentTool`）分層，執行策略不會進入模型看到的宣告。

### 5.2 單一呼叫的管線

```
tool_execution_start
  → 依名稱找工具        找不到 ─────────────────────┐
  → prepareArguments → validateToolArguments  失敗 ┤
  → beforeToolCall      block ──────────────────────┤  → 錯誤結果（immediate）
  → signal.aborted?     是 ─────────────────────────┘
  → execute(…, onUpdate)  throw → 錯誤結果；回 isError → 保留 details
  → afterToolCall       throw → 錯誤結果；否則逐欄位覆寫
tool_execution_end（含 durationMs，只量 execute 本身）
  → toolResult message（message_start / message_end）
```

**錯誤即資料**：每一條失敗路徑都產生一則 `isError: true` 的 `toolResult`，模型看得到、loop 不中斷。README 建議工具**直接 throw**，而不是把錯誤文字當成功內容回傳；需要保留 `details` / `structuredContent` 給 UI 時才回 `isError: true`（`types.ts` 的 `execute` 註解）。`onUpdate` 只在 `execute()` 期間有效，之後的呼叫被忽略，而且所有 `tool_execution_update` 都會在 `tool_execution_end` 之前送達。

### 5.3 平行與循序

| 模式 | 行為 |
|---|---|
| `parallel`（預設） | **preflight 依序**（每個 call 依序跑驗證與 `beforeToolCall`），通過的才並行 `execute`；`tool_execution_end` 依**完成順序**發出；`toolResult` 訊息與 `turn_end.toolResults` 依 assistant 的**原始順序** |
| `sequential` | 每個 call 完整跑完（準備、執行、收尾）才換下一個 |

批次中**只要有一個**工具標了 `executionMode: "sequential"`，整批循序。preflight 依序的理由：`beforeToolCall` 常是權限確認，不該同時跳出多個對話框；而 `Agent` 把 `message_end` 當 barrier，所以 `beforeToolCall` 看到的 state 已包含發出這個 call 的 assistant message（README）。

**提前結束**：`terminate: true` 可由 `execute`、被 block 的 `beforeToolCall` 或 `afterToolCall` 設定，但**整批每一個**結果都 terminate 才生效；混合的批次照常繼續。`terminate` 只是 runtime 提示，不寫進 `toolResult`。

### 5.4 巢狀呼叫：`runToolCall`

**問題**：codemode 這類工具會在執行中呼叫其他工具，若直接呼叫 `tool.execute()`，就繞過了 `beforeToolCall` 的權限檢查。

**解法**：`runToolCall(toolCall, { tools, assistantMessage, context, beforeToolCall, afterToolCall, signal, onUpdate })` 走與模型發出的呼叫完全相同的「準備 → 驗證 → before → 執行 → after」，但不發事件、不加訊息，且不會 reject。`examples/mcp-codemode/tools.ts` 的 `createNestedToolRunner(agent)` 就是把 `agent.beforeToolCall` / `afterToolCall` 傳進去。

---

## 6. 事件流

| 事件 | 何時 | 備註 |
|---|---|---|
| `agent_start` / `agent_end` | run 開始 / 最後一個事件 | `agent_end.messages` 是本次 run 新增的訊息 |
| `turn_start` / `turn_end` | 每個 turn | `turn_end` 帶 assistant 與該 turn 的 `toolResults` |
| `message_start` / `message_end` | 每一則訊息（system、user、assistant、toolResult、自訂） | 非 assistant 的 start/end 成對連發 |
| `message_update` | **只有 assistant** 串流中 | 帶 pi-ai 的 `assistantMessageEvent`（`text_delta` 等） |
| `tool_execution_start/update/end` | 工具生命週期 | `end` 帶 `isError`、`durationMs` |

`Agent` 以 `processEvents` 當 **reducer**：`message_start/update` 設 `streamingMessage`，`message_end` 才把訊息 push 進 `state.messages`，`tool_execution_start/end` 維護 `pendingToolCalls`（每次換新 `Set`，推測是為了讓參考比較能偵測變化），`turn_end` 記下 `errorMessage`。之後**依訂閱順序逐一 await** listener，並把該 run 的 `AbortSignal` 交給 listener。

由此得到兩個性質：

1. **listener 是 barrier**：loop 的 `emit` 會等 listener 完成才前進。coding-agent 能在 `message_end` 時把訊息寫入 session 檔，然後才開始工具 preflight。
2. **idle 的定義包含 `agent_end` 的 listener**：`agent_end` 只代表「不會再有 loop 事件」；`prompt()`、`waitForIdle()` 要等 `agent_end` 的 listener 也跑完、`finishRun()` 清掉 `isStreaming` 才 resolve。所以「run 結束時 flush 狀態」可以放在 `agent_end` listener 而不會和下一個 prompt 競爭。

注意 loop 有**兩份 transcript**：loop 內的 `currentContext.messages`（快照，可被 `prepareRequest` 整份換掉，串流中含 partial）與 `Agent._state.messages`（只由 `message_end` 累積）。兩者在正常情況下一致；coding-agent 另外會以 session projection 覆寫 `agent.state.messages`（`_refreshFinalizedContext`）。

---

## 7. Steering 與 follow-up

**問題**：agent 正在跑一串工具時，使用者想（a）插話改方向，或（b）先排好「做完後再做這個」。若只能等 run 結束再 `prompt()`，前者來不及，後者需要使用者自己盯著。

**解法**：`Agent` 有兩條記憶體佇列（`PendingMessageQueue`），在 loop 的固定**排空點**交給 loop：

| 佇列 | API | 排空點 | 語意 |
|---|---|---|---|
| steering | `agent.steer(msg)` | run 開始；每個 turn 結束後（`finishTurn` 沒有 `end` 時）；`prepareNextTurn` 之後若先前沒拿到 | 下一次 LLM 呼叫前插入；**本 turn 的工具不會被跳過** |
| follow-up | `agent.followUp(msg)` | 只在 loop 即將停下（沒有工具結果、沒有 steering）時 | 插入後再跑一個 turn |

`QueueMode` 預設 `"one-at-a-time"`：每個排空點只取最舊的一則，其餘留到下一個排空點；`"all"` 一次全取。`prepareNextTurn` 之後的「補 poll」只在前一次 poll 為空時做，否則 one-at-a-time 會在同一個 turn 塞進兩則（`agent-loop.ts` 的註解）。理由是 `prepareNextTurn` 可能很久（例如 compaction），期間使用者打的字應該被接上。

其他規則：

- `prompt()` 在 run 進行中呼叫會 throw，訊息提示改用 `steer()` / `followUp()`；「Run 中輸入要怎麼排」由上層決定。coding-agent 的 `AgentSession.prompt()` 依 `streamingBehavior` 選擇 steer 或 follow-up，並自己另存一份文字清單供 UI 顯示（`_queueSteer`、`_queueFollowUp`）。
- 佇列只在記憶體，不持久化；`abort()` **不會**清空佇列（只有 `clear*Queue()` 與 `reset()` 會）。
- `peekQueuedMessages()` 依模式預覽下一個會被取用的批次（steering 優先），不消耗。

---

## 8. Abort 與 continue

### 8.1 Abort

每個 run 建立一個 `AbortController`（`runWithLifecycle`），`agent.abort()` 只做 `abort()`。signal 一路傳到 `StreamFn`、`transformContext`、`prepareRequest`、`finishTurn`、工具 hook、`execute()` 與 listener；**各方自行尊重**，loop 只在工具 preflight 前後檢查。

- 串流中 abort：依 `StreamFn` 合約，回覆以 `stopReason: "aborted"` 結束 → 硬結束（`finishTurn` 仍會被呼叫，但決定被忽略）。
- 工具執行中 abort：`parallel` 模式停止 preflight 後面的 call，已排入但尚未開始的回 `"Operation aborted"`；`sequential` 模式跑完目前這個就 `break`。兩種情況下，**後面的 tool call 可能沒有 result**。

這個缺口不在 agent-core 補，而在 pi-ai 送出前的 `transformMessages`（`packages/ai/src/api/transform-messages.ts`）：沒有結果的 tool call 補上 `"No result provided"` 的錯誤結果；`stopReason` 為 `error` / `aborted` 的 assistant 整則略過不重播（可能含不完整的 reasoning 或 tool call）。也就是「每個 tool call 都有 result」是 **provider 邊界的不變量**，不是 transcript 的不變量。

### 8.2 continue

**問題**：上一次 run 因錯誤或 abort 停下，transcript 尾端是 user 或 toolResult，需要「重試」而不新增訊息。

**解法**：`agent.continue()` → `runAgentLoopContinue`，直接從現有 context 發請求：

- transcript 為空或只有 system message：throw，不消耗佇列。
- 尾端不是 assistant：直接重送；steering 在開頭 poll，follow-up 等自然停下時。
- 尾端是 assistant（provider 不接受）：改用**一批**排隊中的 steering（並跳過開頭那次 steering poll，避免重複取用），沒有再用一批 follow-up，都沒有才 throw。

`reset()` 清空 transcript 但保留最新的 system message（prompt/tool baseline）與狀態欄位，run 進行中不允許。

---

## 9. 關鍵不變量與設計取捨

| 不變量 / 取捨 | 理由 |
|---|---|
| loop 全程用 `AgentMessage`，只在請求邊界轉成 `Message[]` | 自訂訊息可原樣持久化、重播；轉換是可替換的純函式 |
| `StreamFn`、`convertToLlm`、佇列 callback 不得 throw；工具可以 throw | 模型失敗是「一則有 stopReason 的訊息」；工具失敗是「一則 isError 的結果」；只有程式錯誤才會打斷 loop，再由 `Agent` 合成錯誤訊息兜底 |
| 工具結果依原始順序寫入，完成事件依完成順序 | transcript 穩定（重播、provider 配對），UI 又能即時顯示 |
| preflight 依序、執行並行；任一 sequential 工具讓整批循序 | 權限確認不並發；有副作用的工具不必推理交錯 |
| `terminate` 必須整批一致 | 混合批次中，其他工具的結果仍需要模型解讀 |
| `stopReason=length` 的 tool call 一律不執行 | salvage 解析出的參數可能「合法但不完整」 |
| transcript 重播出的工具宣告永遠等於 `context.tools` | 宣告與執行一致；差異以附加 system message 表達，保住 prompt cache |
| 同一個 `Agent` 同時只有一個 run；idle 包含 `agent_end` listener | 狀態只有一個寫入者；收尾工作不和下一個 prompt 競爭 |
| 擴充點是 config 上的 callback 欄位，不是事件匯流排 | 一個欄位一個擁有者；要疊加由上層手動串接（coding-agent 以 `previousX` 包裝） |

最後一點也是代價：`Agent` 的 hook 是**公開可變欄位**，多方要擴充時得自行「保存前一個再包一層」（`agent-session.ts` 的 `_installAgentBoundaryHooks`、`_installAgentNextTurnRefresh`），順序靠安裝順序維持。Pi 把多方擴充與事件分派放在 coding-agent 的 `ExtensionRunner`，agent-core 不提供。

---

## 對照本框架

- **分層相同、邊界位置不同**：本框架也把「純流程的 loop」（`agent.Loop`）與「持有狀態的一層」（`session.Session`）分開，對應 pi 的 `runLoop` 與 `Agent`。差別是 pi 的 `Agent` 只在記憶體持有 transcript，持久化交給上層 listener；本框架的 loop 每個事實都經 `Commit` 回呼寫入 Store，成功才前進（design.md 第 3、5 章「先記錄再前進」），狀態 = `Project(Path)`。
- **hook 時點幾乎一一對應，但回傳的是 Command**：`prepareRequest`/`prepareNextTurn` ≈ `BeforeModel`（安全點 ①），`beforeToolCall` ≈ `ToolGate`，`afterToolCall`/`execute` 包裝 ≈ `WrapTool`，`finishTurn` 的 `continue`/`end` ≈ `AfterIteration`/`BeforeSettle` 回傳 `Continue`/`End`。pi 的 hook 直接換掉 runtime context（不持久）；本框架的 hook 只能回傳 `Compact`、`EditContext` 等 Command，寫成 Step，crash 後可重現。暫時的請求轉換（pi 的 `transformContext`）則統一用 `WrapModel`。
- **工具執行管線照搬**：驗證 → Gate 依序 → 執行可並行、結果依原始順序、`Terminate` 整批一致、巢狀呼叫走同一條 Gate（`agent.ExecuteTool` ≈ `runToolCall`）、`Content`/`Detail`/`Data` 三分（≈ `content`/`details`/`structuredContent`）、`Replay` 欄位都來自 pi。改動在於：本框架的並行要明確標示（`ReadOnly` 或 `ToolSpec.Parallel`，而且全部可並行才並行，pi 預設就並行）、Gate 能改寫參數與暫停（pi 只能 block）、執行前寫 `ToolStarted`，讓 `Replay` 真的有 runtime 意義（pi-agent-core 宣告了 `replay` 但不讀）。
- **steering / follow-up 語意相同，但不是 Agent 上的佇列**：本框架以 `Send{Mode: ModeSteer | ModeFollowUp}` 進入 Command 佇列，在安全點 ②、③ 套用，對應 pi 的「turn 後 poll steering、即將停下時 poll follow-up」。pi 的 one-at-a-time 預設在本框架沒有直接對應；可撤回、可編輯的佇列則做成 `extension/steer`。
- **「每個 tool call 都有 result」放在不同層**：pi 允許 abort 後 transcript 留下沒有結果的 call，由 pi-ai 送出前補 `"No result provided"`、並略過 error/aborted 的 assistant；本框架把它列為 Kernel 不變量 1、3，取消時補 aborted 結果，error 時只保留非空白文字，Path 本身就合法，恢復與審計不需要再修補。
- **自訂訊息**：pi 以 declaration merging 擴充 `AgentMessage`、由 `convertToLlm` 投影；Go 沒有開放 union，本框架改成封閉的 Step 種類加上 `CustomMessage`（`Type`、`Content`、`Data`），投影規則由 Kernel 固定，代價是無法像 pi 那樣為每種訊息自訂轉換。
- **仍值得借鑑**：`stopReason=length` 時整批 tool call 不執行。本框架的 `ai.Accumulator` 不做 JSON salvage，非法參數交給驗證回報錯誤（design.md 4.2），風險較小；但同批中參數恰好完整的 call 仍會執行（`agent/loop.go` 未見針對 `length` 的處理），pi 的「整批不執行」更保守，值得考慮。`getApiKey` 每次請求重新解析的作法，對長時間工具後的 OAuth 過期很實用，可放在 provider wrapper；`durationMs` 只量 `execute()` 本身、用單調時鐘，便於觀測。
- 與 DeepSeek Harness 相比（見 [deepseek-harness-agent-loop.md](deepseek-harness-agent-loop.md)）：dsh 的 inbox 是 durable 的兩條佇列，pi 的 steering/follow-up 只在記憶體；本框架介於兩者之間，`Do` 排隊的 Command 只在記憶體，寫入後才成為 Step。
