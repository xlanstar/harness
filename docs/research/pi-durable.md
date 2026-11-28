# Pi：pi-durable 耐久 agent harness 與 pi-env

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

本文整理 `@earendil-works/pi-durable`（耐久的 conversation／task／document runtime）與 `@earendil-works/pi-env`（讓工具跑在遠端機器的執行環境）的架構。主要來源：

- `packages/durable/README.md`、`packages/durable/docs/spec.md`（6406 行的規範性 spec；本文主要讀 §1、§2.1、§4、§5、§8、§10–13）
- `packages/durable/src/session/session.ts`、`src/harness/scheduler.ts`、`src/harness/generation.ts`、`src/harness/tool.ts`、`src/storage/**`
- `packages/durable/test/examples/*.ts`、`packages/durable/test-workers/*`（workerd 測試）
- `packages/env/README.md`、`packages/env/docs/protocol.md`、`packages/env/docs/semantics.md`、`packages/env/src/*.ts`

兩個 package 都標示 **Experimental**，API 隨版本變動（`packages/durable/README.md` 開頭）。

---

## 1. 定位與目標

### 1.1 與 pi-agent-core／coding-agent 的關係

| package | 角色 | 與 durable 的關係 |
|---|---|---|
| `pi-ai` | 模型存取（`Models`、`streamSimple`、`fetchDeferred`） | durable 直接呼叫，**不另包** durable 專屬的 model adapter（spec §8） |
| `@earendil-works/chord` | 文件狀態（tracker、Op、watch、SQLite facade） | durable 的 document 與 watch 都建在它上面 |
| `pi-agent-core` | `Agent` 與 agent loop | 1.0.0 移除了其中實驗性的 `AgentHarness`、session storage、durable runtime，CHANGELOG 指示「Use `@earendil-works/pi-durable` for durable sessions」（`packages/agent/CHANGELOG.md`）。durable **不依賴** pi-agent-core，自己實作 generation／tool 迴圈 |
| `pi-coding-agent` | CLI／TUI 產品 | 1.4.0 的 `package.json` 依賴 pi-agent-core，**不依賴** pi-durable；兩者目前是平行的兩條線 |
| `pi-env` | 遠端 `ExecutionEnv` | 依賴 pi-durable，實作它的 `ExecutionEnv` 介面 |

也就是說，coding-agent 的 session 是單機 JSONL 樹（見 [pi-session.md](pi-session.md)），durable 則是為「process 會被殺、被驅逐、會在 serverless 上跑」設計的下一代 runtime；兩者沒有共用 loop 程式碼。

### 1.2 四個耐久目標

README 第一段就把目標講死，可以對成四條要求：

| 目標 | 具體化 | 機制（章節） |
|---|---|---|
| 先 commit 再顯示 | 「nothing is shown before its commit is stored」 | Session 的 mutation line 與 `adopt(seq)` 發佈（§4） |
| crash 後從中斷處接續 | 重開 storage 就從最後一個 checkpoint 繼續 | 一切工作都是 durable task，open 時把 `running` 改回 `pending`（§5） |
| 死在 model request 中算失敗嘗試 | 不是無條件重送，而是走 `settings.retry` 的退避 | generation 的 `request` 相位檢查 `restarts`（§6） |
| 一直殺死 process 的請求最終會結束 | crash loop 有上限 | `TaskRecord.restarts` 與 `settings.restartLimit`（預設 5）（§5.4） |

spec 的核心一句話：

> A Session atomically commits immutable entries, full task records, and Chord-tracked documents. Only committed state is observable. A commit marked deferred may be observed before it is stored.

---

## 2. 分層與元件

```
┌──────────────── Host（應用程式 / Durable Object / CLI）────────────────┐
│ Harness.open(storage, { models, registry, settings, env, onWake, ... }) │
├──────────────────────────────── Harness ───────────────────────────────┤
│ Registry（Extension：tools / sections / hooks / wraps / tasks）        │
│ Scheduler（保留 task、跑 phase、abort cascade、sleep/wake、restarts）    │
│ 內建 task：pi.generation · pi.tool · pi.compaction                      │
│ 內建 document：pi.agent · pi.provider · pi.live · pi.inbox · pi.usage   │
├──────────────────────────────── Session ───────────────────────────────┤
│ 單一 mutation line · Tx（tables + documents）· document cache（Chord）   │
│ 發佈：adopt → 自身 observer → observeCommits → watch                    │
├──────────────────────────────── Storage ───────────────────────────────┤
│ Memory · SQLite(Node / Durable Object) · JSONL · IndexedDB · Store     │
└────────────────────────────────────────────────────────────────────────┘
     ▲ models: pi-ai Models（金鑰在 host）     ▲ env: ExecutionEnv（本機 / pi-env 遠端）
```

| 元件 | 責任 | 來源 |
|---|---|---|
| `Session` | 一條 mutation line、四張表（conversations、entries、tasks、submissions）與 documents 的原子 commit、發佈 | `src/session/session.ts`、`src/session/transaction.ts` |
| `Storage` | 原子持久化一批寫入、配發全域 ID、cursor 掃描；**不**做語意檢查 | spec §10、`src/storage/*` |
| `Scheduler` | 序列化地保留 eligible task、在 line 外跑 handler、套用 step 規則、cascade abort、restarts 計數 | `src/harness/scheduler.ts`（2565 行，最大的檔案） |
| 內建 task | generation（請求模型、重試、分類）、tool（驗證、hook、執行、寫結果）、compaction | `src/harness/generation.ts`、`tool.ts`、`compaction.ts` |
| Registry | 本 process 安裝的 Extension；可熱替換，不存進 storage，conversation 只存名稱 | `src/harness/registry.ts` |
| `ExecutionEnv` | 工具碰檔案與 process 的唯一途徑 | `src/env/index.ts`（`FileSystem & Shell`） |

**為什麼 Session 與 Harness 分開？** Session 是純粹的「耐久狀態 + 發佈」核心，可以單獨用（`createSession()`，examples 00–04）；Harness 是在其上跑 agent 的機器。spec 甚至把 non-goal 寫成「Session-kernel semantic event journal」——kernel 不記事件，只記狀態。

---

## 3. Runtime 概念：conversation、task、document

| 概念 | 可變性 | 生命週期 | 典型內容 |
|---|---|---|---|
| **Conversation** | record 不可變 | 永久；可 fork、可被 task 擁有 | 一份 transcript 的範圍 |
| **Entry** | 不可變，ID 永不重用 | 永久 | `pi.user`、`pi.assistant`、`pi.tool-result`、`pi.system`、`pi.reset`、`pi.compaction`、自訂 kind |
| **Task** | record 整筆替換 | live → terminal；terminal 只留小收據 | 耐久狀態機：input、checkpoint、owner、abort 標記、memos |
| **Document** | Chord op／完整 base | 依 scope；task scope 的隨 task 退休 | 型別化 JSON 狀態，例如 `pi.live`、`pi.inbox` |
| **Submission** | 狀態轉換 | queued → placed → done／unanswered | 使用者輸入、寫入、continue；可用 `requestId` 去重 |

三個主要概念的分工是：**entry 記「發生了什麼」**（模型看得到的歷史）、**document 記「現在的狀態」**（UI 與控制要看的）、**task 記「還在做的事」**（可以接續的工作）。

### 3.1 Conversation 與 context 推導

- `parent`（fork 來源與 `at` entry）與 `owner`（擁有它的 task）是**兩條獨立的邊**：前者決定繼承哪些 entry 與歷史 document，後者決定 abort 與 idle 的走訪範圍（spec §2）。分開的理由：subagent 的對話不是誰的 fork，但要跟著擁有者被中止。
- 模型看到的 context 從最新的 `head` 標記（reset、compaction、handoff）開始；舊 entry 留在 storage。推導規則（spec §2.1）會把 tool result 移到它的 call 後面、**為沒有 result 的 call 合成錯誤結果**（fork 切點或中斷的尾端）、排除 `aborted`／`error`／`deferred` 的 assistant 訊息。
- system prompt 以 `pi.system` entry 的 section patch 與 `toolsAdded`／`toolsRemoved` 寫進 transcript，只送差異，保住 provider prompt cache（spec §7.4）。

### 3.2 Document

`defineDoc({ kind, version, scope, history: "latest" | "rewindable", fork: "initial" | "current" | "asOf", initial, checkpointWhen })`。值以 Chord delta 存，`checkpointWhen` 決定何時寫完整 base 以限制重播長度；版本變更必須寫 base（spec §3.5–3.6）。Session 把載入過的 document 留在記憶體當 tracker，閒置 `documentRetentionMs`（預設 10 分鐘）後逐出，**被 watch 的永不逐出**（spec §4）。

### 3.3 一次回答的全貌

```mermaid
flowchart LR
  S["submit(input)"] -->|admission commit| U[pi.user entry]
  U --> G1[pi.generation<br/>prepare→request]
  G1 -->|commit assistant + 建立 tool tasks + waiting| T1[pi.tool #1]
  G1 --> T2[pi.tool #2]
  T1 -->|commit pi.tool-result| W{generation<br/>tools phase}
  T2 --> W
  W -->|commit：建立下一個 generation，交接 pi.live.run| G2[pi.generation]
  G2 -->|commit answer + settle submission done| D[完成]
```

每個箭頭都是一次原子 commit。`pi.live.run` 記著目前負責這個 run 的 task 與它要回答的 submission；`run !== undefined` 就是「忙碌」的定義（spec §6）。

---

## 4. 儲存模型與 commit 協定

### 4.1 一條 mutation line

**問題**：agent 同時有串流、並行工具、使用者插話、背景壓縮在寫狀態，如何保證任何觀察者看到的都是一致、而且已落盤的狀態？

**解法**：整個 Session 只有一條 mutation line。commit callback（可以 async）從開始、準備、storage 結算到記憶體採用與發佈，都持有這條 line；模型、process、網路、人等外部效果一律在 line 外執行（不變量 4）。

Tx 的表格規則（spec §4）：

- 表格讀取必須在第一次表格寫入**之前**，否則丟 `ReadAfterWrite`；document 的讀寫不受限，且可讀到自己的寫入。
- 建立類方法直接回傳 ID／record，不需讀回。
- 理由 spec 沒有明說（未確認）；推測是讓 backend 只需處理「先讀已 commit 狀態、再一次寫一批」的單純模型。

### 4.2 `adopt(seq)`：持久化與發佈是同一步

```text
Storage.commit(writes, adopt, ctx)
  批次已耐久 → 同步呼叫 adopt(41)：
      trackers 採用 → telemetry 事件 → Session 自身 observer（views、task graph、scheduler、waits）
  microtask：observeCommits() 觀察者
  之後的 microtask：wait 的 continuation、abort listener、watch listener、onWake
Storage.commit() resolve → session.commit() resolve
```

不變量（spec §1、§4、§10）：

1. 一次 commit 對所有 record 與 document 寫入是原子的。
2. `adopt` 只在批次耐久後被呼叫一次，而且在下一次 commit 開始前；**記憶體永遠是 log 的完整前綴**。失敗於耐久之前的 commit 什麼都不發佈。
3. 已 adopt 之後 storage 才 reject：commit 仍算已發佈，Session 失敗。
4. `adopt` 不呼叫任何 Storage 方法、不丟例外；watch 的使用者 callback 是 microtask，line 不等它。

`Storage` 介面因此很「笨」：它信任 Session 給的語意，只負責原子性、全域 ID（`mintId()` 必須單調、跨 reopen）、不可變建立、document base／delta 一致性與回傳 detached 的值。

### 4.3 Deferred commit：唯一的「先顯示後落盤」

**問題**：串流 partial 與 bash 輸出每 100 ms 就要給 UI 看，若每次都是一個 storage transaction，32 條並行串流會把 SQLite 打爆。

**解法**：commit 可以標 `{ persistence: { kind: "deferred", withinMs } }`，但這只是**許可**：只有當它只改「既有、`history: "latest"`、`fork: "initial"` 的 conversation document」時才真的延後。被扣住的 op 在下列最早一個時機落盤：下一個讀或寫該 document 的正常 commit（op 排在它前面一起寫）、`withinMs` deadline、`close()`、tracker 被丟棄。

取捨寫在 CHANGELOG：SQLite 上 32 條串流的 storage transaction 少約 5.7 倍、長回答少 27 倍、CPU 少約四分之一；代價是 crash 最多丟掉約 1 秒的串流內容，且第一秒內就 crash 的嘗試可能沒有 aborted entry、用量也不記。spec 的 non-goal 明列：除了 deferred commit 之外，**沒有**「可見但未耐久」的發佈。

### 4.4 Backend

| Backend | 耐久性 | 備註 |
|---|---|---|
| Memory | 無 | 參考語意；刻意深拷貝，模擬序列化造成的所有權邊界（spec §11.1） |
| SQLite（Node） | WAL + `synchronous = NORMAL`：撐得過 process crash，斷電可能丟最後一筆 | 一個 SQL transaction = 一次 commit；可加 table prefix 與 host 共用 DB |
| SQLite（Durable Object） | commit 即 DO storage transaction | 同一 storage 物件的多個 Pi storage 共用操作佇列 |
| JSONL | 預設只保證 process crash；`fsync: true` 時先 flush sidecar 再寫 marker | `main.jsonl` + `doc-<id>.jsonl` + `task-<id>.jsonl`；整份歷史留在記憶體 |
| IndexedDB | 瀏覽器 | 需以 Web Lock 確保單一擁有者 |

JSONL 的發佈協定（spec §11.3）：先把完整 record 附加到每個受影響的 sidecar，再在 `main.jsonl` 附加**一個** commit marker，成功後才在記憶體發佈。恢復時移除撕裂的尾行、忽略沒有 marker 確認的 sidecar 尾段；已確認但缺資料視為損毀、拒絕開啟。

**單一擁有者**：「One process owns a storage at a time; there is no cross-process locking.」只負責顯示的 process 以 `readOnly: true` 開啟，什麼都不恢復、任何寫入都拒絕。

### 4.5 錯誤三原則（README「Errors」、spec §10.1）

1. **storage 錯誤終結 Harness**：之後所有呼叫回 `SessionFailed`，Harness 自行關閉，不重試；暫時性錯誤由 Storage 自己在方法內重試。因為 commit 原子，reopen 一定一致。
2. **無效的讀取只失敗那一次呼叫**（`StorageRequestError`），但 commit／`mintId` 的任何錯誤都致命。
3. **使用者程式碼只失敗自己的單元**：phase 丟例外 → task `faulted`；tool 丟例外 → 錯誤結果；hook 丟例外 → 回報並略過（`beforeTool` 則阻擋）。

---

## 5. Task：耐久狀態機

### 5.1 狀態與 phase

```mermaid
stateDiagram-v2
  [*] --> pending
  pending --> running: 保留（reservation，含 migrate）
  running --> running: commit 新 checkpoint（下一 phase）
  running --> waiting: 等其他 task（allSettled / failFast）
  running --> sleeping: sleepUntil(until)
  waiting --> running: on 全部 terminal
  sleeping --> running: 時鐘到 until
  running --> completing: 結果已定，但擁有的工作還沒結束
  running --> terminal
  completing --> terminal: 擁有的工作 drain 完
  running --> pending: open 時（crash 遺留），restarts+1
```

`defineTask({ name, version, initial, phases: { [phase]: handler }, abort, migrate })`。每個 phase handler 透過 `runtime.commit()` 回傳下一個狀態。Scheduler 在每個 phase 前，於 line 上套用 step 規則（spec §5.1）：已 terminal／waiting／sleeping 就停；Session 關閉中就停並保留 checkpoint；有 abort 標記就轉成 abort invocation；未捕捉例外寫 `faulted`；**checkpoint 有變**才跑下一個 phase；**checkpoint 沒變就 `faulted`**——沒有耐久的進度就不准再跑，避免空轉。

兩個刻意的限制：

- **phase 中途不能睡**：phase 在重啟後從頭重跑，所以等待之後的工作必須放到下一個 phase，所需資料放進 checkpoint。`sleepUntil()` 以結束 phase 的方式實作耐久睡眠。
- **effect sandwich**（spec §5.2）：`commit intent → 外部效果 → commit 結果`。重開時停在 intent phase 代表「效果可能已發生」，handler 必須安全重試、輪詢外部 handle，或記錄中斷。`memo(name, candidate)` 是 first-writer-wins 的小值，用來凍結隨機值、冪等鍵等。

```ts
prepare: (t, rt, c) => rt.commit(() => ({ status: "running", checkpoint: { phase: "charge", key: newKey() } }), c),
charge: async (t, rt, c) => {
  const receipt = await payments.charge(t.state.checkpoint.key); // 以 key 冪等
  await rt.commit(async (tx, cur) => ({ status: "terminal", outcome: { status: "completed", result: ... } }), c);
},
```

### 5.2 crash 與 close 的區別、restarts 計數

`Scheduler.open()`（`src/harness/scheduler.ts`）在一次 commit 內掃描所有 live task，把殘留的 `running` 寫回 `pending` 並把 `restarts` 加一。**close 不是 crash**：`close()` 會 join 所有 invocation，再把它們寫回 `pending` 而**不計數**。所以只有真正死掉、被驅逐、被重設的 process 才會留下 `running` record。

task 自己 commit 了不同的狀態（新 checkpoint、wait、sleep、outcome）就算有進度，計數歸零；同一個 checkpoint 再 commit、memo、document 寫入都不算。到達 `restartLimit` 時：

| task | 到達上限時 |
|---|---|
| `pi.tool` | 錯誤結果，diagnostic `restart_limit`（「interrupted 3 times in a row; it is not run again」） |
| `pi.compaction` | 失敗，記在 `pi.live.compactionFailure` |
| `pi.generation` | run 以 `runFailure: restart_limit` 結束；已回答的 run 則正常完成 |
| Extension 的 task | scheduler 直接 `faulted`，回報 `task_faulted` |

**為什麼每個在 crash 時 running 的 task 都計數，而不只算兇手？** process 不知道是誰殺了它；全部計數雖然會讓旁邊的長串流也一起結束，但保證 crash loop 一定收斂，而且 `onReport` 一定收到 `task_interrupted`，host 可以拿去接 circuit breaker。

### 5.3 結構化並行

task 與 conversation 形成一棵擁有樹（spec §5.5）：

- **Abort 向下流**：owner 的 abort 標記（或非 `completed` 的 held outcome）會在 scheduler 之後的 reconcile commit 中把下層工作全部標記；open 時再推導一次，crash 在中間也不遺失。
- **擁有的工作不會比 owner 活得久**：task 要結束時若下面還有工作，先記成 `completing`（結果已定、不再跑任何程式碼），等下面 drain 完才寫 `terminal`。
- **Abort 由下往上**：abort handler 在下層都 terminal 後才開始，所以每個 task 只需補償自己的效果，且看得到下層的最終結果。
- **background 是邊界**：`{ background: true }` 的 task 及其子樹不受 owner abort 影響、也不讓 owner 忙碌。
- **`abandonOnRestart`**：只在記憶體中被等待的 task（例如非 replay-safe 工具的巢狀呼叫），重啟後連同子樹一起以 `abortReason: "restart"` 中止。
- **wait-for 圖不得有環**：`waiting` 的 `on` 建立時就檢查環。

### 5.4 Registry 熱替換與遷移

每個 phase 開始時取一次 registry snapshot；執行中的 tool 用舊實作跑完，下一個 phase 才用新的。保留 task 時依 `TaskRecord.kind` 查定義：找不到 → `blocked: missing_task`；stored 版本較新 → `task_too_old`；較舊 → `migrate()`，失敗則 `migration_failed`。blocked 的 task 原地等，直到裝上合適的 Extension 或被中止。

---

## 6. Model turn 的耐久語意（`pi.generation`）

| phase | checkpoint 內容 | 做什麼 |
|---|---|---|
| `prepare` | `attempt`、`compacted?` | 渲染 section、檢查壓縮門檻、寫 `pi.system`，commit 進 `request` |
| `request` | **釘住** `model`、`thinkingLevel`、`streamOptions`、`cutoff` | 串流模型，分類結果 |
| `retry` | `until` | 耐久睡眠到退避結束，回 `prepare`（attempt+1） |
| `poll` | `handle`、`pollAt` | deferred provider：睡到 `pollAt` 再 `fetchDeferred` |
| `tools` | `assistant`、`tools`、`pending` | `waiting` 這一輪的 tool task |
| `finish`／`drain` | run 摘要、after-run task | `afterRun` hook 要求的收尾工作 |

`request` 相位的恢復規則是本 package 最關鍵的一段（spec §8.3、`generation.ts` 的 `interrupted()`）：

```ts
request: async (task, runtime, context) => {
  if (cutOffTooOften(task, runtime)) return endCutOff(runtime, task, context);
  // The host stopped while this request was in flight: a failed attempt, not a resend.
  if (task.restarts !== undefined) return interrupted(runtime, task.state.checkpoint, context);
  ...
```

- **crash 中斷的請求**：一次 commit 把已落盤的 partial 轉成 `stopReason: aborted` 的 `pi.assistant` entry；retry 政策允許就 `sleeping` 到退避時間（`pi.live.generation.retry` 顯示「The host stopped while the model was answering, on attempt N」），否則以 `runFailure: interrupted` 結束 run。
- **close 中斷的請求**：不計數，以同樣釘住的 model、thinking、stream options 與 `cutoff` 之前的訊息**重送**。
- **deferred 回應**：crash 時正在 fetch 的，下一次 attempt 是**再輪詢同一個 handle**，不重新請求；run 結束時 cancel 它。
- **為什麼 crash 要算一次失敗？** 若某個請求（例如回應巨大導致 OOM）每次都讓 process 死掉，無條件重送就是無限 crash loop；把它歸入一般 retry 預算，最壞也在 `maxRetries` 次後結束，再加 `restartLimit` 兜底（連「轉換 partial」本身都會 crash 的情況）。
- 分類：`stop`／`length` → 答案（可經 `onYield` 續跑）；`toolUse` → 同一個 commit 寫 assistant entry、建立 tool task、進入 `waiting`；context overflow → 建立 compaction 並等它，只恢復一次；可重試錯誤 → 睡到退避；其他 → 以 `model_error` 結束。
- 每個 conversation 有持久的 UUIDv7 `sessionId`（`pi.provider`），跨 reopen、重試、reset、壓縮不變，用於 provider 端 prompt cache 親和性。

---

## 7. Tool call 的耐久語意（`pi.tool`）

```mermaid
sequenceDiagram
  participant G as pi.generation
  participant T as pi.tool（phase: call）
  participant S as Session
  participant E as ExecutionEnv
  G->>S: commit assistant entry + 建立 tool task + waiting
  T->>T: 從 entry 讀 call → resolve → 驗證 → beforeTool → 再驗證
  T->>S: commit intent：{ phase: "execute", arguments, replay } + slot running
  T->>E: execute()（輸出以 deferred commit 進 pi.live）
  T->>T: afterTool
  T->>S: commit pi.tool-result entry + terminal
```

恢復時的分辨（spec §8.4、`tool.ts`）：

| crash 時停在 | 恢復行為 |
|---|---|
| `call` phase（intent 未寫） | 確定沒執行，從頭跑（含 `beforeTool`） |
| `execute` phase，存的與目前的 `replay` **都是** `"safe"` | 清掉上次的進度，以**存下的引數**重跑，不重跑 `beforeTool` |
| `execute` phase，其他情況 | 以已落盤的部分輸出寫 `interrupted` 錯誤結果（「may have partially run」），task `failed` |
| 被 cut off `restartLimit` 次 | `restart_limit` 錯誤結果，連 `afterTool` 都不跑（它可能就是兇手） |

設計重點：

- **intent 存 replay 政策**，而且恢復時要「存的 safe **且** 目前宣告也 safe」才重跑：目前的 `unsafe` 可以否決；目前的 `safe` 不能把存下的 `unsafe` 升級；解析不到的工具視為 `unsafe`。理由是 registry 可能在 crash 與 reopen 之間換了實作。
- **預設 `unsafe`**。內建的 `read`／`write`／`edit`／`bash` 都沒宣告 replay（即 unsafe）；`codemode` 與 `tool_search` 是 `safe`（`src/tools/`、`src/codemode/codemode.ts`、`src/tool-search/tool-search.ts`）。
- **冪等性是工具的責任**：「a replay-safe tool with external effects still needs its own idempotency」。需要穩定的隨機值、時間戳、可變設定都要先放進 memo、checkpoint 或 task input。subagent 範例以 `scanConversations({ ownerTaskId })` 找回既有的子對話、以 `requestId: subagent:${taskId}` 讓 submit 冪等，因此能宣告 `safe`。
- **`failed` 帶取消意圖**：中斷或丟例外的工具 task 會 cascade 中止它擁有的 conversation，因為已經沒有人監督它們。
- **巢狀呼叫**（`api.executeTool()`）各自是 tool task，以「在呼叫者中的序號」或自訂 `key` 為鍵；replay-safe 的呼叫者重跑時以相同順序呼叫，就會接回已做過的巢狀呼叫。**codemode** 更進一步：QuickJS 沙箱確定性執行（虛擬時鐘、固定亂數種子、UTC），每個交給腳本的結果先寫 journal，重跑時依序餵回；走了不同路徑、沙箱 fingerprint 或版本改變就以錯誤結束（spec §7.6）。
- 一輪工具預設並行；`toolExecution: "sequential"` 或任一工具 `executionMode: "sequential"` 時，checkpoint 的 `pending` 依序一個個建立 task。

---

## 8. API 形狀

```ts
const harness = await Harness.open(storage, { models, registry, settings, env, onWake }, context);
const root = await harness.root(context, { agent: { model } });
harness.resume();                                       // 開始排程，接續上一個 process 留下的工作
const sub = await root.submit({ type: "input", content, requestId, whenBusy: "steer" }, context);
const settled = await sub.wait(context);                // done | unanswered（含 reason）
const watch = await root.watch(context);                // 結構化 view：entries 視窗 + docs
await root.commit(async (tx) => { (await tx.doc(Todos, root.id)).items.push("x"); }, context);
```

| 層 | 主要入口 |
|---|---|
| 定義 | `defineExtension`、`defineTool`、`defineTask`、`defineDoc`、`hook(GenerationTask \| ToolTask \| CompactionTask, …)`、`section`、`wrapTool` |
| Harness | `open`、`root`、`createConversation`、`resume`、`wake`、`submission`、`abortTask`、`waitForTask`、`waitForIdle`、`inspect`、`usage`、`watchTaskGraph`、`observeConversation` |
| Conversation | `submit`、`commit`、`configure`、`agent`、`watch`、`context`、`entries`、`fork`、`reset`、`compact`、`abort` |
| Task／Tool runtime | `commit`、`memo`、`sleepUntil`、`outcomes`、`snapshot`、`env`、`executeTool`、`conversation(id)` |

約定：**每個 async 呼叫都帶 Chord `Context`**（取消與 telemetry span）；取消一個 wait 只取消那個 wait，不取消工作——要耐久地取消必須 commit abort 標記。UI 一律「渲染狀態」：1.x 移除了 `watchEvents()`，理由是渲染器應該從 conversation view 讀狀態，新資訊變成 view 上的欄位，而不是每個 client 都要學的新事件型別（`packages/durable/CHANGELOG.md`）。Hook 點固定：generation 的 `beforeRequest`／`afterResponse`／`onYield`／`afterTools`／`afterRun`，tool 的 `beforeTool`／`afterTool`，compaction 的 `beforeCompact`。

---

## 9. Worker 部署：Cloudflare Durable Object 與 workerd 測試

會被驅逐的 host（Durable Object）沒有常駐 timer，所以 Harness 提供 `onWake`：設定後它不自己掛 timer，而是在 `wake()` 改變時通知 host（`active`：有工作可跑或正在跑；`at`：最早的 sleep）。host 用 alarm 喚醒並呼叫 `resume()`。README 的範例規則是：

- 在任何可能開始工作的呼叫（submit、compact、abort、registry 變更）**之前**先設 alarm：「An early alarm is harmless, a missing one strands the work.」
- 工作進行中以 60 秒 heartbeat alarm 作為恢復保險；open 失敗也有 fallback alarm。
- 時鐘（`now`）與 timer（`setTimer`）可注入；sleep 的截止時間存在 `now` 上，所以共用 storage 的 process 必須共用同一時鐘。

`packages/durable/test-workers/` 用 `@cloudflare/vitest-plugin` 在 **workerd** 中執行（`vitest.config.ts` 註明「the Durable Object storage, alarms, and eviction are Cloudflare's own」）：

- `storage.test.ts`：在 DO SQLite 上跑共用的 `registerStorageConformance` 套件，並測 schema migration。
- `wake.test.ts`：sleep 跨越 eviction 由 alarm 喚醒；**串流中被 evict 的 turn 經 alarm 恢復，並以 charged attempt 重試**；同一 `requestId` 找回 eviction 前已 admitted 的 submission。
- `worker.ts`：模擬應用程式的 `TestSession extends DurableObject`，腳本化的 faux model 回應存在 storage，新 instance 可以接續腳本。

`npm test` 依序跑一般測試、`PI_DURABLE_DOCUMENT_RETENTION_MS=0` 再跑一次（強迫每次都從 storage 冷載 document）、`test:store`、`test:workers`。

---

## 10. pi-env：工具在遠端，worker／storage／credentials 留在本機

**問題**：想讓 agent 在 GPU 機或客戶機器上改檔、跑指令，但不想把 Harness、資料庫與 API 金鑰搬過去。

**解法**：只把 `ExecutionEnv` 遠端化。

```
本機                                             遠端機器
┌────────────────────────────┐   ssh (BatchMode,   ┌────────────────────────┐
│ Harness · Storage · Models │   無 forwarding)    │ pi-env serve --token T │
│ （金鑰只在這裡）              │ ───stdin/stdout───▶ │ Rust daemon            │
│ RemoteExecutionEnv         │   framed protocol   │ fs / exec / pty / watch│
│   └ Connection（lazy、重連）│ ◀────────────────── │ listFiles（ignore crate）│
└────────────────────────────┘                     └────────────────────────┘
```

### 10.1 部署與信任

- `connectSsh(target)` 偵測遠端系統，若缺 daemon 就上傳；binary **以 SHA-256 命名**（`pi-env-<sha前32字>`），每次啟動前都驗證雜湊，版本不會互撞（`src/ssh.ts`）。
- ssh 固定 `BatchMode=yes`、`ClearAllForwardings=yes`、`ForwardAgent=no`、`ControlMaster=no`，用應用程式自己的 known_hosts 與固定 `hostKeyAlias`；host key 由使用者經 `scanHostKey` 頻外比對後 `acceptHostKey`，**變更的 key 永不自動接受**。
- `sshConnection()` 可延遲連線：第一個操作才偵測、部署、連線；失敗就是那個操作的錯誤，下一個操作再試。

### 10.2 協定（`docs/protocol.md`）

- **同步**：shell 啟動檔可能先印東西，daemon 第一行輸出 `PI-ENV <token>`，client 丟掉之前的所有內容。
- **Frame**：`u32 length | u8 type | u32 id | u32 jsonLength | json | bytes`，big-endian，最大 16 MiB；型別 request／result／error／event／cancel／ping。檔案內容與輸出走 raw payload，不經 JSON。
- **流量優先序**：result、error、ping、watch event 排在指令輸出之前；超過 64 KiB 的 result 排在輸出之後；未送出的輸出超過 4 MiB 就讓指令慢下來（如同滿的 pipe）。慢速連線只延遲大量資料，不延遲回覆。
- **Liveness**：雙方每 5 秒 ping；daemon 30 秒沒收到任何位元組、stdin 結束或收到 SIGTERM／SIGINT／SIGHUP，就**殺掉所有它啟動的 process group 並退出**。斷線的 request 以 `{ code: "unknown", lost: true }` 失敗；`Connection` 註解：「for mutations their outcome is then unknown」。下一個 request 啟動新 daemon，舊 handle 不會誤送到新 daemon。
- `hello` 回報 `features`，舊 daemon 不支援 `listFiles` 時 client 回退到自己的走訪。

### 10.3 語意（`docs/semantics.md`）

參考語意是**遠端機器上的 `NodeExecutionEnv`**，只有錯誤訊息可以不同。分工：路徑解析、abort 檢查點、錯誤碼對應、`readFile` 解碼、分段寫入由 client 做；系統呼叫、process、spill 檔、行掃描、輸出解碼、檔案監看由 daemon 做（daemon 內是 durable `NodeFileWatcher` 的移植）。驗證方式：durable 的 env conformance 套件 + `test/differential.test.ts`（隨機操作序列與 durable 工具，對同一台機器上的 `NodeExecutionEnv` 比對結果）。

### 10.4 與 durable 耐久語意的接點

- `HarnessOptions.env({ conversationId, cwd, read })` 在**每次** tool 呼叫、section 渲染時建立環境，所以「每個 conversation 一台機器／一個容器」只要一個函式（example 28）。`ExecutionEnv.id` 相同代表看得到同一批檔案，`edit`／`write` 依 `id` + 路徑序列化同檔案的修改。
- 遠端指令跟 tool task 的耐久語意是正交的：連線中斷 → tool 收到錯誤；process crash → 內建工具是 `unsafe`，恢復後得到 `interrupted` 結果，而 daemon 會因 30 秒沉默殺掉孤兒指令，不會在無人監督下繼續改東西。
- 恢復時重建的環境用的是 conversation **目前**的 `cwd`，可能與第一次不同（spec §12 列為 footgun）。

---

## 11. 設計取捨摘要

| 取捨 | 選擇 | 代價 |
|---|---|---|
| 事件 vs 狀態 | 只存狀態（entry、task record、document），沒有 kernel 事件 journal | task record 整筆替換，無法從 log 重播中間狀態 |
| 可見性 | 先落盤再發佈；唯一例外是 latest document 的 deferred commit | crash 最多丟約 1 秒的串流／工具輸出 |
| crash 中的請求 | 算失敗嘗試 | 可能浪費一次本來會成功的請求 |
| crash loop | 所有當時 running 的 task 都計數，達 `restartLimit` 結束 | 無辜的旁鄰 task 也可能被結束 |
| 工具重跑 | 預設 unsafe；safe 需存的與目前宣告同時同意 | 大多數工具中斷就是 `interrupted`，交給模型決定 |
| storage 錯誤 | 一律致命，reopen 恢復 | host 必須監聽 `harness.closed` 自己重開 |
| 並行寫者 | 單一擁有者，無跨 process 鎖 | 部署方（DO、Web Lock）要自己保證 |

---

## 對照本框架

- **「先記錄再前進」相同，原子單位不同。** 本框架的耐久點是單一 `Store.Append(Step)`，一個事實一步，`State = fold(Path)`；pi-durable 的耐久點是一次 Session commit，可原子地同時寫 entry、task record、document 與 submission。本框架因此需要 6.1 那些「兩個 Step 之間 crash」的窗口規則（`End` 的註冊順序、`validate` 先寫提醒再寫 `EditContext`、`BeforeRun` 補寫），Pi 用多記錄 transaction 直接消掉這類窗口。若本框架未來需要「一次寫多步」，可考慮 Store 增加批次 Append，而不是再增加順序規則。
- **`ToolStarted` + `Replay` 是向 Pi 借來的，但 Pi 後來把它做得更嚴。** 本框架的 `Replay` 取自 pi-agent-core 的 `AgentTool.replay`；pi-durable 的 intent checkpoint 另外**存下當時的 replay 政策**，恢復時要「存的與目前的都 safe」才重跑。本框架的 `ToolStarted` 只記 CallID 與 Args，恢復時看目前註冊的 `ToolSpec.Replay`（`agent/exec.go`）；換版後把工具從 Never 改成 Safe，會讓 crash 前開始的 call 被重跑。把 Replay 一併寫進 `ToolStarted` 的成本很低，值得借鑑。
- **死在模型請求中：本框架重送，Pi 算一次失敗。** 本框架 Path 末端是 user 訊息或齊備的 tool result 時就再呼叫模型，沒有嘗試計數；同一個請求若每次都讓 process 死掉，就會無限循環。Pi 用 `restarts`（open 時對殘留的 `running` 加一、close 不加）分出 crash 與正常關閉，再交給 retry 預算與 `restartLimit`。本框架要做到同樣效果，需要把「被 crash 中斷的次數」放上 Path（例如 `Open` 恢復時寫一個 Custom Step），才不違反「狀態 = fold(Path)」；另一個互補做法是本框架已有的 LLM Proxy 冪等鍵（9.1），讓重送便宜，但它不解決 crash loop。
- **恢復正確性的驗證方式不同，兩者可以互補。** 本框架用 `sessiontest.CheckRecovery` 在每次 Append 後模擬 crash，要求最終 `Project` 與不中斷時相同（RecoveryEquivalence）；Pi 沒有對等的窮舉 crash 點測試，靠規範性 spec、大量 `*-recovery`／`*-restart` 測試、在 workerd 中真的 evict Durable Object，以及**共用的 storage／env conformance 套件**（`registerStorageConformance`、`registerEnvConformance`）。本框架的 memstore／filestore 目前各自測試，沒有共用的 Store conformance 套件；pi-env 對 `NodeExecutionEnv` 的 differential 測試也適合用在本框架 9.9 的各種 `Env` 實作。
- **Kernel 範圍刻意不同。** 本框架 Kernel 不排程、goroutine 只用於並行工具，sleep、背景工作、多對話由應用程式負責，子 Agent 是線性的 `Store.Child`。pi-durable 把排程器、耐久睡眠、結構化並行（abort 向下、完成向上、`completing`、background 邊界）、serverless 喚醒（`onWake`）都放進 runtime，換來的是 2500 行的 scheduler 與 6400 行的 spec。本框架以 `Suspend`/`Resume` 處理跨 process 的人工等待；Pi 的 `beforeTool` 只能同步阻擋，要等待則得由 task 的 `waiting`／`sleeping` 表達。
- **可見性：兩者都不讓 Observer 事件承擔耐久責任。** 本框架的 Observer 事件可能遺失，耐久事件須從 Step 衍生（6.4），串流 delta 不落盤；Pi 更進一步移除 `watchEvents()`，UI 只渲染已 commit 的狀態，串流 partial 以 deferred commit 進 `pi.live`，最多晚 1 秒落盤。本框架的 `Progress` 快照語意（取代而非增量）與 Pi「watch 合併 ops、超量改送整個 view」的方向一致。
- **遠端執行環境的分工相同，pi-env 多了現成的安全網。** 本框架 9.9 讓工具只依賴 `Env` 介面，並規定連線在指令開始後中斷時 wrap `ErrOutcomeUnknown`；pi-env 的 `lost: true`（「outcome is then unknown」）是同一個概念。值得借鑑的是 daemon 端的保證：沉默 30 秒就殺掉所有 process group、以 SHA-256 驗證後才啟動 binary、ssh 關閉所有 forwarding，這讓「worker 與金鑰留在本機」不只是部署建議，而是協定層的性質。
- 與 DeepSeek Harness 對比（[deepseek-harness-session.md](deepseek-harness-session.md)）：dsh 採 write-behind 批次寫入，再以 checkpoint policy 在「模型請求前、工具本體前、每個 pre-step」強制 flush；pi-durable 則是每次 commit 都同步落盤，只對可丟失的 progress document 開 deferred 的窗口，用的是同一個取捨的另一端。
