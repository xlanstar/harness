# DeepSeek Harness：LLM 抽象與串流

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

dsh 的模型層是 `packages/llm/` 底下的一組 Cordis plugin。核心切分只有一句話：**邏輯合約 provider-neutral，adapter 擁有線路（wire）**（`packages/llm/llm/README.md` 的 Design philosophy）。`dsh-llm` 定義訊息、內容區塊與串流 chunk 的詞彙，以及一個以 provider route 為鍵的 adapter registry；各 adapter 只負責把自己的線路格式翻成這套詞彙。重試、計量、DeepSeek 專屬欄位都放在獨立套件。

主要來源：`docs/subsystems/llm-streaming.md`、`packages/llm/*/README.md`、`docs/deepseek-llm-api-wire-extensions.md`、`docs/subsystems/token-meter.md`，以及 `.agents/notes/` 中的相關決策紀錄。

---

## 1. 套件分工

| 套件 | 責任 | 不負責 |
|---|---|---|
| `packages/llm/llm`（`dsh-llm`） | `Message`／`ContentBlock`／`StreamChunk` 詞彙、`LlmRuntime`（`ctx.llm`）adapter registry、`prepareCall`、`llm/stream` waterfall、`BlockAssembler`、`LlmFailure`、檔案與圖片的請求投影 | provider 線路、重試執行、快取、rate limit |
| `packages/llm/llm-deepseek` | DeepSeek Messages（Anthropic 協定）傳輸函式庫：序列化、SSE 翻譯、Files API、圖片投影、模型 capability | 自己不註冊 route；由下兩者註冊 |
| `llm-deepseek-api-key`／`llm-deepseek-account` | 分別註冊 `deepseek-official`、`deepseek-account` route：認證、模型清單（listing）、model admission | 彼此不 fallback |
| `packages/llm/llm-pi-ai` | 以 `@earendil-works/pi-ai` 實作的多 provider adapter，含 OAuth 登入、gateway 宣告、端點探索 | DeepSeek 專屬擴充欄位 |
| `deepseek-llm-api-extensions` | `ctx.deepseekLlmApiExtensions`：`deepseek-official` 請求 body 的頂層附加欄位 registry | 欄位內容本身 |
| `plugin-package-inventory-deepseek`、`session/session-log-deepseek` | 兩個預設開啟的擴充欄位：`dsh_plugin_packages`、`dsh_session_log` | — |
| `packages/llm/llm-retry` | 在 `agent/request-error` 上執行 provider 擁有的重試策略 | 策略本身（在 adapter 設定上） |
| `packages/llm/token-meter` | 從 session log 重播出 token 壓力與 surface 定價 | 任何模型呼叫或 loop 決策 |
| `test-support/llm-replay`、`llm-mock-server` | 無金鑰的錄製重播，以及可腳本化的 Messages 相容 HTTP/SSE 錯誤伺服器 | — |

**雙 adapter 是刻意的設計驗證**（`.agents/notes/implemented/architecture/2026-06-13-twin-llm-adapters.md`）：只用一個 adapter 定義的「中立」詞彙會把那個 adapter 的特性變成事實規格。因此從一開始就用兩個內部結構不同的實作（直接 `fetch` 的 `llm-deepseek`、包函式庫的 `llm-pi-ai`）對同一份合約，規則是「**StreamChunk 詞彙無法同時表達兩邊的東西，就是核心詞彙的 bug**」。「usage 在 finish 之前」「兩種合法錯誤路徑」等約定都是這對雙胞胎逼出來的。

---

## 2. 對話詞彙：`Message` 與 `ContentBlock`

來源：`packages/llm/llm/src/types.ts`、`message.ts`、`content.ts`；說明在 `docs/subsystems/llm-streaming.md`。

- **內容區塊以 `ContentBlockMap` 宣告合併（declaration merging）擴充**：`text`、`reasoning`、`image`、`file`、`tool-call`、`tool-addition`、`tool-removal`。新增一種核心區塊必須同時有 adapter、UI、壓縮與 durable replay 支援。
- **tool result 是一級訊息**（`ToolResultMessage`，帶 `toolCallId`、`isError`），不是內容區塊。
- **`developer` 角色**承載工具變更：`ToolAdditionBlock`／`ToolRemovalBlock` 只允許出現在 developer 訊息，依 session 事件的 header 參照解析定義；送給哪個 route、送成什麼樣子，由 `projectToolUpdates` 依該 route 的 `toolUpdate` capability 決定。
- **來源（`MessageSourceMap`）是 merge-extensible 的 sum type**，各 producer 在自己的模組宣告 `kind`，沒有共用的 `plugin` 萬用值。`kind` 回答「誰產生的」，選用的 `form`（`instructions`／`catalog`／`snapshot`／`notice`／`relay`／`recall`）回答「這是哪種資訊」，兩軸刻意獨立，而且詞彙是**語意的、不是視覺的**。
- **assistant 訊息記錄產生它的 `provider` 與 `model`**，外加選用的 `replayState`：adapter 私有、lossless JSON 的重播資料（第 4 節）。
- **請求專用輸入**：`RequestUserInput` 是沒有 `id`／`source` 的 user 內容，給標題產生等一次性呼叫使用；寫入 Session 或交給 Agent 的仍必須是 durable `Message`。

**檔案與圖片在請求邊界投影，不改寫歷史**：

- `FileBlock` **永遠不會**送到任何 adapter。請求組裝把每個檔案（包括 tool result 中的）換成一行確定性的 handle 文字，指向儲存的唯讀副本，模型需要時再用檔案工具讀。`ctx.llm.fileRequestText(ref)` 對 token meter 暴露同一個投影。
- `ImageBlock` 只對宣告支援圖片的 route 投影成請求版本；純文字 route 得到穩定的逐圖 placeholder。已被 `image/offload` 決策選中的舊圖一律變成 placeholder 文字。超出 route 圖片預算時以 `IMAGE_OFFLOAD_REQUIRED` 失敗並指出要再卸載幾張最舊的圖，由 `dsh-compaction-image-offload` 記錄決策後重試，**絕不做未記錄的投影**。

---

## 3. 組裝完成的請求：`GenerateOptions` 與 `LlmCallConfig`

一次模型呼叫就是一個完整組裝的 `GenerateOptions`：`provider`、`model`、`reasoningEffort`、`messages`、`system`、`tools`、`toolHistory`、`temperature`、`maxTokens`、`stop`、`signal`、`sessionId`、`purpose`。

設計重點：

1. **`provider` 選 adapter，`model` 原樣交給 adapter**。早期以 model 名稱註冊 adapter，混淆了「哪個上游擁有請求」與「上游跑哪個模型」兩個決定，也無法讓 gateway 提供開放式模型目錄（`.agents/notes/implemented/architecture/2026-07-14-provider-routed-llm-adapters.md`）。
2. **loop 建的請求沒有 `system` 欄位**：system prompt 是衍生歷史中的 `system`-role 訊息（surface node 0 的 `system/message` 事件，以及 in-history route 之後附加的 system 節點）。`GenerateOptions.system` 只給一次性呼叫用。
3. **`sessionId`／`purpose`**（`'compaction' | 'session-title'`）是給 adapter 的 model-hidden 路由中繼資料，DeepSeek 把它們對應到 HTTP header（第 13 節）。
4. **loop 建的請求是 deep-frozen**，並帶 process-local 的 `markAgentLoopRequest` 身分，讓 `llm/stream` 觀察者分辨對話請求與另外記錄的輔助呼叫。listener 與 adapter 只能讀、不能改。
5. **詞彙只隨 producer 成長**：`prefill`、`strict`、`tool_choice`、`top_p` 等沒有 producer 的欄位都被移除或不加入（`.agents/notes/archived/simplification/2026-07-04-drop-inert-request-knobs.md`）；`stop` 在 pi-ai 上以 `UNSUPPORTED_OPTION` 拒絕，不默默丟棄。

`LlmCallConfig` 是 `GenerateOptions` 中的 provider、model、effort 與取樣純量，**是對話層級的已記錄狀態，不是每次呼叫的參數**：loop 從記錄的 header 建請求，而不是讓 listener 每次呼叫自由改寫。理由是：讓 listener 每次呼叫自由換模型，等於在沒有任何記錄的情況下放棄 provider cache（`.agents/notes/implemented/architecture/2026-07-05-reconstructable-requests.md`）。

---

## 4. `StreamChunk` 協定與 `BlockAssembler`

### 4.1 協定

`StreamChunk` 是**封閉**的 discriminated union，consumer 的 `switch` 以 `assertNever` 結尾，新增變體會在所有 consumer 編譯失敗：

```
block-start(index, blockType)
  text-delta | reasoning-delta | tool-call-delta(id, name?, argumentsDelta)   × N（以 index 關聯）
block-end(index, block)        ← 帶組好的完整 ContentBlock
...（多個 block 可交錯）
usage(TokenUsage)
finish(reason, replayState?)   ← 終止，之後不得再有任何 chunk
```

- **`block-end` 帶組好的區塊**，consumer 不必自己重組 delta；`index` 依首次出現順序分配。
- **`TokenUsage` 各欄互斥**：`inputTokens` 只算未命中快取的輸入，`cacheReadTokens`／`cacheWriteTokens` 分開，計費輸入是三者之和；`reasoningTokens` 已含在 `outputTokens` 內，只是明細。provider 把快取命中併入總數的（例如 DeepSeek 舊 Chat Completions 的 `prompt_tokens`）要扣回來。
- **`FinishReason` 是 merge-extensible**：`stop`、`tool-calls`、`max-tokens`、`aborted{failure}`、`error{failure}`。

### 4.2 Adapter 合約（`docs/subsystems/llm-streaming.md` 的 The adapter contract）

| 義務 | 理由 |
|---|---|
| `usage` 在 `finish` 前，`finish` 後什麼都不送 | provider 可能在尾端送只有 usage 的 chunk；做法是把兩者暫存到 provider 的串流結束標記才一起送出 |
| tool-call `arguments` 端到端都是原始 JSON 字串 | 回傳已解析物件的 provider（pi-ai）在 `block-end` 重新 stringify |
| 錯誤只有兩條合法路徑：從 `stream()` throw，或以 `finish{error|aborted}` 結束；兩者都用同一個 `LlmFailure` | 函式庫型 adapter 無法在串流中途 throw，直接 fetch 型則自然會 throw；consumer 兩種都要處理 |
| 一次 adapter 呼叫 = 一次 provider 嘗試，關閉函式庫重試 | 隱藏的 SDK 重試會與 agent 層重試相乘，且中間失敗不進 log |
| 傳輸層有 idle 上限（`streamIdleTimeoutMs` 預設 5 分鐘） | watchdog 只在 `next()` 等待中計時，逾時對應 `TIMEOUT`，先前的呼叫端取消仍為 `ABORTED` |
| context 超限一律以 `CONTEXT_WINDOW_EXCEEDED` 表達 | consumer 依碼分流，不讀 provider 文字 |
| `stop` 但沒有任何內容區塊 → `finish{error, EMPTY_RESPONSE}` | 空回覆不是成功；`llm-retry` 預設會重試它 |
| 每個 HTTP 請求都帶 `attributionHeaders()`（只有 `User-Agent`），且要有線路層測試證明 | 身分是公開的產品事實，不含 secret、路徑或 session id |
| `replayState` 由 adapter 擁有，但切分方式共用 | 見下 |

### 4.3 `ReplayEnvelope`：不透明內容、共用切分

成功的 `finish` 可以帶 `ReplayEnvelope { response, blocks? }`：`response` 是回應層級中繼資料（id、原生 stop reason），`blocks` 是**與已送出區塊一一對齊**的逐區塊中繼資料（例如 thinking signature）。harness 不讀內容，只認得「對齊」這個結構，因此組裝丟掉某個區塊時，可以同步丟掉同位置的 entry，記錄的中繼資料永遠描述記錄的內容（`.agents/notes/archived/bug-fix/2026-08-15-max-token-replay-state-alignment.md`）。

重播時 `LlmRuntime.forAdapter()` 只在**歷史 route 與目標 route 目前由同一個 adapter instance 擁有**時保留 `replayState`，否則剝掉、只留 provider-neutral 內容與 provider/model。能不能跨模型或跨 provider 還原由該 adapter 自己判斷；它讀不懂的 state 只會讓那則訊息降級成中立轉換並留下診斷，不會讓請求失敗。DeepSeek 的 envelope 是 `{ kind: 'deepseek-messages', version: 1, model }` 加上逐區塊的 `signature`（`packages/llm/llm-deepseek/src/replay.ts`），文字只存在 harness 的區塊裡，不重複保存。

### 4.4 `BlockAssembler` 與 compact stream

`BlockAssembler`（`packages/llm/llm/src/assembler.ts`）是**唯一**的 chunk → block 組裝實作。loop 一邊記錄原始 chunk，一邊把同一批 chunk 餵給它：

- 一次 keep/drop 決策同時涵蓋內容與中繼資料：`max-tokens` 結束時**丟掉所有 tool call**（截斷的 call 不能安全執行），並同步修剪 envelope。
- `interruptedBlocks()` 給被取消的串流：只保留含非空白內容的 text／reasoning，tool call 一律省略（中斷發生在 dispatch 之前，保留它就得捏造一個結果）。
- 容忍只有 delta 的協定；已被 `block-end` 關閉的 index 再收到 delta 就忽略，防止壞掉的 adapter 撐大記憶體。

`AssistantStreamAccumulator` 把同一區塊的連續 delta 壓成一筆帶 `time0` 與時間差陣列的 record，不合併 token 邊界、不丟任何終止或 usage 事實。這份 compact stream 嵌在 `assistant/message`（成功）或 `assistant/attempt`（失敗嘗試）事件裡；`expandAssistantStream()` 在 durable 邊界嚴格驗證並還原，遙測與計量則直接以 record 層級的 reader 單次掃描讀取（不 memoize：保留展開結果約是 compact 的十倍記憶體）。

---

## 5. `LlmAdapter` 與 `LlmRuntime`

### 5.1 Adapter 表面

`LlmAdapter` 是 abstract class，**唯一必須實作的是 `stream()`**，其他都有預設：

| 方法 | 預設 | 用途 |
|---|---|---|
| `stream(options)` | 必須實作 | 一次 provider 嘗試 |
| `providerInfo(provider)` | route 名稱 | 選單顯示 |
| `providerRetryPolicy(provider)` | `undefined` → normal 預設 | 註冊時擷取的重試策略 |
| `listModels(provider)` | 空清單 | **建議性**目錄；GUI 只能從中選 |
| `resolveModel(provider, model, signal?)` | 只回 identity | 正確性相關中繼資料：`context`、`defaultMaxTokens`、`reasoning`、`inputModalities`、`systemPromptUpdate`、`toolUpdate` |
| `prepareCall(provider, model, signal?)` | 包 `resolveModel` + `stream` | 把中繼資料與 dispatch 綁在同一個 adapter generation |
| `imageRequestPricing(provider, model)` | 無 | 同步、不得 I/O，token meter 每次量測都會呼叫 |
| `imageRequestTarget(provider, model, image)` | 保留原圖 | 會縮圖的 adapter 必須覆寫 |

**目錄與 capability 刻意分開**：`listModels` 只驅動選單與診斷，從不拒絕請求（DeepSeek 會把任意 model id 轉送到私有端點）；`resolveModel` 才是權威，由服務該 route 的 adapter 回答。

### 5.2 Registry

- `registerAdapter(providers, adapter)` **all-or-nothing**：任一 route 重複就整批以 `DUPLICATE_ADAPTER` 失敗；以 Cordis effect 註冊，隨 fiber 釋放（HMR 安全）。每個 route 只有一個擁有者，同時掛 `llm-deepseek` 與 pi-ai 的 `deepseek` route 是設定錯誤，而不是靠順序決定。
- 回傳的 handle 帶 `replace(providers)`：在同一個同步區段內原子替換 route 集合，請求看不到空窗。DeepSeek plugin 在 retry policy 改變時就用它原地重新註冊（`packages/llm/llm-deepseek/src/host.ts`）。
- `registerConfigurableProviders()` 宣告「**可以**被設定啟用」的 route（含 `settingsNs`、`defaultBaseURL`、`nativeAuth`、`declared`），讓設定介面在 route 註冊前就能列出休眠的 provider。
- 拓撲變化發 `llm/adapters-updated`（無 payload，consumer 重讀 registry）；目錄變化發 `llm/models-updated(provider)`。

### 5.3 失敗正規化邊界

`.agents/notes/implemented/architecture/2026-07-29-terminal-llm-stream-failures.md` 把 `LlmRuntime` 定為「一次 adapter 嘗試」的正規化邊界：

```
llm/stream listeners（middleware）──► adapterStream()  ← 只 catch：adapter 選擇、同步 dispatch、
        ▲ 例外照常 throw                │                  iterator 建立、iterator.next()
        │                              ▼
  consumer / logging / assembly    throw → LlmFailure → finish{aborted|error}
```

- catch 區塊在每次 `yield` 之前結束，所以 middleware、巢狀呼叫、consumer、記錄與組裝的錯誤**仍然 throw**，被視為缺陷或生命週期失敗，不會進入模型請求的復原流程。
- 換來的是 consumer 只處理一種失敗表示（終止 chunk），不再需要「哪個陳述式 throw 了」的 sidecar 判斷；代價是失去原始 thrown 物件的身分，只保留 detached facts。
- `LlmFailure`：`message`、`code`（穩定的中立碼）、`status`、`providerRetryAfterMs`（provider 要求的延遲，**不是**重試決策）、`requestId`、`offloadImages`。常見碼：`NO_ADAPTER`、`MISSING_CREDENTIAL`、`INVALID_CREDENTIAL`、`AUTH`、`RATE_LIMIT`、`QUOTA`／`ACCOUNT_QUOTA`、`CONTEXT_WINDOW_EXCEEDED`、`EMPTY_RESPONSE`、`TIMEOUT`、`TRANSPORT`、`MALFORMED_RESPONSE`、`IMAGE_OFFLOAD_REQUIRED`。

---

## 6. `prepareCall`：把 capability、config 與 adapter generation 綁在一起

問題：adapter 設定是動態的（HMR、設定頁即時修改），「先問 capability、記錄 header、再 dispatch」若跨越 `await`，可能把**一代** adapter 的圖片能力與**另一代**的端點拼在一起。

```mermaid
sequenceDiagram
  participant L as AgentLoop
  participant R as LlmRuntime
  participant A as Adapter（registration 擷取）
  L->>R: prepareCall(config, signal, configure?)
  R->>R: registration(provider)（擷取一次）
  R->>A: adapter.prepareCall(provider, model)
  A-->>R: { model: LlmResolvedModelInfo, stream }
  R->>R: configure(frozen controls, frozen modelInfo)（純函式、同步）
  R->>R: 驗證 effort（不 clamp）、補 adapter 預設、標 adapterDefaults
  R-->>L: PreparedLlmCall（frozen config、retryPolicy、context、capabilities、stream）
  L->>L: 依 capability 調和 system prompt、記錄 request/header 與 request/context
  L->>R: prepared.stream(frozenOptions)（只能一次；config 不符 → INVALID_PREPARED_CALL）
```

重點：

- **`ConfigureCall` 是同步純函式**，收到 deep-frozen 的 controls 與 model 中繼資料，可以組合（例如「選最低 effort」接「設輸出上限」）。它在預設值套用**之前**執行，回傳的 controls 不能改 route。
- **`adapterDefaults`** 標出哪些欄位（`reasoningEffort`、`maxTokens`）是 adapter 補的，而不是呼叫者提的。loop 在 waterfall 前移除這些標記值，讓每次準備都套用**當下**的 route 預設，而明確設定的值保留。
- **prepared call 是 one-shot**，而且攜帶自己的 `retryPolicy`；完全由 `llm/stream` middleware 服務的 route 沒有 registration，因此也沒有策略。
- 直接呼叫 `ctx.llm.stream()` 的路徑沒有 `prepareCall`，但在 terminal continuation 內同樣先擷取 registration 再 await `prepareCall`，所以也無法繞過 effort 驗證與輸出上限預設（`resolveCallConfig()` 是不綁 dispatch 的查詢版本）。

---

## 7. `llm/stream` waterfall 與最終 adapter 邊界

`llm/stream` 是包住每次串流呼叫的 waterfall（重試、重播、路由），listener 可以呼叫 `next()`，也可以自己 yield chunk 短路。關鍵在於 **adapter 查找發生在 waterfall 的 terminal continuation**（`packages/llm/llm/src/index.ts` 的 `adapterStream`），所以 middleware 可以服務沒有註冊 adapter 的 route（`llm-replay` 的 catch-all 模式就是這樣）。

terminal continuation 內的投影順序：

1. 若未 prepared：擷取 registration、`adapter.prepareCall`、解析 config。
2. 物化 adapter 預設（frozen 輸入產出 frozen 結果）。
3. `projectFilesToText`：所有 `FileBlock` → handle 文字。
4. route 不收圖時 `projectImagesForTextModel`。
5. `projectToolUpdates`：依 route 的 `toolUpdate` 把 developer 工具變更投影成延遲宣告或完整清單。
6. `forAdapter`：剝掉其他 adapter 擁有的 `replayState`。
7. `dispatch` → 迭代，錯誤轉成終止 chunk。

注意 AgentLoop 在外層 waterfall 回傳 stream handle 時就視為「嘗試已發出」；這**不證明**惰性的 terminal adapter 已建構或已開始 I/O（`docs/subsystems/llm-streaming.md`）。

---

## 8. `request/header` 與 `request/context`：可重建的請求

核心原則（`.agents/notes/implemented/architecture/2026-07-05-reconstructable-requests.md`）：**Model-visible ⟺ durably referenced**。持有 log、其參照的內容定址物件與固定的程式版本，就能逐位元組重建每個 loop 請求。prefix cache 穩定性是推論 #1：append-only log 經逐節點純函式投影，只要 header 不變，請求自然是前一個請求的 append-extension，「穩定是湧現的，不是管理出來的」。

**`request/header`（`EpochHeader`）**記錄非歷史的請求狀態：`config`、`adapterDefaults`、`tools`。system prompt **不在** header 裡（它是 surface 節點）。完整快照的 reason：

| reason | 時機 |
|---|---|
| `initial`／`resume` | 每個 loop instance 邊界 |
| `change` | envelope 改變（可帶 `startsSeries: true`） |
| `series` | envelope 未變，但開始新的 **request series** |

**Request series** 是「模型訊息序列」的單位：`agent/pre-step` 決策宣告 `startsRequestSeries`，或 surface 的 replace generation 自上次請求後變動（壓縮、prune、image offload），就開新 series。同一 series 內的 Turn、Step 與重試沿用最新快照，不再寫 header。series 起點會影響 system prompt 與工具宣告的處理（第 9 節）。

**`request/context`** 記錄請求解析到的 route 的中繼資料：`provider`、`model`、`contextWindow`、`systemPromptUpdate`，只在與上一筆不同時附加。它**刻意不放進 `EpochHeader`**：header 是以 `headerEquals` 逐欄比較的重建合約，容量與更新模式描述的是 route、不是請求輸入，放進去會讓 route 變更偽裝成 envelope `change`，也會把 adapter 中繼資料拉進重建不變量（`docs/subsystems/session.md`、`.agents/notes/implemented/architecture/2026-07-29-projected-token-usage-and-request-context.md`）。沒宣告容量的 route 記成缺欄位，以清除前一個 route 的分母。

> 文件差異：`docs/subsystems/session.md` 寫 loop 讀 `request/context` 的 `systemPromptUpdate` 決定 prompt 處理；`packages/core/agent-loop/README.md` 與 in-history 決策紀錄則明說 admission 讀的是實際 `prepareCall()` 結果，「不是前一筆 `request/context`」。以程式碼為準應為後者（未逐行確認）。

---

## 9. Prompt cache 的設計

dsh 不送顯式的 cache 標記（`ToolSchema`／區塊上的 `cache` hint 因沒有 producer 被移除，`packages/llm/llm/README.md` Known Limitations），而是靠**請求前綴的位元組穩定性**讓 provider 自動前綴快取命中。每個套件 README 都有 "KV Cache effect" 小節，說明自己對前綴的影響，算是流程上的合約。

| 機制 | 做法 | 來源 |
|---|---|---|
| 可重建請求 | 前綴只因記錄的事件改變；header 不變即 append-extension | reconstructable-requests 決策 |
| in-history system prompt | route 宣告 `systemPromptUpdate: 'in-history'` 時，prompt 變更在同一 series 內**附加**為新的 system 訊息，而不是改寫 message 0 | `.agents/notes/implemented/feature/2026-09-02-in-history-system-prompt-replacement.md` |
| 不支援的 route | 把 prompt 合併回第一個 system 節點（逐節點記錄空替換），從第一個變動 token 起 cache miss | 同上 |
| series 起點且 prompt 未變 | 不動任何 system 節點（修正過一次把相同文字搬回 node 0、導致 0.16% 命中率的 bug） | `.agents/notes/implemented/bug-fix/2026-10-22-series-start-unchanged-prompt-prefix.md` |
| 工具更新 | route 宣告 `toolUpdate: 'addition-only' | 'in-history'` 時，新增工具以 developer 區塊延遲宣告（DeepSeek 送 `tool_addition`／`tool_removal` 加 beta header）；不支援的 route 每次送完整清單 | `packages/llm/llm/README.md` |
| 圖片卸載 | 階梯式 high-watermark：超出預算時一次移除一批最舊的圖（位元組或張數 quantum），避免每加一張新圖就改寫舊前綴；卸載不可逆，之後前綴穩定 | `packages/llm/llm-deepseek/README.md` |
| 確定性圖片位元組 | 請求圖片版本是確定的；但執行環境路徑改變、Files id 更新、Files→base64 fallback 仍會破壞前綴 | 同上 |
| effort 物化 | 補 adapter 預設不改變組裝好的前綴 | `packages/llm/llm/README.md` |
| 重試 | 重建的請求保留先前前綴；`llm/retry` 是 non-surface 事件，不影響快取身分 | `packages/llm/llm-retry/README.md` |

驗證方式也值得一提：with-key e2e 要求第一個請求之後 cache-read token 為正，正式環境以每步 usage 的 cache-read 下降作為 header 變更或壓縮的訊號。

---

## 10. Reasoning effort

`.agents/notes/archived/architecture/2026-07-24-adapter-owned-reasoning-effort-capabilities.md`：

- 核心只定義**不透明的 branded `ReasoningEffortId`**，不列舉值。每個 exact model 由 adapter 回報 `reasoning.efforts`（由低到高排序的選擇控制，不代表 token、成本或延遲）與選用的 `defaultEffort`。
- **不 clamp、不 alias**：明確或設定的 effort 不在清單中，就在任何 provider I/O 之前以錯誤拒絕。理由：靜默替換會讓使用者選的控制與記錄的請求意圖不一致，並掩蓋過期的部署設定。
- 被拒絕的替代方案：把 pi-ai 的 `ThinkingLevel` union 放進核心（那是 adapter 實作細節）、不帶型別的 provider options（loop 無法驗證或放進 header）、移除 `off`（可選詞彙屬於模型 capability）。
- DeepSeek：`off`／`low`／`high`／`max`，`off` 對應 `thinking.type: disabled`，其餘對應 `output_config.effort`；部署設 `thinking: disabled` 時只公告 `off`。pi-ai：`reasoningEfforts` 的 key 是選項、value 是線路拼法（可為 gateway 改名）；選 `off` 不保證真的關閉推理（某些協定以省略欄位表示）。

---

## 11. Model selection、目錄與探索

- **Session model selection**：`agent.model.select({ provider, model, reasoningEffort? })` 為「下一個尚未開始準備的 step」指定完整選擇，記成 `model/selection` 事件；loop 在 prompt 組裝前擷取一次，同一步的重試沿用。`agent/request` 已 deprecated，不能再改 provider、model 或 effort（`docs/upgrade-guide/v0.2.1-alpha.4/session-model-selection/guide.md`）。為什麼在組裝前固定：prompt 變數（例如 `{{model}}`）與請求路由必須一致。
- **部署預設**：`dsh-agent-default-model` 提供新 Agent 的預設 provider/model/effort，是即時 Config。
- **建議性目錄**：`listModels` 可帶 provider 撰寫的 `badge`（只是顯示資料，`resolveModelInfo` 省略、請求不帶）。選擇必須帶完整 provider/model 對，因為同一個 model id 可能出現在多個 route。
- **端點探索**：`registerModelDiscovery(settingsNs, discover)`／`discoverModels()` 給「還在草稿中」的 provider 使用。請求直接帶 endpoint 與一次性的 credential（harness 不儲存），回覆是**候選**，不是必須服務的目錄；以 `settingsNs` 為鍵，因為新增中的 provider 還沒有 route 名稱。
- **DeepSeek 官方 listing**：API-key route 在 `models` 為內建值且端點為官方時，改用 `GET /models` 的結果。快取以 endpoint 加金鑰的 SHA-256 為鍵，預設每 10 分鐘自動更新，失敗時保留上一份。listing 可宣告 `client_requirements["deepseek-harness"].min_version`，目前版本不足的模型在 I/O 前以 `CLIENT_UPGRADE_REQUIRED` 拒絕，讓服務端能分階段推出模型。

---

## 12. Adapters

### 12.1 `llm-deepseek`（直接 fetch）

- **只用 Messages 協定**（`https://api.deepseek.com/anthropic`）：官方 route 需要的 thinking replay、圖片上傳與 in-history 更新都在 Messages 上，保留第二套傳輸只會重複序列化器與測試矩陣（`.agents/notes/archived/simplification/2026-09-19-deepseek-messages-only.md`）。SSE 分幀交給 `eventsource-parser`。
- **一個傳輸函式庫、兩個 provider plugin**：`registerDeepSeekProvider()` 注入 `options`、`resolveAuth`、`discoverModels`、`connect`（在模型查找與 prepared call 之前完成 catalog 載入等 provider 自己的工作）、`admit`（在 I/O 前拒絕模型）。設定以 thunk 在每次操作時重讀，進行中的串流保留開始時的 snapshot；**只有 retry policy 是在註冊時擷取**，改變時以 `replace` 原地重註冊。
- **請求流程**（`src/adapter.ts`）：確定性圖片版本 → 優先上傳 Files 並用 file id（singleflight、依 endpoint 與認證 header 的 hash 隔離、到期前更新）→ 失敗則**整個請求**改成 inline base64（同一請求不混用）→ 序列化 → 準備擴充欄位 → `fetch`（`redirect: 'error'`，避免 credential 跟著 redirect 外洩）→ 2xx 後 `accept()` 擴充交易 → 翻譯 SSE。provider 回報 stale file 時允許一次替代請求。
- `translate.ts` 把 `cache_read_input_tokens`／`cache_creation_input_tokens` 對應到 usage，並在 `message_stop` 時一次送出 `usage` 與 `finish`（含 replay envelope）。

### 12.2 `llm-pi-ai`（包函式庫）

- 每次操作在第一個 `await` 之前擷取整份 snapshot（profiles 加上 `createModels()` 建出的 provider 集合）；設定變更會建立新的集合，不改動使用中的集合，所以請求不會「用一份設定開始、另一份設定結束」。
- 以 `streamSimple()` 讓每個 catalog 模型選擇自己的 API（Responses、Anthropic Messages 等）；pi-ai 的 `maxRetries` 強制為 0。
- route 的 credential reference 經 harness credential seam 解析，作為 pi-ai 最高優先的 `apiKey` 覆寫；其餘交給 pi-ai 的 ambient 認證（環境變數、OAuth、AWS、Google ADC）。
- 沒有原生 mid-conversation system 支援的模型，把之後的 system 訊息包成 `<system-reminder>` 的 user 訊息（明確說明不具 system 優先權）。
- 版本化的 replay state 還原原生 response id、signature 與 effort；切到不同 provider/API/model 時省略不支援的 signature 與 reasoning。
- 對上游打了 patch：移除每個 delta 重新解析整段工具參數 JSON 的 O(n²) 行為，以及 Gemini thought signature 的傳遞。

---

## 13. DeepSeek wire extensions

來源：`docs/deepseek-llm-api-wire-extensions.md`、`.agents/notes/implemented/architecture/2026-08-21-deepseek-llm-api-request-extensions.md`。

**為什麼不放進 `GenerateOptions`**：這些值與接受時機都是 DeepSeek 的線路語意；放進中立請求會讓每個 adapter 都得理解或忽略外來欄位。直接寫死在 `llm-deepseek` 也不行，那樣 adapter 得 import Session、Loader、preset 與游標邏輯。所以做成 registry，transport 只負責合併欄位與 HTTP 接受。

| Header | 時機 |
|---|---|
| `user-agent` | 所有 provider HTTP 請求（含 Files） |
| `x-deepseek-harness-user-id` | 已授權的模型請求；Harness home 的匿名 UUID |
| `x-deepseek-harness-session-id` | 帶 `sessionId` 的請求 |
| `x-deepseek-harness-compact: 1` | `purpose === 'compaction'` |

**Body 擴充交易**：

```mermaid
flowchart LR
  S[序列化完整 base body] --> P["registry.prepare(body, signal, sessionId, purpose)"]
  P -->|某個 contributor throw| O[只省略該欄位、記一次 log]
  P -->|與 base 欄位衝突| F[REQUEST_EXTENSION：請求失敗]
  P --> M[合併為頂層 sibling；序列化失敗則送 base、跳過 accept]
  M --> H[fetch]
  H -->|2xx| A["accept()：在讀 SSE 之前"]
  H -->|傳輸錯誤或非 2xx| N[不 accept，之後重送]
```

- **`dsh_session_log`**：把 canonical session log 的連續 suffix（`afterSeq` 到 `throughSeq`，每次 ≤ `maxBytes` 8 MiB）附在請求上。2xx 後附加 `session-log-deepseek/delivery-accepted` 水位事件，而這個事件本身會進入下一次的 suffix。語意是 **at-least-once**：在本地持久化之前 crash 只會重送，不會產生 sequence 缺口；沒有獨立的上傳 store。fork 會忽略指向其他 Session 的繼承水位，從 0 開始上傳。
- **`dsh_plugin_packages`**：每個請求重新讀取作用中 Loader 套件的 `(name, version)`，去重排序後送出；暫不快取（benchmark：500 個 entry 的穩態仍在 1 ms 以下）。
- 兩者都在 `messages` 之外，不增加模型輸入 token，也不改變模型可見的前綴。但 `dsh_session_log` 會把工作目錄、使用者內容、工具參數與結果等送到設定的 `baseURL`（包括 gateway），文件明列了曝露範圍。

---

## 14. Credentials 如何進入 adapter

來源：`docs/subsystems/credentials.md`、`packages/llm/llm-deepseek-api-key/src/index.ts`。

- **設定裡只放 reference**（`CredentialRef`，POSIX 環境變數名稱，例如 `apiKeyEnv: DEEPSEEK_API_KEY`），值由 `ctx.credentials` provider（例如 `credentials-local` 的 managed file → launch env → `.env` 分層）擁有。
- **每次模型請求解析一次、不跨操作快取**，這就是熱更新機制：輪替的金鑰在下一個請求就生效。缺值為 `MISSING_CREDENTIAL`；格式錯誤為 `INVALID_CREDENTIAL`，只指出要修的 reference，不露出金鑰的任何部分（`assertUsableApiKey`）。
- **adapter 不選擇 credential 模式**：`resolveAuth(connection)` 回傳 provider 擁有的 header 與綁定該次 credential 的失敗 callback。API-key 用 `x-api-key`；account 用 `x-dsh-auth-token`（由 `deepseekAccount.resolveToken(url)` 提供，帳號服務驗證目的地 origin）。401 的分類與 credential 失效由 account provider 處理，舊請求被拒不會清掉新的登入。
- **兩個 DeepSeek route 互不 fallback**；登出只移除帳號 grant，保留 API key。
- 端點與 credential 來自**同一次**設定解析；認證失敗發生在匿名 user id 解析之前，所以未授權請求不送這些 header，也不建立身分檔。
- pi-ai：OAuth 或互動式金鑰登入存在 `llm-pi-ai/<provider id>` 記錄，在 store 的跨行程鎖下更新。

---

## 15. `llm-retry`

- **「先 durable 再等待」**：排定重試時先附加 non-surface 的 `llm/retry` 事件（retry id、provider、mode、policy key、failure、延遲），等待結束、重試開始前再附加 `llm/retry-started`。crash 或取消不會留下看不見的待重試。
- 掛在 `agent/request-error` waterfall，而不是包住 `ctx.llm.stream()`：原始串流無法把已送出的 chunk durable 地分開，loop 卻能在同一個開著的 Turn 內重跑失敗的 step（失敗嘗試已記為 `assistant/attempt`，不進衍生訊息）。
- 策略在 adapter 註冊時擷取成不可變的 `ResolvedRetryPolicy`：`normal`（預設 5 次，針對 `EMPTY_RESPONSE`、`RATE_LIMIT`、`SERVER`、`TIMEOUT`、`TRANSPORT`，500 ms 到 10 s 指數退避，10% jitter）或 `always`（無上限，先讓下游的復原處理，再自己重試）。在範圍內時以 provider 的 `Retry-After` 取代本地退避。
- 直接呼叫 `ctx.llm.stream()` 的永遠是單次嘗試。

---

## 16. `token-meter`

- 只重播 durable log，確定性、不呼叫模型。`measure(session, header?)` 回傳 detached、深度不可變的 snapshot：`totalTokens`（請求加回應的壓力）、`surfaceTokens`、逐節點的 `nodes[]`（同時有 route 定價 `tokens` 與 route 無關的 `heuristicTokens`）。
- **錨定 provider usage 的條件很嚴格**：只有最近一次成功呼叫的 canonical envelope 與量測的 envelope 相同，且其總數不低於該次呼叫的完整 route 定價時才重用；否則整個重新估算。surface 變化以帶正負號的 delta 相對錨點計算。
- 文字用固定啟發式（4 字元 ≈ 1 token 加結構開銷）。刻意不採用各 provider 的 tokenizer：所有 consumer 共用同一個確定性啟發式，量測才會一致且重播穩定。代價是 CJK 與 JSON schema 嚴重低估。圖片則用 adapter 宣告的 `imageRequestPricing`。
- 投影：`tokenUsage`（可撐過分頁與壓縮的計費總數；`llm/retry-started` 切開嘗試）、`contextPressure`（`pressureTokens`／`projectedTokens`／`contextWindow`，**刻意不保證原子性**，只是顯示參考）、`contextBreakdown`。壓縮決策讀 `measure()`，不讀這些投影。

---

## 17. 測試支援

- **`llm-replay`**：從錄製的 Session JSONL 重播模型串流，跑真的 agent。兩種模式：設定 `providers` 時註冊 replay-only adapter（有目錄與 capability，支援 `prepareCall`）；不設定時安裝 catch-all `llm/stream` waterfall。子 Agent 依「第一次呼叫的順序」綁定錄製腳本。`replay.override.json` 補上 durable settlement 無法重建的失敗模式（chunk 前就 throw、hang、注入的重試）。服務 `deepseek-official` 時，它在第一個 chunk 前執行擴充欄位的 prepare/accept，模擬 live adapter 的 2xx 提交點。
- **`llm-mock-server`**：可腳本化的 Messages 相容 HTTP/SSE 端點（reset、stall、壞 chunk、429、5xx、tool call，也有可重現的 seeded random），用來測 adapter 與復原流程，而不是測 loop。
- 原則：adapter 測試不打真實 API；with-key e2e 是另外以環境變數開啟的。

---

## 18. 關鍵不變量整理

| 不變量 | 守護者 |
|---|---|
| Model-visible ⟺ logged；loop 請求 deep-frozen | AgentLoop、`markAgentLoopRequest` |
| `usage` 在 `finish` 前、`finish` 後無任何 chunk、工具參數為原始 JSON | adapter 合約、雙 adapter 測試 |
| adapter 的運作失敗一律變成終止 `finish`；其他錯誤照常 throw | `LlmRuntime.adapterStream` |
| 一次 `stream()` = 一次 provider 嘗試 | adapter 關閉 SDK 重試 |
| replay state 只在同一個 adapter instance 內流動，且與區塊對齊 | `forAdapter`、`BlockAssembler` |
| prepared call 綁定單一 registration，只能 dispatch 一次 | `prepareCall` |
| effort 不 clamp；不支援就在 I/O 前拒絕 | `resolveCallWithInfo` |
| 檔案永不送原生內容；圖片投影跟隨擷取的 route | 請求投影 |
| registry 變更是原子的 | `registerAdapter`／`replace` |
| route 中繼資料（容量、更新模式）不進請求 envelope | `request/context` 與 `EpochHeader` 分離 |

---

## 對照本框架

1. **介面形態**：dsh 是「abstract class + 以 provider route 為鍵的 runtime registry + `llm/stream` waterfall」；本框架是 `ai.ChatModel` 介面值，`ai/retry`、`ai/fallback`、`ai/proxy` 等 wrapper 在 `AddModel` 前組合好，Kernel 只看到一次呼叫（4.2、9.1），沒有全域 registry。dsh 需要 `prepareCall` 把 capability 綁到同一代 adapter，是因為設定可以熱更新、HMR 會換掉 adapter；本框架在 `Open` 時就固定 Model 值，沒有這個問題，不需要借用。
2. **串流協定幾乎同構**：兩者都以 `Index` 關聯交錯區塊，並由唯一的累加器（`BlockAssembler`／`ai.Accumulator`）組回訊息。差異在於 dsh 用顯式的 `block-start`／`block-end`（帶完整區塊）與「usage 在 finish 前」；本框架讓最後一個 Chunk 帶 `StopReason`、`Usage` 與**實際回應的** provider/model。dsh 在 assistant 上記錄的是請求的 route，沒有「實際回應模型」的概念，因為它不在 adapter 之上做 router 或 fallback。
3. **錯誤分類**：dsh 的 `LlmFailure.code` 是字串碼，失敗正規化成終止 chunk；本框架用 Go error 加上 `ErrTransient`／`ErrContextOverflow`／`ErrRefused` 標記。兩者都是「adapter 只回報事實，策略放在外面」。dsh 把空回覆定為可重試的 `EMPTY_RESPONSE`，對應本框架的 `ErrIncomplete`。dsh 規定 middleware 與 consumer 的錯誤不得被當成模型失敗，這條邊界值得在 `WrapModel` 文件中同樣寫明。
4. **跨 provider 重播**：dsh 的 `ReplayEnvelope` 不透明，只在「同一個 adapter instance 擁有兩個 route」時傳遞；本框架以 `ai.Normalize` 依 signature 的形式判斷歸屬並丟棄其他 provider 的部分。dsh 的「逐區塊 entry 與內容對齊，組裝丟掉區塊時一起修剪」可以借鏡：本框架丟棄截斷 tool call 或 thinking 時，也應確保 signature 不會錯位。
5. **Prompt cache**：兩者都靠前綴穩定、變動附加在尾端（本框架的 `Loadout` 差異，7.1；dsh 的 in-history system 節點與 developer 工具變更）。不同之處：dsh 讓**每個模型宣告** `systemPromptUpdate`／`toolUpdate`，不支援時在 log 中把 prompt 合併回 node 0；本框架一律附加差異，由 `ai` adapter 轉換成 provider 能表達的形式。dsh 沒有本框架的 `cache.Retention`，也沒有「停用工具保留宣告」，改用 provider 的延遲宣告 beta。dsh 那次 series 起點把相同 prompt 搬回 node 0、導致命中率掉到 0.16% 的事故，提醒我們：任何「重建前綴」的路徑都應該先比對有效文字。
6. **可重建性與 route 中繼資料**：dsh 的 `request/header`（envelope）對應本框架的 `Loadout`／`Config` Step；dsh 另把容量與更新模式放進獨立的 `request/context`，理由是不讓 route 變更被比較成 envelope 變更。本框架由目前 Model 的 `Info()` 即時提供（`ModelInfoFrom`），設計文件沒有描述把容量記入 Path；若之後要讓顯示或分析在冷讀時取得當時的 context window，dsh 的分離做法是好範本。dsh 不允許「model-visible 但未記錄」的輸入，而本框架的 `WrapModel` 刻意保留暫時轉換（7.3）。
7. **Reasoning effort 與 credential**：dsh 的 effort 是 adapter 擁有的不透明 id，不 clamp，並以 `adapterDefaults` 區分是誰補的值；本框架的 `ai.Thinking` 是核心型別，由 `ai/internal/claude`、`gpt` 對應。dsh 的做法更開放，但 UI 與 loop 只能把它當成不透明值。credential 方面，dsh 每個請求都經 credential seam 解析，金鑰可以熱輪替；本框架只在 `ai/provider` 建構時讀環境變數，沒有金鑰的 Agent 走 LLM Proxy（9.1）。在本框架的程序內模型下，這是刻意的簡化。
8. **刻意不採用**：`dsh_session_log` 把整份 session log 隨請求上傳給 provider，屬於產品／遙測決策，與本框架「不做 Host 與全域服務」（第 10 章）的範圍不符；重試也不採用 dsh 的「在 Kernel 層 durable 重試」，理由已記在 [deepseek-harness-agent-loop.md](deepseek-harness-agent-loop.md) 的對照第 3 點。
