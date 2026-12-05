# DeepSeek Harness：Agent 與 Agent Loop

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 如何把「一個 Agent」拆成介面、driver、投影與 scope，以及一個 Turn／Step 從 inbox claim 到 `turn/end` 的完整資料流。主要來源是 `docs/architecture.md`（Turn flow）、`docs/agent-lifecycle.md`（序列圖）、`docs/subsystems/core.md`、`packages/core/agent/README.md`、`packages/core/agent-loop/README.md`、`packages/core/scope/README.md`，並以 `packages/core/agent-loop/src/agent.ts`、`src/index.ts`、`src/inbox.ts` 核對實際行為。

> 注意：`.agents/notes/archived/` 下的決策依 `.agents/notes/archived/AGENTS.md` 是「凍結的歷史快照，不是現行權威」。有幾份封存筆記（例如 `2026-07-24-agent-loop-observable-state-machine.md`）描述「重試時關閉失敗的 Turn、另開 retry turn」與 `agent/settled` 事件；目前的程式碼與文件已改為**在同一個 Step 內重試**，`agent/settled` 也已不存在。本文以程式碼為準。

---

## 1. core 套件分工：介面與 driver 分離

| Package | 責任 | `ctx` key |
|---|---|---|
| `core/agent` | `Agent` 介面、live registry（`AgentRegistry`）、factory slot、initiator scope、`agent/*` 事件宣告、`Model`／`Inbox` 結構介面、`TurnBoundaryProjection` | `ctx.agents` |
| `core/agent-loop` | 唯一的具體 driver `ReactLoopAgent`、`AgentLoop` factory、宣告式 agent 啟動、inbox 與 `modelSelection` 投影的註冊 | `ctx.agentLoop` |
| `core/scope` | 無依賴的 scoped registration 函式庫（`createScope`／`scopeOf`／`scopeTarget`） | 無（library） |
| `core/session`、`core/system-prompt`、`core/tools`、`llm/llm` | 事件 log、prompt 組裝、工具 registry／pipeline、model adapter seam | `ctx.sessions`、`ctx.systemPrompt`、`ctx.tools`、`ctx.llm` |

（`docs/architecture.md` 的 Core packages 表、`docs/subsystems/core.md` 的 The spine）

```mermaid
flowchart LR
  EXT[Extension / UI / SDK / Hook bridge] -->|只依賴| AG[core/agent<br/>Agent 介面 · ctx.agents · agent/* 事件]
  AL[core/agent-loop<br/>ReactLoopAgent · AgentLoop] -->|setFactory| AG
  AL --> SESS[ctx.sessions] & SP[ctx.systemPrompt] & TOOLS[ctx.tools] & LLM[ctx.llm]
  AG --> SCOPE[core/scope]
  AL --> SCOPE
```

設計要點：

- **可替換 loop**：`AgentLoop` 在初始化時以 `ctx.agents.setFactory()` 登記自己（一次只能有一個 factory，重複登記會丟錯）；consumer 只透過 `ctx.agents.create()`／`resume()` 建立 Agent，**從不 import `dsh-agent-loop`**（`packages/core/agent/README.md` Design concept）。README 的建議是：只有當「呼叫模型、執行工具、重複」的標準生命週期不夠用時，才自己實作 `Agent`（`packages/core/agent-loop/README.md` Summary）。
- **身分合一**：Agent 的 registry id 就是 `SessionId`（`.agents/notes/implemented/simplification/2026-06-20-unify-agent-and-session-id.md`）。宣告式設定裡的 `agents[].id` 只是標籤，每次啟動會產生 `${id}-session-<uuid>`，除非明確給 `sessionId`。
- **一切都是 Cordis plugin**：loop 本身也是 plugin，可以從設定替換（`docs/architecture.md` Cordis 一節）。

---

## 2. Agent handle

### 2.1 介面面貌

`Agent`（`packages/core/agent/src/runtime-types.ts`）的成員可分三類：

| 類別 | 成員 | 說明 |
|---|---|---|
| 身分與資料 | `id`、`options`、`session`、`model`、`inbox`、`status`、`ctx` | `session` 是 durable log；`model`、`inbox` 都是**投影的讀寫門面**，本身不持有第二份狀態 |
| 投遞 | `send(message, target, wakeup)`、`followup`、`steer`、`inject` | 後三者是 `send` 的固定參數別名 |
| 控制 | `cancel(cause, { keepInbox? })`、`whenIdle()`、`runMaintenance(task)` | 沒有 `retry()`、沒有 `stop()`；擁有者另持 `AgentHandle.dispose()` |

`ctx.agents.get(id)` 只回傳裸的 `Agent`；`AgentHandle { agent, dispose }` 只交給建立它的 consumer。**disposer 是一種 capability**：持有者才能拆掉這個 Agent；factory provider 是結構上的共同擁有者，provider unload 時會 drain 它建立的所有 Agent（`docs/subsystems/core.md` Creation and ownership）。

### 2.2 投遞語意：三種別名

| 方法 | target | 喚醒 driver | 閒置時 | 執行中 |
|---|---|---|---|---|
| `followup(m)` | `next-turn` | 是 | 開一個新 Turn | 排隊，等目前 Turn 結束後**自成一個 Turn** |
| `steer(m)` | `next-step` | 是 | 開一個新 Turn | 在最近的 step boundary 被 claim |
| `inject(m)` | `next-step` | 否 | 留在 inbox，等 followup/steer 喚醒 | 在**之後**的 pre-step 被 claim；可能錯過已 claim 完的那次請求 |

三條關鍵決策：

1. **One send, one turn**（`.agents/notes/implemented/simplification/2026-07-17-one-send-one-turn.md`）：普通 follow-up 絕不自動合併。理由是合併取決於排程時機而非呼叫者意圖；而且 B 必須在 A 的 `turn/end` 與 durability checkpoint 之後才開始，才能看見 A 的結果。代價是更多模型呼叫，未來若要批次化需有明確、經量測的合約。
2. **`followup()` 只是 enqueue**（`.agents/notes/implemented/architecture/2026-07-30-followup-enqueue-and-owned-runs.md`）：回傳 `void`，`MessageId` 只證明「進了 inbox / 被 claim / 被丟棄」，不證明「哪個回覆是它的結果」。因為一段活動可能混入 steering、injection、工具續行與 recovery。需要「一次 run 的結果」的 SDK `run()`、ACP 必須自己**擁有**一段 receipt→idle 區間，並明說那不是因果歸屬。
3. **Injection 與 Turn 分離**（`.agents/notes/implemented/architecture/2026-07-24-separate-context-injection-from-turn-execution.md`）：`inject()` 是唯一的補充 context 管道；被移除的設計包括 `SendOptions.contexts` 附件、`context/message` 事件、`prompt-prefix` 放置方式，以及「閒置 inject 時開一個零 step 的 turn 來取得 checkpoint」。結論是 **一個 Turn 代表一次模型迴圈的執行**；injected context 只是 `source` 不同的 `user/message`。

另一個細節：在 activity 已被 abort 後才送來的喚醒訊息，會被改送到 `next-turn`，等被中止的活動收斂後開新 Turn；若 cancel cause 是 `disposed` 則不 latch（`agent.ts` 的 `send()`／`wakeDriver()`）。

### 2.3 Inbox：durable 的兩條佇列

- 兩條有序清單：`nextTurn`、`nextStep`；`MessageId` 是唯一身分，跨兩條清單不可重複。
- 每次變更都寫一筆正規化的 `agent/inbox/spliced` session 事件（標準 splice 座標），投影同步 fold，所以 `Session.append()` 回傳時 live 投影已更新。冷讀（沒有 live Agent）也能用同一個 fold 取得 pending input（`packages/core/agent-loop/src/inbox.ts`）。
- 一般移除與 `clear()` 是**取消**（`outcome: 'canceled'` + `agent/inbox/discarded`）；claim 是**純刪除**（無 outcome）+ 每則一個 `agent/inbox/claimed { message, turn }`。
- `replace`／`remove` 以 `MessageId` 定位，所以 UI 可以在 claim 前編輯或撤回排隊訊息。
- fold 對不安全的 splice 座標或重複 id 直接丟錯，並回報 event seq——錯誤的 durable 歷史不會被默默修復。

### 2.4 Status 與四個正交的狀態維度

`AgentStatus = 'idle' | 'running'`。`running` 從「喚醒輸入開始可取消的 pre-step 處理」起算，可以橫跨連續多個 Turn；disposal 不是第三種 status，而是 registry 的 `agent/disposed`（`docs/subsystems/core.md`）。封存筆記 `2026-07-24-agent-loop-observable-state-machine.md` 把公開狀態整理成四個彼此獨立的維度，至今仍成立：

| 維度 | 觀察方式 |
|---|---|
| 註冊生命週期 | `agent/created` → `agent/disposed` |
| 整個 Agent 的活動 | `agent/status`、`whenIdle()` |
| 單則 inbox 訊息 | `inserted` → `claimed` 或 `discarded` |
| Turn／Step 進度 | durable `turn/*`、`step/*` 事件（不另外 mirror 成 agent 事件） |

driver 內部的 `Phase` 有三態：`idle`、`maintenance`、`running`（`agent.ts`）。`maintenance` 對外仍是 `idle`，由 `runMaintenance(task)` 進入：任務執行期間的喚醒會被 latch，任務結束後才放行。Agent 建立流程本身就跑在一個 maintenance 任務裡（見第 6 節），手動壓縮之類的非 Turn 工作也用它。`whenIdle()` 會一路跟到「觀察期間被替換的新 activity」都結束為止。

### 2.5 Cancellation

```ts
type AgentCancelCause =
  | { kind: 'user' } | { kind: 'parent' }
  | { kind: 'hook'; reason: string } | { kind: 'disposed' }
```

- `cancel()` 預設清空兩條 inbox（durable 取消），再 abort 目前的 Turn 或 maintenance 任務；`keepInbox: true` 只 abort，不記 splice。沒有「只中止 step、保留 Turn」的操作（`packages/core/agent/README.md` Known Limitations）。
- cause 物件就是 `AbortSignal.reason`；signal 只是傳遞，不賦予分類權。寫入 `turn/end` 時會**複製**出 `{ kind, reason? }`，因為 Node fetch 會往 reason 上掛 `stack`，直接寫會污染 log 或因無法 JSON 化而失敗（`agent-loop/src/agent.ts` 的 `abortedCancelCause`）。
- 每個 Turn 換一個新的 `AbortController`，所以 cancel 只影響當下的活動，不會「預先武裝」之後的工作。
- 串流中被取消時，已送到使用者眼前的文字以 `interrupted: true` 的 `assistant/message` 留下，讓下一次請求包含使用者看到的內容；沒有內容就只記 `assistant/attempt`。

### 2.6 錯誤分類與恢復

| 失敗來源 | 處理 |
|---|---|
| adapter 選擇、dispatch、迭代失敗 | 在最終 adapter 邊界被正規化為 terminal finish（`error`/`aborted` + `LlmFailure`），進入 `agent/request-error` |
| middleware、結果處理、工具、其他 extension 失敗 | 直接 throw，**結束 Turn，不結束 loop** |
| 取消 | `turn/end { kind: 'aborted', reason }` |

所有失敗都以結構化資料寫入 `turn/end.reason`：`LlmError` 保留原始 facts，其他錯誤攤平成 `errorChain` 文字與 `UNKNOWN`（或 `TOOL_ACTIVATION_FAILED`）code，同時發出 live `agent/error`。driver 的 `kick()` 在邊界吞掉已回報的錯誤，所以一個壞掉的 plugin 只會讓一個 Turn 失敗（`packages/core/agent-loop/README.md` Failure and cancellation）。

---

## 3. Turn 與 Step

- **Step**：一次模型請求，加上它呼叫的工具。
- **Turn**：零或多個 Step。它在第一個輸入被 claim **之前**開啟，在「沒有任何未償還的工作」時關閉（`docs/architecture.md` Turn flow）。

`TurnEndReason` 走 `TurnEndReasonMap`（`packages/core/session/src/types.ts`）：`completed`、`aborted`、`blocked`、`error`、`max-tokens`（任何一步碰到輸出上限即 sticky，之後正常完成的步驟不會把它降級）、`interrupted`（resume 時為 crash 中斷的 Turn 補上）、`forked`（fork seed 切在進行中的 Turn 時補上）。後兩者 loop 從不即時發出。

```mermaid
stateDiagram-v2
  [*] --> TurnOpen: turn/start
  TurnOpen --> PreStep: claim（next-step + 一則 next-turn）
  PreStep --> TurnClose: reject → blocked
  PreStep --> TurnClose: 第一批為空 → completed（零 step）
  PreStep --> Step: enter → step/start
  Step --> Step: request-error 回 retry（同一 step 內）
  Step --> StepEnd: assistant/message + tool/*
  StepEnd --> PreStep: 工具要求續行，或 next-step 有輸入（只 claim next-step）
  StepEnd --> Stopping: 自然停止且 next-step 為空
  Stopping --> PreStep: listener steer 了 → 再 claim
  Stopping --> TurnClose: 仍為空
  TurnClose --> [*]: turn/end
```

為什麼保留 durable 的 `step/start`／`step/end`：曾有提案只留 Turn 邊界、從 `(turn, step)` 欄位推斷 step 群組，被否決——`step/end` 是「這次模型請求結束了」的具體事實，對 crash repair、invariant 檢查與 transcript 判讀都比推斷清楚（`.agents/notes/rejected/simplification/2026-06-20-drop-durable-step-boundaries.md`）。同理，crash 時保留中斷的 Turn 而不截掉（`rejected/simplification/2026-06-20-truncate-interrupted-turns.md`），因為一個 Turn 可能已經包含大量實際工作。

---

## 4. Claim 規則

`ReactLoopInbox.claim(target, turn)`（`packages/core/agent-loop/src/inbox.ts`）：

1. 先以純刪除 splice 取走**全部** `next-step`；
2. 若在 Turn 邊界（`target = 'next-turn'`），再取走**一則** `next-turn`；
3. 依序對每則發出 `agent/inbox/claimed`。

不變量：

- claim 是原子的；claim 之後才插入的訊息留給下一個邊界。
- 被 claim 的批次**獨佔**地交給 `agent/pre-step`。被 reject 或被最終決策省略的訊息**不會回到 inbox**，也不會發 `discarded`——它的生命就結束在 `claimed`（`agent/inbox/claimed` 的事件說明）。
- 工具續行之間也會跑 pre-step，此時 claim 到的批次可能是空的。

---

## 5. 單一 Step 的管線

以下依 `ReactLoopAgent.preStep()` → `turn()` → `step()` → `prepareRequest()` → `buildRequest()` 的順序整理（`packages/core/agent-loop/src/agent.ts`）。

### 5.1 Pre-step：提案與准入

1. `claim`；
2. **model selection snapshot**：`agent.model.current()`，沒有 provider/model 就丟錯；
3. `ctx.tools.resolve({ agent, modelSelection, signal })`：每個提案 Step 解析**一次**工具集，之後宣告與執行共用它，Step 結束時 dispose；
4. `ctx.systemPrompt.assemble(...)`（`system-prompt/assemble` waterfall）組出 prompt sections 與該 Step 准入的工具 schema；
5. `agent/pre-step` waterfall。最內層的 fallback 會把 runtime context（動態 section 的 snapshot，只在內容改變時）附加成一則 `source.kind = 'runtime-context'` 的 `user/message` 候選；
6. 回傳 `PreStepDecision`：

```ts
type PreStepDecision =
  | { kind: 'reject' }
  | { kind: 'enter'; messages: UserMessage[]; startsRequestSeries?: true }
```

決策是**權威的**：enter 的 `messages` 就是這個 Step 完整的輸入批次。包裝 `next()` 的 listener 應以 `{ ...decision, messages }` 保留下游的 `startsRequestSeries`。`agent/pre-step` 是請求推導前**唯一**的 waterfall listener 鏈（`docs/subsystems/core.md` Interception decisions）。

### 5.2 進入 Step：兩段 async，零承諾

```text
step/start
  agent/request（deprecated waterfall，只能改 controls）
  ctx.llm.prepareCall(config, signal)       ← 綁定 adapter，解析預設值
  ── 以下同步，取消在這之前發生則 system 與 users 都不寫入 ──
  reconcile system/message（依 prepared call 的 systemPromptUpdate 能力）
  user/message × 批次（只在第一次 attempt）
  runtime context 補寫／恢復
  request/header、request/context（需要時）
  deriveMessages() → deep-freeze → 凍結的請求
  preparedCall.stream(request) → llm/stream waterfall
```

- **`agent/request` 已 deprecated**：保留給既有 listener；provider、model、reasoning effort 在 Step 準備時就固定，listener 改了任何一項（包括增刪 effort）會直接讓 Step 失敗，而且在輸入寫入之前（`packages/core/agent-loop/README.md` Request headers）。
- **`prepareCall()` 的意義**：在任何 model-visible 輸入寫入 log **之前**，先確定 adapter 存在、驗證 adapter 專屬欄位、解析 reasoning effort 與 max tokens 的預設值。這樣 prompt 的准入方式（例如能否在歷史中途附加 system 訊息）依據的是**實際要用的那條路由**，而不是前一個 `request/context`。`NO_ADAPTER` 時退回 `ctx.llm.stream()`，讓 middleware 有機會服務未登記的路由。
- **Model-visible ⟺ logged**（`.agents/notes/implemented/architecture/2026-07-05-reconstructable-requests.md`）：任何進入模型請求的東西都必須能由 log（與內容定址的附件）逐 byte 重建。請求本身只有 `header.config`、`deriveMessages()`、`header.tools`，**沒有 `system` 欄位**——system prompt 是 `system/message` 歷史節點。prefix cache 的穩定性是這條原則的推論，而不是另外管理的東西。
- 每個衍生出的訊息只在第一次請求時 deep-freeze，之後同一個 Agent 以 `WeakSet` 重用凍結證據。

### 5.3 Request series 與 header

一個 Step 在下列情況「開始新的 request series」：pre-step 宣告 `startsRequestSeries`；`session.surface.contentGeneration` 自上次請求後變了（壓縮取代、image offload）；或工具 schema 變了而路由不支援 `toolUpdate`。`request/header` 只在 initial、resume、envelope 改變、series 開始時寫入；工具名稱增減另寫一則 `developer/message`。新 series 開始而有效 prompt 文字不同時（或路由不支援 in-history 更新），prompt 會收斂到 head 節點，而不是附加在已寫入的 users 之後；文字沒變就不寫任何 system 事件，以保留 prefix cache（`packages/core/agent-loop/README.md` Turn and step flow）。

### 5.4 Assistant 結算

每次 attempt 的 live 串流以 `agent/assistant-stream` 的 `start` / `chunk*` / `end` frame 發出，但 **chunk 永遠不是 replay 來源**：成功時寫入嵌有完整 compact 串流的 `assistant/message`，失敗、重試、取消時寫入 log-only 的 `assistant/attempt`（不進模型歷史），之後才發 `end { outcome: committed }`。程序在結算前硬中斷，就不留任何 attempt 串流（`docs/architecture.md` Session log）。

### 5.5 `agent/request-error`：在同一個 Step 內重試

```ts
type RequestErrorAction = { kind: 'retry' } | undefined
```

- 擁有這個失敗的 listener 做完 repair（可以 await），回傳 `{ kind: 'retry' }` **且不呼叫 `next()`**；不擁有的就 `next()` 交棒；預設 `undefined` = 失敗是終局。
- loop 在 waterfall 結算後**再檢查一次 signal**：取消優先於遲到的 retry。
- 重試時回到 `prepareRequest`：重新 prepare、重新 reconcile 同一份已渲染的 assembly，**不重跑 assembly、`agent/pre-step`，也不重複寫入 users**；model selection 也沿用。
- 為什麼由事件回傳而不是 `Agent.retry()` 指令：舊的 `retry()` 只在一個狹窄窗口有效，還要求 driver 保留可變的 retry-window 狀態；改成 waterfall 的回傳值後，「誰擁有 recovery」、async repair、retry 決策走同一條型別化路徑（封存筆記 `2026-07-27-request-error-retry-action.md`）。
- 實際 consumer：`dsh-llm-retry`（暫時性失敗的指數退避，睡前寫一筆 non-surface `llm/retry` 事件，讓 UI 能顯示倒數）與 `dsh-compaction-basic`（只處理 context overflow，壓縮使 surface generation 前進才 retry）。Adapter 一律只打一次 provider 請求、關閉 SDK 內建重試，讓「每次重試都有被記錄的失敗 attempt」（`.agents/notes/implemented/architecture/2026-06-21-bounded-llm-request-recovery.md`）。`LlmFailure` 只放事實（code、status、retry-after、request id），**不放 `retryable`**，因為同一個 429 在互動與批次部署中可能有不同策略。

### 5.6 工具續行

成功的 `assistant/message` 若含 tool call，整批原始呼叫交給 `ctx.tools.execute({ calls, signal, agent, log, maxParallelToolCalls, toolSet })`；exclusive 呼叫形成 barrier，parallel-safe 呼叫進有上限的 rolling pool，結果依模型順序寫入（細節見 `docs/tool-execution-pipeline.md`）。之後：

- 工具回傳的 `additionalContexts` 依 FIFO 塞進 `next-step`，因此出現在該批完整結果**之後**；
- 有工具結果 → `step()` 回傳 `null`，表示還欠模型一次回覆，進入下一個 pre-step（只 claim `next-step`）；
- 工具結果帶 `concludesTurn` → 這一步就結束 tool loop，但**不會吃掉**已提交的 next-step 工作；
- `maxParallelToolCalls` 是 volatile 設定（預設 10），每批讀當下值。

### 5.7 `agent/turn-stopping`

條件：Turn 自然停止（沒有工具續行）而且 `next-step` 為空。它是 **serial**、沒有 `next()`、沒有回傳值。想讓 Turn 繼續的 listener 就 `agent.steer(...)`；loop 在所有 listener 結束後**重新讀 inbox**：有新 steering 就再跑一步，沒有就關閉。「資料決定，所以 listener 順序改變不了結果」（`agent/turn-stopping` 事件說明）。若 steering 經 pre-step 後被改寫成空批次，Turn 直接關閉、不再呼叫模型。dsh 沒有內建 turn budget，限制 runaway turn 的策略要從這個點 cancel（`packages/core/agent-loop/README.md` Known Limitations）。

### 5.8 步驟失敗時補 tool result

Step 開始時掛一個 `ToolCallRecovery`（`packages/core/session/src/repair.ts`）觀察本 Session 的事件。Step 丟錯時，在 `step/end` 之前為每個沒有結果的 assistant tool call 補一則錯誤結果：

| 情況 | code | 給模型的指引 |
|---|---|---|
| 有 `tool/call` 紀錄但沒有已提交結果 | `TOOL_OUTCOME_UNKNOWN` | 結果不明；只有唯讀或冪等操作可重試，可能有副作用時先檢查外部狀態或問使用者 |
| 連 `tool/call` 都沒有 | `TOOL_NOT_STARTED` | 尚未開始，需要就重試 |
| 取消導致未 dispatch | `ABORTED_BEFORE_DISPATCH`（合成的 `tool/call` + result 配對） | — |

已提交的結果不動、已開始的 dispatch 先結算，Turn 保留原始失敗。補寫失敗時與原錯誤包成 `AggregateError`。目的：之後的請求永遠有成對的 tool 歷史（provider 會拒絕懸空的 tool call），又**不自動重跑**不確定的操作。crash resume 使用同一套邏輯：`interruptedTurnClosers()` 補上缺的結果、`step/end`、`turn/end { interrupted }`，作為一般批次經 write handle 寫回；已關閉的舊 Turn 不回頭修。

---

## 6. 建立與 teardown 順序

`AgentLoop.initializeAgent()`（`packages/core/agent-loop/src/index.ts`）把 create 與 resume 收斂成一個有 rollback 的交易：

| # | 動作 | 備註 |
|---|---|---|
| 0 | `sessions.prepare`；有 persistence 時 `persistence.create(header)`，resume 則 `open(id, 'write')` → `read` → `interruptedTurnClosers` | 先取得 write ownership，排除同 id 的並行 resume |
| 1 | 先註冊 teardown（融合 caller signal、owner fiber unload、factory teardown 三種 abort），再建構 `ReactLoopAgent`（mint scope） | 資源出現之前 disposer 就存在，避免 minting 期間 unload 造成洩漏 |
| 2 | 進入 `agent.runMaintenance(...)` | 這段期間進入 inbox 的輸入被 latch，不會開 Turn |
| 3 | 寫入尚未儲存的 constructor 歷史；`sessions.enter` + `session/created` | |
| 4 | `setup(agent.ctx, agent)` → 可選的 `commit()` | 只做組合；scoped 工具、prompt section、listener 在此登記 |
| 5 | `agents.enter(agent, parentAgent)`、`agents.announce(agent, source, signal)` → **serial** `agent/created` | listener 依序 await；任何一個失敗＝建立失敗 |
| 6 | maintenance 結束 → 放行 latch 的喚醒 | 第一個請求一定看得到 async 安裝的工具與 SessionStart context |

失敗時 `cancel({ kind: 'disposed' }, { keepInbox: true })`：已還原的 pending input 與已寫入的事件都保留。

Teardown（memoized，所有競爭的擁有者 await 同一個 quiescence）：等 `agent/created` dispatch 結算 → `cancel(disposed)`（已發布的 Agent 會清 inbox）→ `whenIdle()` → `scope.dispose()` → 關閉 write handle（drain 收尾事件）→ detach Agent（發 `agent/disposed`）→ detach Session（`session/disposed`）。失敗會收集起來最後一起丟，清理一定跑完。每個 detach 綁定**確切的物件**，舊的 disposer 不會誤刪同 id 的新 Agent。

`agent/created` 改成 serial、awaited 的理由：detached 初始化會讓第一個請求漏掉必要的工具或 context，並讓初始化失敗與建立者脫鉤；代價是建立延遲包含 plugin 的 async 工作。listener **不得** await 自己的 `whenIdle()` 或 owner 的 disposal，否則互等（`.agents/notes/implemented/architecture/2026-09-09-awaited-agent-creation.md`）。

---

## 7. 投影與 model selection

dsh 的 live 狀態盡量是 durable log 的 fold，由 `ctx.sessionProjections` 登記：

| 投影 | 擁有者 | 內容 |
|---|---|---|
| `turnBoundary`（`TurnBoundaryProjection`） | `AgentRegistry`，以 `ctx.agents.turnBoundaryOf(session)` 讀 | `openTurnStartSeq`、`lastStepStartSeq`、`lastStepBoundary`、`lastTurn`；不需 live Agent（`packages/core/agent/src/projection.ts`） |
| `inbox` | `AgentLoop` 服務生命週期 | 兩條 pending 清單 |
| `modelSelection` | `AgentLoop` | `lastUsed`、`pending`（client view 為 `lastUsed`、`next`） |

`turnBoundaryOf` 的 consumer 包括 session title、goal 授權、plan mode、hook bridge 等（`rg turnBoundaryOf packages`），它們用它判斷「現在是否在 Turn 內」而不依賴 loop 內部狀態。新 driver 也從它取 `lastTurn` 接續編號。

**Model selection snapshot**：

- 優先序：`pending`（已記錄未使用的 `model/selection`）→ `lastUsed`（最近一次請求）→ live `AgentOptions`。
- 在 **prompt assembly 之前**捕捉一次，放進 `AssembleContext.modelSelection` 與 `agent/pre-step.modelSelection`，同一個 Step 的所有 retry 沿用；之後的 `select()` 只影響下一個 Step（包括同一 Turn 內的工具續行）。
- adapter 預設出來的 effort 不記成選擇，下一次請求重新解析預設值；`model/selection` 事件不進模型歷史。
- `installModelSelection(agentCtx)` 是可選的 scoped `agent/pre-step` listener（`prepend: true`），路由改變時附加 `[model changed: ...]` 通知；若在 header 寫入前失敗，下一個 Step 會重複通知（`packages/core/agent/src/model-selection.ts`）。

---

## 8. Per-agent scope（`agent.ctx`）與三種身分

`ReactLoopAgent` 建構時以 `createScope(loopCtx, this)` 取得 `agent.ctx`，**以 Agent 物件本身作為 opaque `ScopeKey`**。核心規則（`packages/core/scope/README.md`）：

- **可見性 = 擁有權**：透過 scoped context 登記的東西只在該 scope 可見，且隨該 scope dispose，杜絕「在 A 可見、卻隨 B 拆除」。
- **parent chain 雙向**：registration 往下繼承（子 scope 看得到祖先，最近的定義優先）；事件 admission 往上擴展（掛在祖先的 listener 收得到後代的事件）。
- **事件過濾**：scope-filtered 事件的 `this` 型別是 `Scoped<Agent>`，必須用 `scopeTarget(agent, agent)` dispatch，傳裸物件是編譯錯誤；真正的主體放在 payload。`dsh-agent` 的 `agentEvents()` 一次組好 carrier 與 payload（並保證 payload 的 `agent` 不能被覆寫），且 `emit` 會隔離 listener 的同步例外與 rejected promise。
- **不是安全邊界**：交出 `Scope.ctx` 也交出 minting plugin 的服務解析能力；只有 scope-aware 的 registry／事件才會隔離。

dsh 刻意分開三種「哪個 Agent」：

| 身分 | 機制 | 用途 | 來源 |
|---|---|---|---|
| 登記擁有者 | `agent.ctx`（scope） | 誰擁有這些 registration、何時拆除 | `core/scope` |
| Runtime 擁有者 | `CreateAgentOptions.parentAgent`、`isOwnedBy()`、`roots()` | live 父子關係、root-only 行為、拆除 | `2026-08-31-explicit-agent-runtime-identity.md` |
| 因果發起者 | `ctx.agents.withInitiator()` / `currentInitiator()`（AsyncLocalStorage） | 深層基礎設施的 log、trace、host header 歸屬 | `2026-07-15-agent-initiator-scope.md` |

Context 上**沒有**反向的 `ctx.agent`：那會讓「選哪個 Context 來擁有 effect」意外決定 domain 身分；durable 的 `parentSession` 也不等於 runtime owner（resume 的 fork 可以是 root）。initiator 只是程序內的歸屬，「存在不代表 live，也不代表授權」；跨 worker、process、wire 的身分一律明確序列化。

---

## 9. Interception decisions 總覽

| 事件 | Cordis 模式 | 時機 | 回傳／效果 |
|---|---|---|---|
| `agent/created` | serial | 發布前、queued input 放行前 | throw = 建立失敗 |
| `agent/pre-step` | waterfall | 每個提案 Step、請求推導前 | `reject` / `enter(messages, startsRequestSeries?)` |
| `agent/request` | waterfall（deprecated） | `step/start` 之後、`prepareCall` 前 | `LlmCallConfig`；不可改路由 |
| `llm/stream` | waterfall | 綁定後的串流 | 由 `ctx.llm` 擁有 |
| `tools/pre-execute`、`tools/execute`、`tools/post-execute` | waterfall | 工具 pipeline | 由 `ctx.tools` 擁有 |
| `agent/request-error` | waterfall | 失敗 attempt 已記錄、Step 尚未關閉 | `{ kind: 'retry' }` / `undefined` |
| `agent/turn-stopping` | serial | 自然停止且 next-step 空 | 無；以 `steer()` 表達續行 |
| `agent/status`、`agent/inbox/*`、`agent/assistant-stream`、`agent/error`、`agent/disposed` | emit | live 通知 | 不可否決 |

被移除的事件：`agent/post-step`、`agent/session-prefix`、`agent/step-result`、`agent/turn-continuation`、`agent/turn-stop` 以及舊的 prompt 準備／提交 hook。理由是它們把 loop 的私有順序變成永久公開合約，而且重疊的擴充點能表達互相衝突的決策。取捨：**每個擴充責任只有一個邊界**；續行與終止都是資料（tool call、durable steering、`concludesTurn`），沒有通用的 continuation enum（封存筆記 `2026-07-24-agent-loop-observable-state-machine.md`）。外部 hook bridge（如 `packages/experimental/hooks-claude-code`）把原生決策欄位映射到這些型別化結果（`docs/subsystems/core.md` Interception decisions）。

---

## 10. 型別模式

- **`…Map → derived union`**：可擴充的 sum type 都宣告成以 tag 為 key 的 interface，union 用 `Map[keyof Map]` 推導；plugin 以 TypeScript declaration merging 新增變體，不必改原 package。標準 map 有 `ContentBlockMap`、`MessageSourceMap`、`FinishReasonMap`、`TurnEndReasonMap`、`SessionEventMap`（`docs/subsystems/core.md`）。例如 `installModelSelection` 擴充 `MessageSourceMap['model-selection']`，`dsh-llm-retry` 擴充 `SessionEventMap['llm/retry']`，`dsh-agent` 把 `turn` 併入 `SessionActivityKindMap`。
- **封閉 union** 用在 loop 自己要窮舉的地方：`AgentCancelCause`、`PreStepDecision`、`RequestErrorAction`、`AgentStatus`，搭配 `switch` + `assertNever`。
- **Branded IDs**：`Branded<B> = string & { readonly [BRAND]: B }`（`packages/util/brand`），編譯期區分 `SessionId`、`ToolCallId`、`MessageId`、`ProviderRequestId` 等，執行期就是字串。
- **`Scoped<T>` brand**：以 `this` 型別強制 scope-filtered dispatch（第 8 節）。
- **不可變值**：入 inbox 的 `UserMessage` 必須已具身分且 deep-frozen；請求、header、訊息陣列都凍結，只有 cancellation signal 保持 live。

---

## 11. 關鍵不變量整理

1. Session log 是唯一事實來源；每個模型請求都能由 log 重建（model-visible ⟺ logged）。
2. 一則普通 follow-up 至多一個 Turn；兩次 send 絕不合併；B 在 A 的 `turn/end` 與 checkpoint 之後才開始。
3. Turn 只代表模型迴圈的執行；不為了 checkpoint 開零 step 的合成 Turn（`implemented/simplification/2026-07-28-remove-synthetic-log-only-turns.md`）。
4. Claim 是原子的純刪除；被 claim 的訊息不回 inbox。
5. `prepareCall` 之前的兩段 async 期間被取消，不寫入 system prompt 與 users。
6. 重試不重跑 assembly、`agent/pre-step`、user 准入；model selection 在 Step 內固定。
7. 每個 assistant tool call 最終都有結果；不確定的操作不自動重跑。
8. chunk 是 live 呈現資料；durable 結算（`assistant/message`／`assistant/attempt`）一定先於 committed `end` frame。
9. plugin 失敗結束 Turn，不結束 loop。
10. 擁有權、可見性、因果歸屬是三個不同的身分，各自明確傳遞。

---

## 對照本框架

1. **術語對應與 Turn 邊界不同**：dsh 的 Step ≈ 本框架的 Iteration，dsh 的 session event ≈ 本框架的 Step。dsh 堅持「一則 follow-up 一個 Turn」，排隊的 follow-up 要等前一 Turn 的 `turn/end` 之後才開新 Turn；本框架的 `ModeFollowUp` 在安全點 ③ 寫入，計入**同一個** Turn（4.5、4.6）。dsh 的做法讓「一次 send 一個 Turn」可預測，代價是更多 checkpoint；本框架以 `Settled` 與 `TurnStats` 投影，不需要這個限制。
2. **擴充點都固定且精簡，但形式不同**：dsh 以少數 `agent/*` Cordis waterfall／serial 事件攔截，回傳型別化決策；本框架是 9 個固定 hook 回傳封閉的 `Command`（4.7、第 10 章）。兩者都收斂到「資料決定」：dsh 的 `agent/turn-stopping` listener 以 durable steering 表達續行，本框架 `BeforeSettle` 回傳 `Continue`／`Send`。dsh 的 steering 是 durable inbox splice，crash 後不會遺失；本框架的 `Continue` 不是 Step（6.1），文件建議先寫 CustomMessage，等於手動達成 dsh 的性質。
3. **重試放在不同層**：dsh 把重試放在 loop 的 `agent/request-error`，可以在 chunk 已送出後重試，每次失敗都留下 `assistant/attempt` 與 `llm/retry`，adapter 關閉 SDK 重試；本框架把暫時性重試放在 `ai/retry` model wrapper，只在第一個帶內容的 chunk 之前重來，Kernel 看不到（9.1），overflow 則由 `BeforeModel(Overflow)` 最多重試一次。dsh「adapter 只放事實、策略在外」的 `LlmFailure` 與本框架 `ErrTransient`／`ErrContextOverflow` 標記思路一致；本框架刻意保持 Kernel 不知道重試，換來的是中途失敗的 attempt 不會留下 durable 紀錄。
4. **Inbox 的耐久性**：dsh 的 inbox 是 durable 投影（`agent/inbox/spliced`），可以用 `MessageId` 編輯或撤回，冷讀也拿得到；本框架排隊中的 Command 是 `State = fold(Path)` 的明文例外（原則 7），可撤回的佇列由 `extension/steer` 放在記憶體，耐久責任交給應用程式（9.11）。若之後要讓排隊訊息撐過重啟，dsh 的 splice 事件是可參考的設計，但會新增 Step 種類，依第 10 章需先修改設計文件。
5. **失敗步驟補 tool result**：兩者的不變量相同，都是「每個 tool call 最終都有結果」（第 5 章不變量 1）。dsh 分成 `TOOL_OUTCOME_UNKNOWN`／`TOOL_NOT_STARTED`，用給模型的文字指引是否重試，從不自動重跑；本框架用 `ToolStarted` 加上 `Replay`（`ReplaySafe` 會重跑，`ReplayNever` 記為 ambiguous），在恢復時由 Kernel 決定。dsh 依「是否記錄到開始」選擇給模型的措辭，這點可借鏡到 ambiguous 結果的文字。
6. **Per-agent scope 與 DI**：dsh 依賴 Cordis context、scope chain、registry factory slot 與 AsyncLocalStorage initiator，並花不少篇幅區分三種身分；本框架刻意不做 Service Graph、全域 registry 與 Host／Session 生命週期（第 10 章）。每次 `Open` 由 `[]Extension` 組裝出值物件 Session，per-session 隔離自然成立，`ctx` 只帶 `StateFrom`、`StepFrom` 等唯讀資訊。dsh 繁複的 create/teardown 交易（serial `agent/created`、rollback、memoized quiescence）大多源自它的長壽 live Agent 模型，本框架不需要。
7. **Model selection 與請求可重建性**：dsh 在 Step 準備前固定 provider/model/effort，並讓 deprecated 的 `agent/request` 不能改路由；本框架的 `SetModel` 是 `Config` Step，在安全點生效（4.6），概念相同：選擇是 durable 的，只在邊界套用。dsh 的「model-visible ⟺ logged」與 `request/header` 對應本框架的 `Loadout` Step（「模型實際看到的」，7.1）。差別在於本框架的 `WrapModel` 允許**不寫入 Path 的暫時轉換**（7.3），dsh 原則上不允許 model-visible 但未記錄的輸入。
8. **型別模式**：dsh 以 declaration merging（`…Map → union`）開放擴充事件與 message source；本框架刻意讓 Command 與 Step Kind 保持封閉，擴充走 `AppendCustom`／`Custom`（4.6）。Branded ID 在 Go 可用 defined string type 達到相同效果，`Scoped<T>` 的 `this` 型別強制則沒有直接對應，本框架也不需要。
