# DeepSeek Harness：Session 日誌與持久化

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 如何把 agent 的完整互動記錄成 **append-only 事件日誌**、從日誌推導模型 context，以及日誌如何耐久化、跨版本遷移、被讀取側消費。主要來源為 `docs/architecture.md`（Session log 節）、`docs/subsystems/{session,persistence,session-projection,session-query}.md`、`packages/core/session/README.md`、`packages/session/*/README.md` 與 `.agents/notes/`。

## 1. 元件與責任劃分

dsh 把「日誌本身」「耐久化」「排程何時落盤」「格式遷移」「讀取側模型」拆成不同 package，彼此只透過 Cordis 的 service 與事件相接。

| Package | 角色 | 責任 |
|---|---|---|
| `packages/core/session`（`dsh-session`） | 記憶體內的事件日誌與 `ctx.sessions`（`SessionStore`） | `Session` 類別、`SessionEventMap`、surface、`deriveMessages()`、fork、`session/event` / `session/flush` 事件；**不做 I/O** |
| `packages/session/session-persistence` | 抽象 seam：`ctx.sessionPersistence` | `SessionPersistence`（`create`/`open`/`stat`/`list`/`flush`）、`SessionHandle` 契約、錯誤類別、共用驗證、合約測試套件 |
| `packages/session/session-persistence-jsonl` | 唯一官方 provider | 每個 session 一個 JSONL（預設 Zstandard frame）、write-behind、跨 process 寫入 lease、generation 發佈 |
| `packages/session/session-checkpoint-policy` | 落盤時機政策 | 在模型請求前、top-level tool 執行前、每個 `agent/pre-step` 呼叫 `ctx.sessions.flush()` |
| `packages/session/session-format` | 格式函式庫 | header 分類、row 解碼、串接相鄰 migration stage |
| `packages/session/session-format-catalog` | 靜態格式目錄 | 組裝 v0 → 目前版本的 codec 與相鄰邊，模組初始化時檢查鏈無缺口 |
| `packages/session/session-format-vN-to-vN+1` | 單一遷移邊 | 每個 package 只負責一個 `vN → vN+1` |
| `packages/session/session-projection`（`ctx.sessionProjections`） | 讀取側 seam | 驅動各 domain 註冊的純 fold unit，提供 snapshot 與 change feed |
| `packages/session/session-projection-cache` | 投影 checkpoint | 把投影狀態持久化，冷讀不必重放整份日誌 |
| `packages/session-query/session-query`（`ctx.sessionQuery`） | 查詢 seam | live 優先的 list / read / trace / filter；全文檢索由 `session-query-sqlite` 提供 |

`packages/core/session/README.md` 的定位一句話概括：Session 只在記憶體中；耐久化是另外掛上的 plugin，訂閱 `session/event` 即可。

### 資料流總覽

```mermaid
flowchart LR
  subgraph Producer
    LOOP[AgentLoop / plugins]
  end
  LOOP -- "session.append(type, data, surfaceIntent)" --> S[Session<br/>append-only log]
  S -- "同步驗證：lossless JSON、surface、header 規則" --> S
  S -- "post-commit：session/event (emit)" --> W[JSONL backend<br/>write-behind 視窗]
  S -- session/event --> P[ctx.sessionProjections<br/>純 fold units]
  P --> PC[projection-cache]
  CP[checkpoint-policy] -- "ctx.sessions.flush()" --> F["session/flush（parallel）"]
  F --> W
  W -- "SessionHandle.append / flush" --> D[(session.vN.jsonl.zstd)]
  D -- "open(id,'read')" --> Q[ctx.sessionQuery<br/>冷讀 + 記憶體內補 closer]
  D -- "open(id,'write') + interruptedTurnClosers" --> R[agent-loop resume]
  S -- "deriveMessages()" --> M["模型請求 Message[]"]
```

## 2. 關鍵不變量一覽

| 不變量 | 內容 | 來源 |
|---|---|---|
| 日誌是唯一事實來源 | 模型歷史由日誌**推導**，不另存；replay 即重新推導 | `.agents/notes/implemented/architecture/2026-06-11-event-sourced-sessions.md` |
| seq 連續 | `seq = log.length`，從 0 起不得有洞，已提交事件永不改寫 | `docs/subsystems/session.md` |
| Lossless JSON | `Session.append` 以單趟 `snapshotJsonValue()` 驗證並複製；BigInt、`-0`、循環、Map/Date 等直接拒絕 | `packages/core/session/README.md` |
| Model-visible means logged | 任何進入模型請求的東西都必須能從日誌（及其引用的 content-addressed 物件）重建 | `docs/architecture.md`、`2026-07-05-reconstructable-requests.md` |
| Surface 是唯一推導路徑 | 只有帶 `surfaceOp` 的 surface 事件會成為 message；缺 marker 的 surface 事件視為無效，不當成隱式 append | `2026-06-18-session-surface.md` |
| Unknown 預設 required | 讀到不認識的事件類型就拒絕重建，除非信封帶 `ignorable: true` | `2026-08-10-session-log-version-mechanism.md` |
| 持久層不做語意修復 | 只回傳實體上有效的連續前綴；補 closer 是讀者（resume / query）的責任 | `docs/subsystems/persistence.md` |
| Flush 是唯一耐久承諾 | `append` resolve 只保證排序與同 instance 可見；只有 `flush` resolve 保證 crash 後仍在 | `packages/session/session-persistence/README.md` |
| 已發佈 generation 不可變 | 遷移永不移動、覆寫、刪除既有檔案，只發佈新的 `session.vN.jsonl` | `2026-08-31-released-session-format-migrations.md` |

## 3. Append-only `SessionEvent` log

### 3.1 事件信封

每筆 `SessionEvent` 是以 `type` 為判別的 union（`switch (event.type)` 可直接收窄 `data`）：

| 欄位 | 說明 |
|---|---|
| `type` | `SessionEventMap` 的 key |
| `seq` | `SessionSeq`（branded 非負安全整數），等於寫入當下的日誌長度 |
| `time` | epoch ms |
| `data` | payload，必須是 lossless JSON |
| `ignorable?: true` | 讀者不認識此類型時可安全略過；**缺省即 required** |
| `surfaceOp` / `sourceEventSeqs` | 只存在於 surface 事件；log-only 事件在型別層面禁止（`surfaceOp?: never`） |

位置有兩種 brand：`SessionSeq` 指「一筆存在的事件」，`SessionLogOffset` 指「間隙、前綴長度或讀取邊界」（可等於事件數）。`SessionSeqCursor` 另以 `-1` 表示「尚無事件」。brand 只存在於編譯期，序列化仍是普通數字。

### 3.2 Append 的語意

- **同步、不阻塞 I/O**：熱路徑不等磁碟，持久化 plugin 非同步緩衝（`packages/core/session/README.md`）。
- **先驗證後提交**：驗證失敗不改變日誌、推導狀態或事件 feed。驗證涵蓋 JSON、`request/header` 的 canonical 形式（禁止 `header.system`、空的 `tools: []` / `adapterDefaults: {}` 必須省略）、`tool/result.error` 只能搭配 `isError: true`、以及 surface 規則。
- **提交後通知**：`session/event` 是 post-commit、fire-and-forget；observer 失敗會被記錄並隔離，不會讓已提交的 append 失敗。
- **Merge-extensible**：plugin 以 declaration merging 擴充 `SessionEventMap`，因此 `switch` 不得用 `assertNever`，必須以 `default` 處理未知變體。

### 3.3 Store 生命週期：`prepare` / `enter` / `announce`

`ctx.sessions.create()` 是便利方法；agent-loop 用三段式把 session 生命週期折進自己的 effect：`prepare()` 建構但不入 store → `enter()` 安裝 publication hooks 並回傳 detach disposer → `announce()` 發出 `session/created`。拆開是為了讓 fiber 卸載時 session 與 agent **依序**拆除（否則 hooks 先被移除，loop 最後的 closing 事件會丟失），並讓同步 throw 的 `session/created` listener 能否決建立並 rollback；announce 完成前 session 為唯讀（`docs/subsystems/session.md` 的 `ctx.sessions` 節）。

## 4. `SessionEventMap` 詞彙

核心詞彙定義在 `packages/core/session/src/types.ts`；完整（含 plugin 合併）清單由 `docs/persistence-catalog.md` 生成。

| 事件 | 類別 | 意義與設計要點 |
|---|---|---|
| `turn/start` / `turn/end` | log-only | 一次 model-loop 執行；`turn/end` 帶 `TurnEndReason`。turn 可以沒有 step（被拒絕、空輸入、取消） |
| `step/start` / `step/end` | log-only | 一次模型呼叫加上它要求的工具執行 |
| `system/message` | surface | 渲染後的 system prompt；第一個是 surface node 0。prompt 變更時替換最新 system node 或（`in-history` route）追加 |
| `developer/message` | surface | 增量的 agent session 變更（例如工具新增/移除）；有新增時必須帶 `headerSeq` 指向定義 schema 的 `request/header` |
| `user/message` | surface | 人類 prompt、`agent.inject()` 的合成 context、goal 續行；以 `source` 區分，內容原樣投影 |
| `assistant/message` | surface | 一個 step 組裝後的 assistant 訊息，**內嵌**完整壓縮的 timed stream 與 `usage`；取消時以 `interrupted: true` 落下已送達前綴 |
| `assistant/attempt` | log-only | 達到 settlement 但未提交 surface 訊息的嘗試（失敗、重試、取消、stream error），保留 stream 不捏造歷史 |
| `tool/call` | log-only | 模型要求的呼叫，`arguments` 為未解析的原始 JSON 字串 |
| `tool/result` | surface | 模型可見的結果；可帶 `error`（不進模型）與工具私有 `meta`（必須是 JSON） |
| `request/header` | log-only | 下一個請求的完整 `EpochHeader`（config、`adapterDefaults`、工具 schema）；reason 為 `initial` / `resume` / `change` / `series` |
| `request/context` | log-only | route 中繼資料（provider、model、`contextWindow`、`systemPromptUpdate`），只在變動時記錄 |
| `session/end-seed` | log-only | 繼承/還原歷史與本 lifecycle 工作的分界（見第 7 節） |

Plugin 擴充的例子：compaction 的 `compaction/start` / `compaction/summary` / `compaction/end`、hook bridge 的 `hook/invoked` / `hook/result`、image-offload 的 `image/offload`、`llm/retry`。它們都不是 `SurfaceEventType`。實驗性 package 另有 `plugin:<owner>/<record>` 命名空間的 **plugin record**（`appendPluginRecord()`，固定 `ignorable: true`，只允許 `packages/experimental/` 呼叫，由 `verify-plugin-record-callers` 把關），不進 `SessionEventMap` 也不進 released schema。

### 4.1 `request/header` 與 `request/context` 為何分開

`EpochHeader` 是**請求重建契約**，以 `headerEquals` 逐欄比較。若把 capacity、`systemPromptUpdate` 這類 route 描述放進去，route 變動就會被誤判為請求 envelope 的 `change`，也會把 adapter 中繼資料拉進 loop 的重建邏輯（`docs/subsystems/session.md`）。因此 route 資訊另存 `request/context`，只供觀測與 prompt 更新模式判斷，不參與重建。

`request/header` 只在 loop instance 邊界（`initial`/`resume`）、envelope 變動（`change`）或新 request series 開始（`series`）時寫入完整 snapshot；同一 series 內的後續 step、重試、後續 turn 都繼承最新 snapshot。`foldRequestHeader(events)` 取最新一筆即可重建。代價是日誌隨 series 數成長，換取部分視窗渲染與精確重建（`packages/core/session/README.md`）。

### 4.2 為何內嵌 assistant stream

早期版本有獨立的 `assistant/chunk` 事件；v1→v2 遷移把它們折進對應的 `assistant/message`，未成功提交的另記 `assistant/attempt`（`packages/session/session-format-v1-to-v2/README.md`）。效果：每次模型嘗試只有**一筆**耐久 settlement，fork / resume / transcript / telemetry 都從它推導；即時 UI 的增量改由 process-local 的 `agent/assistant-stream` 提供。代價是 hard crash 發生在 settlement 前，該次 stream 不留任何耐久紀錄（`docs/architecture.md`）。

## 5. Surface：日誌上的有序投影

### 5.1 概念

Surface 是「會產生 LLM 訊息的事件 seq」的有序陣列，由事件上的 `surfaceOp` 維護。`SurfaceEventType` 目前為 `system/message`、`developer/message`、`user/message`、`assistant/message`、`tool/result`（`2026-06-18-session-surface.md` 寫的是四種，`developer/message` 為後來加入，見 `2026-09-17-developer-session-changes.md`）。

```ts
type SurfaceOp = 'append' | { op: 'replace'; startSeq: SessionSeq; endSeq: SessionSeq }
```

- `append`：加到尾端，一般路徑。
- `replace`：以新事件取代 surface 上 `startSeq..endSeq`（**含兩端**，依 surface 順序而非數值順序）的節點；`sourceEventSeqs` 必須涵蓋所有被遮蔽的節點。被遮蔽的事件仍留在日誌，只是不再出現在 surface。

```text
log:     0:sys  1:user  2:asst  3:call 4:result  5:asst  6:user  7:compaction/start ... 9:user(summary)
surface: [0, 1, 2, 4, 5, 6]
event 9: user/message, surfaceOp={op:'replace', startSeq:1, endSeq:5}, sourceEventSeqs=[1,2,4,5]
surface: [0, 9, 6]            ← 1,2,4,5 仍在 log，只是被 shadow
```

`SurfaceIntent` 是 `append()` 的第三個參數：surface 事件**必填**，log-only 事件在編譯期被拒絕；`assistant/message` 禁止 `sourceEventSeqs`（它的證據是內嵌 stream）。

### 5.2 驗證與保護規則

- 引用的 source seq 必須非空、唯一、較早、已知。
- replace 端點必須是目前 surface 上的節點；跨越載入視窗開頭的 replace 會失敗。
- **node 0 保護**：surface fold 拒絕任何覆蓋 node 0 `system/message` 的 replace，除非替換者本身是只覆蓋該節點的 `system/message`；之後的 system node 則可被 compaction 遮蔽。
- `tool/result` 的 replace 只能改寫恰好一個目前的 `tool/result`，且除 `content` 外所有欄位不變。

### 5.3 SurfaceManager 與 generation

每個 `Session` 擁有一個增量式 `SurfaceManager`：append 候選在提交前驗證、提交後增量推進，O(新事件)。對外以唯讀 `SessionSurface` 暴露 `nodes`、`replaceGeneration`（positional replace 次數）、`contentGeneration`（replace + plugin 訊息投影次數）。`2026-06-18-session-surface.md` 否決的替代方案：各 plugin 包裝 `agent/request` 改寫歷史（依賴 listener 順序、無耐久紀錄、每種新操作都要改核心 `deriveMessages()`）、半開區間（單節點替換用閉區間較自然）、鏈結節點 + seq map（多一種要驗證的表示）、dirty flag 全量重建（生命週期內 O(N²)）。

### 5.4 Request series 與 KV cache

Surface replace 或 plugin 訊息投影改變了既有內容，前綴不再穩定，因此下一個請求以 `startsSeries` 開始新的 **request series**，並寫一筆 reason 為 `series` 的 `request/header`（若同時 envelope 也變，則是 `change` + `startsSeries: true`）。`agent/pre-step` 的 enter decision 也可以主動宣告 `startsRequestSeries`（`docs/architecture.md` 的 Turn flow 節）。`packages/core/session/README.md` 的 Model Experience 一節明列：append 保留可重用前綴；replace 從第一個被遮蔽的訊息起讓 KV cache 失效，即使底層日誌仍是 append-only。

### 5.5 兩種投影：模型 surface 與人類 transcript

Surface 刻意遮蔽被摘要的區段，所以人類可讀的 transcript **不讀 surface**，而是讀日誌中以 append 進入的事件（`isAppendSurfaceEvent`，`packages/core/session/src/surface.ts`）。session-query 也以同一套 `foldSurface()` 把事件分類為 `current` / `shadowed` / `log-only`。

## 6. `deriveMessages()` 與「Model-visible means logged」

### 6.1 推導規則

`deriveMessages()` 沿 surface 走訪，對每個節點套用 `deriveEventMessage()`：`user/message` 原樣投影 `content`（不依 source 自動包裝，framing 由 producer 寫進內容）；`assistant/message` 帶 provider、model 與 adapter-private replay state，**空內容者略過**（max-tokens 截斷時仍須留事件保存 stream/usage）；`tool/result` 成為一等的 tool-role message；空的 `system/message` / `developer/message` 不產生訊息；`turn/*`、`step/*`、`assistant/attempt`、`llm/retry` 等結構事件不投影。

快取策略：純尾端成長 O(新節點)；`contentGeneration` 變動時重建。每次呼叫回傳新陣列，但其中的 `Message` 是共享且 **deep-frozen** 的，消費者無法經由投影改動日誌。`deriveEventMessage()` 公開，讓外部重建器以完全相同的規則投影前綴，不會與快取不一致。

### 6.2 原則：Model-visible means logged

`docs/architecture.md` 把它列為 Session log 的核心原則；`2026-07-05-reconstructable-requests.md` 的原始表述是「Model-visible ⟺ durably referenced」。動機是 provider prompt cache 的前綴穩定性，以及「日誌能重建模型實際看到的內容」，否則 cache 行為與 replay 等價性取決於剛好載入了哪些 plugin。落實方式：

| 模型可見輸入 | 記錄位置 |
|---|---|
| 對話訊息 | surface 事件 |
| system prompt | `system/message`（不在 header；`2026-09-02-system-prompt-as-surface-node.md`） |
| call config、工具 schema | `request/header` snapshot |
| 工具增減 | `developer/message` + `headerSeq`；`session.toolHistory()` 以歷史 header 解析定義，而非目前 registry |
| 改寫既有訊息內容 | plugin-owned message projection 事件 |

### 6.3 Plugin-owned message projections

需要**改變既有訊息內容**的 plugin（例如 image-offload 對既有訊息中的圖片做 offload）不能直接改事件，也不該用 replace 改變節點成員。做法（`2026-09-11-plugin-owned-message-projections.md`）：

1. 在 `SessionEventMap` 宣告事件並標 `@messageProjection`，以 `ctx.sessions.registerMessageProjection()` 註冊純函式 `project(event, context)`，回傳「原 seq → 新的不可變 message」。
2. Session 在**提交前**呼叫它驗證整個決策，提交後套用並推進 `contentGeneration`；節點成員與 message identity 不變。
3. 缺少 interpreter 時 append 與 restore 都拒絕；卸載已被使用的定義會阻擋後續快取讀取。離線讀者以 `foldSurface(events, projections)` 明確傳入定義（`session-format-catalog` 的 `./message-projections` 匯出官方定義）。

取捨：核心不需要認識任何 plugin 的內容語意，但 plugin 的定義變成「讀取該日誌的必要條件」，與 Model-visible means logged 一致——日誌 + 定義足以重建請求。

## 7. Turn、TurnEndReason、execution enclosure 與 end-seed

### 7.1 `TurnEndReason`

| kind | 誰產生 | 意義 |
|---|---|---|
| `completed` | loop | 正常結束 |
| `aborted` | loop | 取消；帶 `AgentCancelCause`（匯入舊紀錄時為 `{ kind: 'legacy' }`） |
| `blocked` | loop | 被阻擋（未確認細節） |
| `error` | loop | 結構化 `LlmFailure` |
| `max-tokens` | loop | 任一 step 撞到輸出上限即整個 turn 為此值，即使 plugin 之後續行 |
| `interrupted` | **僅** crash recovery | resume 或 session-query 為未關閉的 turn 補上 |
| `forked` | **僅** fork seed | fork 邊界上仍開啟的 turn |

`TurnEndReasonMap` 可合併擴充；ACP 的 `refusal` / `max_turn_requests` 刻意延後到有 producer 時才加（`packages/core/session/README.md`）。

### 7.2 Execution enclosure

一個 turn 包住的是**一次 model-loop 執行**，不是整份日誌。plugin 擁有的 log-only 事件可以出現在 `turn/end` 與下一個 `turn/start` 之間，消耗 seq 但不增加 turn 編號。這是一次簡化：過去 `appendOutOfBand()` 會把 turn 外的事件包進合成的 turn，導致 turn 數膨脹、為沒跑模型的工作產生執行結果、晚到的 metadata 寫入搶走下一個 turn 編號（`.agents/notes/implemented/simplification/2026-07-28-remove-synthetic-log-only-turns.md`）。現在：事件關係由宣告它的 plugin 決定，核心不因「沒有開啟的 turn」拒絕未知事件；需要耐久的 producer 自己 `await ctx.sessions.flush(session)`。

### 7.3 `session/end-seed`

問題（`.agents/notes/archived/architecture/2026-07-30-session-end-seed-log-boundary.md`）：擁有獨立 open/close bracket 的 plugin（如 `compaction/start … compaction/end`）讀到未配對的開頭時，「前一個 writer 在 compaction 途中死掉」與「compaction 正在進行」在位元組上完全相同。記憶體中的 `firstLiveSeq` 知道答案，但只讀儲存位元組的消費者看不到。

決策：在 constructor seed 之後寫入 log-only 的 `session/end-seed`，作為 `firstLiveSeq` 的耐久投影。

- `{ inherited: true }` 形式標記 fork 繼承前綴的切點；**最後一個** tagged marker 決定 `inheritedEventCount`（目前格式要求 `isSeeded` 為 true 時必須存在）。
- 一般 `{}` 形式標記 restore 的 lifecycle 邊界；若儲存的 seed 已以 marker 結尾則不重複寫入。
- 只有 `Session` constructor 與 `buildForkSeed` 可以建立它（`append` 不擋其他 writer，plugin 若亂寫會讓之前的所有 bracket 被誤判為 seed 歷史）。
- **核心只寫不讀**：bracket 的詞彙屬於 plugin，所以 crash repair 只關 turn/step/tool，從不關 `compaction/*`。它也不是其他 writer 的 liveness 訊號，容忍並行 writer 需要日誌以外的機制。
- 依人類活動排序 session 時要排除它，否則每個被打開過的 session 都會浮到頂端。

### 7.4 Fork 與 seed

`ctx.sessions.fork(source, boundary?, childSessionId?)` 以**含端點**的 seq 切出 live source 的前綴：

```text
parent:  [ ... e_k (boundary) | e_k+1 ... ]
child:   [ e_0 ... e_k ][ session/end-seed{inherited:true} ][ 合成 tool/result 錯誤 ][ step/end ][ turn/end{forked} ][ 子 session 自己的事件… ]
          └─ inheritedEventCount = k+1 ┘└──────────── child-owned ────────────────────────────┘
```

- 只關閉**開放中**的 step/turn；已關閉的 step 即使缺 result 也保持原樣。
- 合成結果區分 `TOOL_NOT_STARTED`（前綴中沒有 `tool/call`）與 `TOOL_OUTCOME_UNKNOWN`（有 call 無 result），並告訴模型只對唯讀/冪等操作重試（`packages/core/session/src/repair.ts`）。
- 子 session 是獨立的，不記錄來源關係（`parentSession` 只用於 subagent；`2026-10-23-independent-session-forks.md`）。
- 刻意不做 pi 式的 session tree：「No session tree beyond fork」列為延後項目。

## 8. Durability contract 與 `SessionPersistence`

### 8.1 契約

`docs/subsystems/session.md` 的 Durability contract 節與 seam README 合起來：

- 每筆事件無損持久化；每次 assistant 嘗試是一筆 `assistant/message` 或 `assistant/attempt`。
- `seq` 跨所有 settlement 與穿插事件保持連續；backend 可自選 batch 的實體框架，只要 `read()` 回傳完全相同的事件。
- 因為 `append` 在來源端強制 JSON 可序列化，`snapshotEvents()` 永遠等於 backend 能持久化的內容——壞事件在 append 處失敗，而不是之後的 flush。
- 加入帶非序列化資料、破壞核心巢狀結構或違反 owner 宣告關係的事件類型，即為磁碟格式的 breaking change。

### 8.2 Handle-based seam

`SessionPersistence` 只有五個 service 方法；所有讀寫都經由 per-session 的 `SessionHandle`：

| 介面 | 方法 | 要點 |
|---|---|---|
| `SessionPersistence` | `create(header)` | 建立並取得 write ownership；可延後實體化 |
| | `open(id, 'read' \| 'write')` | `read` 不取得擁有權；`write` 原子地宣告單一 writer，已有 owner 則 `SessionAlreadyOwnedError` |
| | `stat(id)` / `list()` | 只讀 header 與 `revision`（不透明 change token），不讀 body |
| | `flush()` | backend 層級屏障，逐一 flush 所有 write handle，失敗以 `AggregateError` 彙整 |
| `SessionHandle` | `read(offset?, length?)` | 有效的連續前綴，永不含 torn tail；同 handle 單調不倒退；回傳 `eventState`（`detached` / `shared-frozen`）讓消費者免複製採用 |
| | `append(events)` | 首筆 `seq` 必須等於 next-seq；best-effort |
| | `flush()` | 唯一的耐久承諾；也讓空 session 實體化可被列出 |
| | `close()` | 冪等、不可取消；write handle 會先排空再釋放擁有權 |

可見性與新鮮度：`create` resolve 後本 process 即可觀察；其他 process 只看得到已實體化者，crash 前從未實體化的 session「從未存在」。`append`/`flush` resolve 後，同一 backend instance 之後開始的任何讀取都至少看得到該前綴。

`SessionHeader`（version、id、`createdAt`、`cwd`、`parentSession`、`isSeeded`、`origin`、`delegationDepth`、`agentPreset`）**與日誌分開存放**，不屬於 `SessionEventMap`、不進 `deriveMessages()`。`delegationDepth` 與 `agentPreset` 要持久化是因為 resume 後若遞迴預算歸零或組合不同，會重放模型已無法操作的歷史。

### 8.3 設計演進與被否決的方案

舊 seam 有十二個方法，混合儲存、Session 建構與生命週期：共享 coordinator 事後「認領」任何發佈的 session、crash repair 埋在 `load` 裡、以樂觀 revision 迴圈代替擁有權（`2026-08-27-handle-based-session-persistence.md`）。新設計讓 **agent lifecycle 擁有 handle 取得**（agent-loop 是唯一生產發佈點），**backend 擁有事件驅動流程**（listener 只裝一次、依 id 路由），語意修復移出持久層。被否決的：分開的 typed read/write handle（seam 偏好單一型別 + 執行期拒絕，避免消費者型別加倍）；把 persistence 介面併入 `dsh-session`（`.agents/notes/rejected/simplification/2026-06-20-fold-session-persistence-interface.md`，獨立 Service Definition 才是乾淨的 seam 邊界）。

## 9. 寫入路徑：write-behind、`session/flush` 與 checkpoint policy

```mermaid
sequenceDiagram
  participant L as AgentLoop
  participant S as Session
  participant B as JSONL backend (handle buffer)
  participant CP as checkpoint-policy
  participant D as Disk
  L->>S: append(tool/call)
  S-->>B: session/event（同步複製進 buffer，啟動固定批次視窗）
  Note over B: 視窗到期 → handle.append(batch)
  L->>CP: tools/execute（top-level）
  CP->>S: ctx.sessions.flush(session)
  S->>B: session/flush（parallel，awaited）
  B->>D: 取消等待、排空、handle.flush() → fsync
  B-->>CP: resolved（失敗則 fail-closed，不執行工具）
  CP->>L: next() → 執行工具本體
```

- 第一個 pending 事件啟動**固定**批次視窗，後續事件加入但不重設期限；寫入中進來的事件形成下一批。視窗長度是內部排程政策，不開放設定。
- 背景寫入失敗：保留事件順序、暫停自動路徑、記 log；下一次明確 flush 重試並對呼叫者大聲失敗。
- `session/disposed` 做最終排空並關閉 handle；`close()` 本身也會排空，所以 root fiber 併發拆除時仍不遺失。
- `ctx.sessions.flush(session)` 是**唯一**的 flush 入口（store 擁有 carrier，避免各處自行 `ctx.parallel('session/flush')`）。

`session-checkpoint-policy` 是無狀態、無設定的 listener 組合，三個屏障：

| 屏障 | 掛點 | 防止 |
|---|---|---|
| 模型請求前 | 包裝 `llm/stream` | crash 後 replay 一個未持久化的請求 |
| top-level tool 本體前 | 包裝 `tools/execute`（在 pre-execute 政策之後） | 外部副作用發生時，對應 `tool/call` 尚未落盤 |
| 每個 `agent/pre-step` | listener | 上一步的 response 與 tool results 未落盤就推導下一個請求 |

失敗皆 fail-closed。取消落在 tool checkpoint flush 期間時回傳 `ABORTED_BEFORE_DISPATCH`。值得注意：早期決策是「每個 turn 結束 flush」（`2026-06-11-event-sourced-sessions.md`），現行 `turn/end` 文件明言 loop **不在** turn 邊界等待 flush，耐久性改由此 policy 以語意點控制。持久化與排程分屬兩個 plugin：沒掛 policy 也合法，只是批次視窗內的事件可能遺失。

## 10. Crash recovery

原則：**持久層回傳實體有效的日誌，語意修復是讀者的事。**

1. JSONL 讀取時丟棄不完整的最後一行；torn 的 Zstandard frame 只取完整解碼的紀錄。write handle 在第一次新 append 前截斷 torn bytes 並重寫回收的紀錄。已提交 frame 的 checksum/解壓/結構錯誤則視為 corruption。
2. 開放中的最後一個 turn **保留**，不截斷。
3. Resume（agent-loop）以 write handle 讀出日誌，計算 `interruptedTurnClosers()`：缺失的 tool result（`TOOL_NOT_STARTED` / `TOOL_OUTCOME_UNKNOWN`）、開放中的 `step/end`、`turn/end { kind: 'interrupted' }`，再以普通 batch 經同一 handle 寫入，之後才發佈 Session。
4. 因為修復只在 write ownership 下進行，與 live turn 競爭的 `open(id,'write')` 會被拒絕。
5. 唯讀觀察者（session-query）只在**記憶體中**補同樣的 closer，從不寫回。

被否決的替代方案：載入時直接截斷到上一個 `turn/end`（`.agents/notes/rejected/simplification/2026-06-20-truncate-interrupted-turns.md`）。否決理由是長任務中單一 turn 可能包含大量實際工作（多個 step、大量工具輸出），靜默丟棄比合成 closer 更糟。合成 closer 的代價——日誌中出現沒有工具真正產生的模型可見文字——被明確接受，並以風險導向的措辭（只對唯讀/冪等操作重試）降低誤用。

## 11. JSONL provider

`packages/session/session-persistence-jsonl/README.md`：

```text
<root>/
  --<normalized-cwd>--/        # 可讀的專案目錄（無 cwd 為 _no-cwd/）
    <encoded-id>/              # session 專屬目錄（id 單射跳脫，無 traversal/碰撞）
      session.jsonl.zstd       # v0
      session.v1.jsonl.zstd    # v1 … 之後為 session.vN.jsonl[.zstd]
      session.lock             # 寫入 lease（POSIX）
```

- `root` 必填，刻意不預設 `process.cwd()`（否則 session 檔會隨 cwd 散落）。`compression` 預設 `zstd`，`none` 時為純文字 JSONL。
- **延遲實體化**：`create` 不寫檔；首次 `append` 以 no-overwrite publish 寫入 header 與第一批並 `fsync`。之後每批 append 後 `fsync` 才 resolve；寫入失敗會 rollback 到原長度。
- 目前格式一筆事件一行；header 存 `isSeeded`，繼承切點由最後一個 tagged `session/end-seed` 推導。
- **跨 process 單一 writer**（`.agents/notes/implemented/feature/2026-08-31-cross-process-session-write-lease.md`）：POSIX 以 `flock(2)`、Windows 以具名 kernel semaphore。process 死亡時 kernel 自動釋放，沒有到期記帳。先實作的 TTL + rename 接管方案被替換，因為它是「迷你分散式演算法」，仍有一個續約週期的雙 writer 重疊；Windows byte-range lock 與 exclusive-open 都因副作用（讀者失敗、目錄無法刪除）被否決。
- `stat`/`list` 從 `fs.stat` 推導 best-effort revision 與 `sizeBytes`，並附 `location: { kind: 'jsonl', path }` 供診斷與匯出。

## 12. 格式版本與遷移鏈

### 12.1 版本機制

`SESSION_FORMAT_VERSION`（`packages/core/session/src/types.ts`，目前為 `4`）是唯一手動維護的 writer 版本。`2026-08-10-session-log-version-mechanism.md` 的決策：

- **單一遞增整數**，不分 major/minor：某一步能否自動升級取決於是否存在 upgrader，設計當下很難預知。
- **依方向的讀取規則**：同版本正常讀；較新 → 以 `SessionFormatUnsupportedError` 拒絕並指出原始檔路徑（與表示損毀的 `SessionPersistenceCorruptionError` 區分）；較舊 → 在記憶體跑完整相鄰鏈，來源 path、bytes、inode 不變。
- **詞彙成長靠 `ignorable` 而非升版**：事件詞彙取決於掛了哪些 plugin，單一整數描述不了。預設 required，因為忘了標記只會「過度拒絕」（不便），反過來則會「靜默恢復殘缺 session」（安全問題）。這之所以安全，是因為模型可見內容只經由 surface 事件與 `request/header`/`request/context` 的 fold 流入。
- 何時升版：既有判別機制無法防止不安全詮釋時（細則交給 `.agents/notes/implemented/process/2026-10-08-session-reader-compatibility-review.md`）。

`docs/session-format-status.md` 分開記錄 writer 常數、`latestFinalizedVersion`（已接受的相容基線，v4）與 `latestReleasedVersion`（v4，證據 tag `dsh-v0.2.0-rc.2`）。即使是 alpha/RC 發佈，也視為已承擔格式義務。

### 12.2 Read open 與 write open

```mermaid
flowchart TD
  O["open(id, access)"] --> SEL[選擇數值最高的 canonical generation]
  SEL -->|未來版本| REF[SessionFormatUnsupportedError]
  SEL -->|目前版本| FAST[快速路徑：直接 restore]
  SEL -->|歷史版本| PREP[串流解碼 → 相鄰 stage 鏈 → 目前版本邏輯事件<br/>（每 session 共用、revision-keyed）]
  PREP -->|read| RH[記憶體結果直接給 read handle，不發佈]
  PREP -->|write| ENC[分塊編碼到同目錄 temp → Worker Thread 驗證 → 重檢來源 revision → no-overwrite 發佈 session.vN.jsonl]
  ENC --> WH[回傳 write handle]
```

`stat`/`list` 只讀並翻譯最高 generation 的 header，回報 `formatStatus: 'current' | 'migration-required'`，從不觸發 body 讀取或遷移——避免一次格式升級把啟動變成全量掃描。

### 12.3 相鄰遷移鏈

每個 migration package 只做一步，由 `session-format-catalog` 靜態組裝；**profile 不能藉由掛 plugin 新增、移除或重排遷移邊**，同樣的位元組在任何 host 上得到相同結果。

| 邊 | 主要轉換（摘自各 README） |
|---|---|
| `session-format-v0-to-v1` | 版本 0→1；有限的舊式正規化（改名 `steering/message`、`compact/*`，補 `llm/retry.retryId`、`compactionId`）；拒絕所有未知 v0 類型，即使標 ignorable |
| `session-format-v1-to-v2` | 把 `assistant/chunk` 折進 `assistant/message`，未提交者成為 `assistant/attempt`；密集重排 seq 與所有同 session 引用；改由 `session/end-seed` 推導繼承切點 |
| `session-format-v2-to-v3` | system prompt 提升為訊息；重排本地引用；翻譯 PTC 與 preset 名稱；信封 canonical 化 |
| `session-format-v3-to-v4` | 提升 tool result、改名 message source、關閉有證據的 interrupted turn、補上父 session 的 subagent catalog 事實；未知 ignorable V3 事件改名進 `plugin:` 命名空間 |

**Stage API**（`2026-08-31-released-session-format-migrations.md`）：第一版的整份 artifact 遷移在一個 116 MB 的真實 session 上耗盡 16 GB 的 Node process（31 萬個 zstd frame 各自 async 解壓、每條邊都深拷貝+凍結、packed chunk 展開成約 914 萬事件）。改為同步、有狀態的串流 stage：

```text
JSONL record → physical row decoder → v0→v1 stage → v1→v2 stage → v2→v3 stage → v3→v4 stage → current collector
```

每個 artifact 建立新的 stage 實例；`emitEvent()` / `emitRun()` 同步輸出，一個輸入可產生 0..n 個輸出，沒有中間陣列；packed run 直到最後才展開。生產環境用 `{ recovery: 'recoverable', validation: 'transformed' }`，Worker 與 fixture 驗證用 `{ recovery: 'strict', validation: 'current' }`。

## 13. Persistence catalog 與 persistence-changes 流程

持久化型別的演進有一套**本機可驗證**的審查流程，不依賴 Git base branch 或網路（`docs/persistence-changes/README.md`、`docs/cookbook/reviewing-persistence-type-changes.md`）。

```mermaid
flowchart LR
  SRC[修改 SessionEventMap / SessionHeader 型別] --> GEN[gen-persistence-catalog<br/>正規化型別 + SHA-256 指紋]
  GEN --> VER{verify-persistence-changes}
  VER -->|指紋與歷史不符| REC[persistence-changes --record<br/>附中英相容性說明]
  REC --> CLS{分類器}
  CLS -->|既定 same-version| OK[生成 record + after schema]
  CLS -->|需相容性審查| DEC[必須明確 --decision same-version<br/>或 version-bump]
  DEC -->|version-bump| COOK[依 adding-a-session-format-version<br/>新增 vN→vN+1 邊]
```

- `docs/persistence-catalog.md` 與 `docs/persistence-schema.json` 由原始碼生成，涵蓋邏輯 header、JSONL header line、事件信封與每個事件；指紋不受註解、alias、欄位重排影響，但受欄位名、型別、optionality 影響。
- 每筆紀錄四個檔案：英文 acknowledgement（含機器宣告）、中文版、`i18n.yaml`、after schema。紀錄以 predecessor 串成鏈，驗證器拒絕缺漏、循環、分叉與 digest 不符。
- 相容性規則：新增 optional 欄位、required→optional、新增一般事件類型屬既定 same-version；改型別、刪除/改名、header 或信封變動需相容性審查。判準是讀者**實際行為**（舊讀者能保留意義、安全忽略或在執行前拒絕），型別差異本身不足以證明安全。
- 讀者以名稱拒絕的欄位宣告為 optional `never` 並標 `@persistenceReserved`（例如 `EpochHeader.system`），讓「禁止」也進入指紋。
- `finalized/vN.json` 鎖定已接受基線，已接受紀錄不可變；之後的 version-bump 必須有自己的 header 轉換，不能重用 3→4。
- 侷限：只涵蓋宣告的型別結構，不涵蓋執行期行為與 opaque payload 內部（`unknown`）。

## 14. 讀取側：session-projection 與 session-query

### 14.1 `ctx.sessionProjections`

由框架驅動、domain 只負責計算（`docs/subsystems/session-projection.md`）：

- 每個 unit 是 `ProjectionDefinition`：`init(header, inheritedEventCount)`、純同步 `apply(state, event)`、`stateSchema`、可選 `wire.view`、`stateVersion`。不關心的事件必須回傳**同一個參考**，`Object.is` 不變即零下游工作。
- Registry 只訂閱一次 `session/event`，對所有 unit 熱切 fold，維護 per-session per-unit 的 watermark cell；cell 延遲建立，晚註冊的 unit 會在首次接觸時從記憶體日誌 fold。
- `snapshot(session)` 完全同步，`asOfSeq` 讓 carrier 在同一 tick 讀取歷史頁與投影時對齊同一個 seq。change feed 只在 view 結果改變時觸發。
- 必須同步（async unit 會撕裂一致性切面）、state 必須是純 JSON（持久化 cache 的前提）。
- 強制 seam（`2026-08-19-session-projection-mandatory-seam.md`）：host state owner 以 required injection 取得 registry，缺失時明確失敗，不以預設值掩蓋。
- `session-projection-cache` 在建立、`turn/end`、dispose 三個必要點與節流 write-behind 寫入 checkpoint；checkpoint 可能過舊但**永不超前**已提交事件，`stateVersion` 變動即丟棄舊列；寫入失敗 fail-soft。Session 列表只讀 header 與 cache，從不開 body。

### 14.2 `ctx.sessionQuery`

- **Live 優先**：已知 live session 直接 snapshot，不碰持久層；否則以短命 read handle 完整讀取，讀完再檢查是否已轉為 live。
- 冷讀日誌若停在開放 turn，在記憶體補 `interruptedTurnClosers`，不寫回。
- 自有冷讀 cache，以 persistence instance + `stat().revision` 為 key，LRU 並以 observation lease 釘住；revision 只用於此，不參與 open/read/resume。
- 事件分類沿用 `foldSurface()`（`current` / `shadowed` / `log-only`），trace 區分 positional replacement 與 cited sources（含 `replacementChain`）。
- 精確讀取、過濾、trace 與 backend 無關；排序全文檢索由 `session-query-sqlite` 實作同一 service 的抽象方法。

## 15. 擴充點總結

| 想做的事 | 擴充點 |
|---|---|
| 新增持久化事件 / 實驗性狀態 | merge `SessionEventMap`（走 persistence-changes）/ `PluginRecordMap` + `appendPluginRecord()` |
| 改寫歷史 / 改寫既有訊息內容 | surface `replace` + `sourceEventSeqs` / `@messageProjection` + `registerMessageProjection()` |
| 換儲存媒介 / 落盤時機 | 實作 `SessionPersistence` 並通過 `runPersistenceContract`、`runLiveWritePathContract` / 替換 `session-checkpoint-policy` |
| client 衍生狀態 / 查詢 | `ctx.sessionProjections.register()` / `ctx.sessionQuery` backend |
| 格式 breaking change | 新增 `session-format-vN-to-vN+1` 並更新靜態 catalog（不可由 plugin 動態加入） |

## 對照本框架

- **日誌形狀**：dsh 是每個 session 一條線性、`seq` 連續的日誌，詞彙可由 plugin 合併擴充；本框架是 `ParentID` 構成的 Step 樹，Kernel 只讀 root→Head 的 Path，Step Kind 為封閉集合，擴充走 `Custom` / `CustomMessage`（4.4、4.6）。dsh 的 fork 是「複製前綴到新 session」並以 `session/end-seed` 標切點，刻意不做樹；本框架以 `Checkout` 在樹上分支，加上 content-addressed Step ID 讓相同內容合流，不需要 seed/closer 機制。
- **Context 投影**：dsh 的 surface（`surfaceOp: replace` + `sourceEventSeqs` 必須涵蓋被遮蔽節點，append 時驗證）對應本框架的 `Compaction(FirstKeptID)` 與 `ContextEdit`（7.2）。兩者都保留原始資料、只改投影；dsh 把「替換範圍」做成通用事件層原語，任何 producer 都能用，本框架則由 Kernel 對 `Compact` Command 檢查結構規則（`ErrPending`、`ErrStaleCompaction`、不切開 tool call/result）。dsh 的 plugin-owned message projection 若要借鑑，應先在第 10 章討論，不能直接新增 Step Kind。
- **Model-visible means logged**：與本框架原則 5、7（先記錄再前進、State = fold(Path)）及 `Loadout` Step（記錄「模型實際看到的」宣告差異）同一精神。dsh 每個 request series 寫完整 `request/header` snapshot，route 資訊另存 `request/context`、system prompt 作為 surface node；本框架記差異、system 為 Loadout 前綴。dsh 明確寫出「route 中繼資料不得進入重建契約，以免誤判 change」的取捨，值得在本框架擴充 `ModelInfo` 相關記錄時參考。
- **耐久點**：本框架 `Store.Append` 是唯一耐久點，非冪等工具執行前先寫 `ToolStarted`（6.1、6.4）；dsh 為了熱路徑不阻塞 I/O，採 write-behind + 明確 `session/flush` 屏障，再由獨立的 checkpoint policy 在模型請求前、工具本體前、pre-step 落盤。dsh 的效能較好，但正確性分散在兩個 plugin，沒掛 policy 就會變弱；本框架的同步 Append 較簡單，若日後 filestore 需要批次寫入，dsh「flush 失敗則 fail-closed、不執行工具」的規則可直接沿用。
- **Crash recovery**：兩者都拒絕截斷未完成的 turn。dsh 在 resume 時合成 closer（`TOOL_NOT_STARTED` / `TOOL_OUTCOME_UNKNOWN`、`turn/end{interrupted}`）寫回日誌，讓模型自己判斷是否重試；本框架依 Path 末端狀態接續，並以工具的 `ReplaySafe`/`ReplayNever` 決定重跑或記為 ambiguous（6.1），由工具宣告而非模型判斷，較保守也較可測（`sessiontest.CheckRecovery`）。dsh「持久層不做語意修復、唯讀觀察者只在記憶體補 closer」的分工與本框架 Store 只管 `Path`/`Append` 一致。
- **持久化 seam**：dsh 的 handle-based seam 處理了本框架 design.md 尚未規範的問題：跨 process 單一 writer（kernel lock）、延遲實體化、revision change token 給讀取側 cache。本框架以 Append 依 ID 冪等降低重複寫入的風險，但並發 writer 交錯仍需 Store 實作自行保證（design.md 未明文規定）。
- **格式版本**：dsh 有完整的格式版本、相鄰遷移鏈、型別指紋與 persistence-changes 審查；本框架 design.md 未定義 filestore 的格式版本或遷移策略。其中「未知事件預設 required、只有標 `ignorable` 才可略過」與「依方向拒絕（較新的格式明確要求升級）」成本低、價值高，值得在 Step Body 格式穩定前納入；整套 catalog/record 流程則屬於已有大量外部使用者後的負擔，目前不必採用。
- **讀取側投影**：dsh 的 `ctx.sessionProjections` 是全域 registry + 持久化 checkpoint；本框架禁止 Kernel 全域狀態與 registry，Extension 透過 `session.StateFrom(ctx)`、`State.Custom`、`State.ToolResults` 從 Path 純投影讀取。dsh「unit 必須同步、純 JSON、不相關事件回傳同一參考」的規則，可作為本框架應用層自建 read model 時的參考，不屬於 Kernel。
