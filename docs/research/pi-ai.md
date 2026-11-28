# Pi：pi-ai 統一 LLM API

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

`@earendil-works/pi-ai`（`packages/ai`）是 Pi 的模型層。它要解決的問題是：四十多家 provider、十種線路格式、三種模型用途（對話、圖片、分類），而上層的 agent loop 和 coding-agent 只想看到**一種訊息格式、一種串流協定、一種錯誤表達方式**，而且對話中途換模型也不能壞掉。

主要來源：`packages/ai/README.md`、`packages/ai/catalog/README.md`、`packages/ai/src/{types,models}.ts`、`packages/ai/src/api/*`、`packages/ai/src/auth/*`、`packages/ai/src/utils/*`，以及 `packages/coding-agent/docs/{providers,custom-provider,models,models-configuration,virtual-models}.md`。

---

## 1. 分層總覽

```
 呼叫者（agent loop、coding-agent、extension）
        │  Context（systemPrompt + messages + tools）
        ▼
┌─────────────────────────────────────────────────────────────┐
│ Models collection（createModels）                            │
│  normalizeContext → 解析 auth → 合併 headers/env/identity →   │
│  telemetry span → 交給擁有該模型的 Provider                   │
├─────────────────────────────────────────────────────────────┤
│ Provider（createProvider）＝ 目錄 + auth + 操作實作           │
│  getModels/getAllModels · refreshModels · auth.apiKey/oauth │
│  api: ProviderStreams | { [api]: ProviderStreams }          │
│  images: { [api]: ProviderImages } · classifiers: {...}      │
├─────────────────────────────────────────────────────────────┤
│ API implementation（src/api/<api-id>.ts，經 .lazy.ts 延遲載入）│
│  線路格式：TranscriptContext → payload；SDK/SSE → 事件        │
│  共用：transformMessages · simple-options · provider-retry    │
├─────────────────────────────────────────────────────────────┤
│ 型別與工具：types.ts · EventStream · streaming-json · overflow │
│ · retry · estimate · TypeBox validation                       │
└─────────────────────────────────────────────────────────────┘
 目錄（catalog/ → src/providers/<id>.models.ts）與 CredentialStore、
 ModelsStore 由應用程式注入；pi.dev overlay 由 coding-agent 疊加。
```

三個核心名詞（`packages/ai/README.md`「Providers and Models」）：

| 名詞 | 是什麼 | 例子 |
|---|---|---|
| **API** | 線路格式，每種只實作一次 | `anthropic-messages`、`openai-completions`、`openai-responses`、`openai-codex-responses`、`azure-openai-responses`、`google-generative-ai`、`google-vertex`、`mistral-conversations`、`bedrock-converse-stream`、`pi-messages`（`KnownApi`，`src/types.ts`） |
| **Provider** | 執行單位：擁有目錄、auth、要用哪個 API | `anthropic`、`openrouter`、`github-copilot`…（`KnownProvider`，共 42 個） |
| **Models** | provider 的集合，負責路由與 auth 套用 | `createModels()`、`builtinModels()` |

---

## 2. API 與 Provider 的切分

**問題**：xAI、Groq、Cerebras、OpenRouter、DeepSeek… 都說 OpenAI Chat Completions，但每家都有些許不同（`developer` role、`max_tokens` 欄位名、reasoning 參數格式）。若每家寫一個 adapter，訊息轉換、tool call 組裝、用量計算會被複製幾十份。

**解法**：線路格式與 provider 拆開。API 模組只匯出 `stream` 與 `streamSimple`（`ProviderStreams`，`src/types.ts`），差異以模型上的 `compat` 描述；provider 只是「哪些模型、走哪個 API、怎麼認證」。

- **`compat` 依 API 型別而異**：`Model<TApi>["compat"]` 是條件型別，`openai-completions` 對應 `OpenAICompletionsCompat`（`supportsDeveloperRole`、`maxTokensField`、`thinkingFormat`、`requiresToolResultName`、`cacheControlFormat`…），Anthropic、Bedrock、Mistral 各有自己的 compat（`src/providers/compat-schema.ts`，以 TypeBox 定義，同時用於 `models.json` 驗證）。未設定時，`openai-completions` 依 `baseUrl` 自動偵測少數已知服務；部分設定時，未設欄位沿用偵測值。
- **mixed-API provider**：`createProvider({ api: { 'anthropic-messages': ..., 'openai-responses': ... } })` 依 `model.api` 分派，找不到實作時回傳**錯誤串流**而不是丟例外（`src/models.ts` 的 `dispatch`）。GitHub Copilot、OpenCode Zen、Fireworks 就是這樣。
- **provider 層的端點轉換**：包一層 `ProviderStreams`（例如 Cloudflare 把 `{account}` placeholder 換成 env 中的值），不必改 API 模組。
- **延遲載入**：provider factory 只 import 目錄與 `lazyApi(() => import(...))`（`src/api/lazy.ts`），SDK（`@anthropic-ai/sdk`、`openai`、`@google/genai`）在第一次請求時才載入；Bedrock 的 AWS SDK 與 OAuth flow 用 bundler 看不透的動態 import，確保瀏覽器 bundle 不會被 Node-only 程式碼污染。
- **`pi-messages`**（`src/api/pi-messages.ts`）：Pi 自己的線路協定，`POST <baseUrl>/messages` 送 `{ model, context, options }`，回 SSE 形式的序列化 `AssistantMessageEvent`。Radius gateway 說這個協定；任何後端實作它，就能以 `"api": "pi-messages"` 接上。

**取捨**：type 層面以 `ApiOptionsMap` 把每個 API 的完整選項型別接回 `Models.stream()`，動態查到的模型要用 `hasApi(model, 'anthropic-messages')` narrow 才拿得到型別化選項；`streamSimple()` 則只收 provider 中立的 `SimpleStreamOptions`（`reasoning`、`toolChoice`、`thinkingBudgets`）。兩條路並存：上層用 simple 就能跨 provider，需要 provider 專屬旋鈕時才下探。

---

## 3. Models collection：請求管線

`Models` 是無全域狀態的集合（舊的全域 registry 移到 `@earendil-works/pi-ai/compat`，README「Migrating from the Old Global API」）。所有讀取（`getModels`、`getModel`、`getModelsOfType`）都是同步、回傳「最後已知」清單；需要網路的只有 `refresh()`、`getAuth()`、`login()` 與請求本身。

```mermaid
sequenceDiagram
  participant C as 呼叫者
  participant M as Models
  participant P as Provider
  participant A as API impl
  C->>M: stream(model, Context, options)
  M->>M: normalizeContext(Context) → TranscriptContext（同步）
  M-->>C: AssistantMessageEventStream（立即回傳）
  Note over M: lazyStream：以下非同步，失敗轉成 error 事件
  M->>M: getAuth(model) 依 provider.auth 解析
  M->>M: headers：auth → model.headers → options.headers → transformHeaders
  M->>P: provider.stream(requestModel, transcript, requestOptions)
  P->>A: 依 model.api 分派（必要時載入 SDK）
  A-->>C: start → *_start/_delta/_end → done | error
```

不變量：

- **`stream()` 同步回傳**。auth 解析、SDK 載入都藏在 `lazyStream`（`src/api/lazy.ts`）後面；任何 setup 失敗都變成一個只含 `error` 的串流（`createSetupErrorMessage`），呼叫端只需處理一種失敗通道。
- **`TranscriptContext` 是 branded type**，只有 `normalizeContext()` 能產生（`src/types.ts`），所以未正規化的 `Context` 不可能誤送到 provider 層。
- **`transformHeaders` 屬於 `Models`**，必須在呼叫 `Provider.stream*()` 前移除；provider 永遠只看到一般 options。這讓「每個請求加 request ID」不必先呼叫 `getAuth()`（那會解析兩次 auth）。
- **explicit 永遠優先**：`options.apiKey` 蓋過 provider 解析結果；auth 回傳的 `baseUrl`（例如 Copilot 的 per-account 端點）會覆寫模型的 `baseUrl`。
- **遙測只在 `Models` 層**：`pi.ai.request` span 包含 auth/setup 並在終端結果結束，直接呼叫 provider/API 不被量測（README「Telemetry」）；不記錄 prompt、輸出或 tool 參數。

coding-agent 的 `ModelRuntime`（`packages/coding-agent/src/core/model-runtime.ts`）本身也 `implements Models`：它以裝飾器方式把 builtin provider、pi.dev overlay、`models.json`、extension provider、virtual model 疊起來，再交給一個內部的 `createModels()`。上層因此只認一個介面。

---

## 4. 模型目錄

### 4.1 三種模型、一個 provider

`BaseModel` 共用 `id/name/api/provider/baseUrl/input/cost/headers/inputLimits`；`Model`（chat，`type` 可省略）、`ImageModel`（`type: "image"`，有 `output`）、`ClassifierModel`（`type: "classifier"`）各加自己的欄位（`src/types.ts`）。

| 設計 | 理由 |
|---|---|
| 三種模型放在**同一個 provider** | 一把 credential 同時涵蓋對話與圖片（README「Image Generation」）；曾經存在的獨立 `ImagesModels` 集合已移除 |
| chat 的 `type` 可省略 | 欄位出現之前的目錄與 session 仍有效；要比對時用 `isModelType()`／`getModelType()`，不要直接比 `type` |
| ID 在「provider + type」內唯一 | 同一個上游模型若兼具 chat 與 image，目錄中是兩筆同 ID 的條目，`getModel()` 與 `getModelOfType('image', …)` 各取其一 |
| chat 目錄只收支援 tool calling 的模型 | agentic 工作流的前提（README 開頭） |
| 模型是純 JSON 資料 | 「這段對話用哪個模型」直接 `JSON.stringify` 就能持久化 |

### 4.2 產生流程：catalog/ → models.generated.ts → pi.dev

```
catalog/sources/   models.dev v2、OpenRouter、Vercel AI Gateway、NVIDIA、Radius（先全部抓完）
      │
catalog/providers/<id>.ts   defineProvider：models(ctx) 對應上游條目、修正、補上游沒有的模型
      │  ① models(ctx)  ② 合併 API compat 預設 + models.dev effort + families/ 規則
      │  ③ finalize(model)（provider 專屬，最後寫入者勝） ④ 圖片 resize 預設、finalizeAll
      ▼
src/providers/data/<id>.json   依 API 分組、鍵為 "<type>:<id>"（gitignored）
src/providers/<id>.models.ts   型別化 wrapper（committed）：ChatModelCatalog<typeof values, "anthropic">
src/models.generated.ts        匯入所有 wrapper
--json-output <dir>            pi.dev 對外提供的公開目錄 JSON
```

- **`families/`** 放「跟著模型家族、不論 host 都成立」的事實（Claude 的 effort 等級、哪些 Claude 版本收 mid-conversation system message、OpenAI 長 context 加價門檻 272K），避免同一條規則在 Anthropic、Bedrock、Vertex、OpenRouter 的 provider 檔各寫一次（`catalog/families/anthropic.ts`、`openai.ts`）。
- **型別從 JSON 鍵推導**（`src/model-catalog.ts`）：`"chat:claude-sonnet-4-5"` 這類鍵經 template literal type 拆出 type 與 ID，`getBuiltinModel('openai', 'gpt-4o-mini')` 因此有完整字面型別與自動完成，又不必把大量資料寫進 `.ts`。
- **修正要小並說明原因**，優先回頭修 models.dev（`catalog/README.md`）。

### 4.3 動態目錄與 pi.dev overlay

`Provider.refreshModels(context)` 只給動態 provider：先從 `context.stored`（`ModelsStore`）還原，再視 `allowNetwork` 抓新清單，透過 `context.publish({ persist, update })` 發佈。發佈有 generation 檢查，`update` 是同步的記憶體變更，避免「狀態先改了、發佈卻被較新的 refresh 取代」（`src/models.ts` 的 `createProvider`）。

coding-agent 再替每個靜態 builtin provider 包上 `withRemoteCatalog`（`packages/coding-agent/src/core/remote-catalog-provider.ts`）：

| 機制 | 作法 | 理由 |
|---|---|---|
| 新舊判斷 | 只有 `Last-Modified` 晚於內建資料產生時間才採用 | 升級 pi 後，舊快取不會蓋掉較新的內建目錄 |
| 頻率 | 4 小時內不重抓（`force` 例外）；`ETag` + `If-None-Match` | 啟動不被網路拖慢；304 只移動 freshness 視窗 |
| 失敗 | 暫時失敗保留快取與 etag；404/501 記為「無 overlay」 | 離線可用，`PI_OFFLINE` 完全不連網 |
| 型別 | `?types=chat,image,classifier`；未知 type 一律丟棄 | 舊 client 拿 chat-only 分片，新 server 不會弄壞舊 client |
| OpenRouter | `withPersonalizedCatalog`：依使用者金鑰縮小清單、改用其價格與限制 | 目錄是「這把金鑰看得到的」，不是全集 |

provider 組合的層次（`provider-composer.ts` 的 `composeModelProvider`）：builtin（+ overlay）→ native extension provider 取代 base → `models.json` 的 `models` upsert → legacy extension `ProviderConfig` → OAuth `modifyModels` → `modelOverrides`（最上層，只套一次）→ virtual model wrapper。沒有任何 overlay 時直接用 builtin，確保 auth/login/stream 行為完全不變。

---

## 5. 統一的 Context、Message、ContentBlock

| Message `role` | content | 重點欄位 |
|---|---|---|
| `system` | `string \| TextContent[]` | `sections`（具名段落，後續以名稱 patch，`null` 移除）、`toolsAdded`、`toolsRemoved` |
| `user` | `string \| (TextContent \| ImageContent)[]` | `timestamp` |
| `assistant` | `(TextContent \| ThinkingContent \| ToolCall)[]` | `api/provider/model`、`responseModel`、`responseId`、`usage`、`stopReason`、`errorMessage`、`thinkingLevel`/`providerThinkingLevel`、`diagnostics`、`durationMs` |
| `toolResult` | `(TextContent \| ImageContent)[]` | `toolCallId`、`toolName`、`isError`、`details`（JSON-safe 型別檢查）、`usage`、`nestedCalls` |

| ContentBlock | provider 專屬的 opaque 欄位 |
|---|---|
| `TextContent` | `textSignature`（OpenAI Responses 的 message ID 與 `phase`，`TextSignatureV1`） |
| `ThinkingContent` | `thinkingSignature`（Anthropic signature、OpenAI 的 reasoning item JSON）、`redacted` |
| `ToolCall` | `thoughtSignature`（Gemini）、`namespace`（Responses）、`argumentsError` |
| `ImageContent` | base64 `data` + `mimeType` |

**system message 是 transcript 的一部分**（README「System Messages」）。`Context.systemPrompt`／`tools` 只是「開頭那則 system message」的簡寫；之後的 system message 是**差異**：`content` 追加指令、`sections` 依名稱替換、`toolsAdded`/`toolsRemoved` 改變工具集。依序重播所有 system message 得到目前的 prompt 與工具（`getCurrentSystemPrompt`、`getCurrentTools`，`src/utils/transcript.ts`）。

**為什麼**：改 prompt 或工具不必改寫歷史，前綴保持不變、prompt cache 不失效。API 依模型能力選擇呈現方式（`resolveTranscript`）：

- `supportsMidConvoSystemMessages` 的模型在原位收到 system message；
- 其他模型收到 `collapseSystemMessages()` 的結果：重播後的單一開頭 system message；
- Anthropic 有 `supportsMidConvoToolChanges` 時用原生 `tool_addition`／`tool_removal` block（`inline-tools-2026-09-15` beta），頂層工具清單固定含一個 `__pi_deferred_placeholder__`，永不改變；OpenAI Responses 的 `supportsAdditionalTools` 用 `additional_tools` item，但無法移除，所以移除改以文字告知、呼叫在執行時失敗。

---

## 6. 串流事件協定與 AssistantMessage 組裝

```
成功：  start → (text|thinking|toolcall)_(start|delta|end)* → done(reason: stop|length|toolUse|deferred)
失敗：  start → ...updates* → error(reason: error|aborted)
setup 失敗： error            （start 之前不得出現 update 或 done）
```

協定細節（`AssistantMessageEvent` 註解，`src/types.ts`；README「Complete Event Reference」）：

1. **`partial` 是共用的活物件，不是快照**。provider 持續 mutate 同一個 `AssistantMessage`；事件在佇列等待時 `partial` 可能已經更新。處理事件時讀，不要保存。
2. **不同 block 的事件可以交錯**（`text_delta`、`toolcall_start`、`text_delta`…），一律以 `contentIndex` 對應。
3. text/thinking block 在 `*_start` 時為空，只靠對應的 `*_delta` 成長；`*_end` 是權威值。redacted thinking 可以在 start 就完整、沒有 delta。
4. **回傳串流之後永不丟例外**：失敗編碼成 `stopReason: "error" | "aborted"` 加 `errorMessage`，部分內容與用量保留在訊息中。唯一例外：直接呼叫 API 的 `streamSimple()` 缺少 auth 時同步丟出。
5. 恰好一個終端事件；`AssistantMessageEventStream.result()` 以終端事件的訊息 resolve，並以 monotonic clock 補上 `durationMs`（`src/utils/event-stream.ts`）。

Anthropic adapter 的組裝方式（`src/api/anthropic-messages.ts` 的 `stream`）是所有 adapter 的範本：先建立 `stopReason: "pending"`、用量全 0 的 `output`；HTTP 回應到達、`onResponse` 之後才送 `start`；`message_start` 就先記下 input token（中途 abort 仍有用量）；把上游 block index 對應到 `contentIndex` 的 `openBlocks` 狀態**放在 content block 之外**，不會漏進 partial；結束時若仍是 `pending` 就視為錯誤（「stream ended without a stop reason」）。

**工具參數的串流解析**：`ToolCallArgumentsStream`（`src/utils/streaming-json.ts`）同時保留原始文字與增量 `StreamingJsonParser`。`toolcall_delta` 時 `arguments` 是 best-effort 的部分物件（至少是 `{}`）；`toolcall_end` 時做一次完整解析（`parseToolCallArguments`，含 JSON repair），仍不是合法 JSON 物件就設 `arguments: {}` 並在 `argumentsError` 記下原因與原文，讓驗證把錯誤回報給模型，而不是讓 adapter 失敗。原始文字永遠不進 partial 或 transcript。

自訂串流必須遵守的六步驟合約見 `packages/coding-agent/docs/custom-provider.md`「Implement custom streaming」，另須呼叫 `onPayload`（可替換 payload）、`onResponse`（讀 body 前）、`onProviderStreamEvent`（正規化前、依序 await），否則 extension 的請求觀察行為會與內建 provider 不一致。

---

## 7. Thinking／Reasoning

| 層級 | 內容 |
|---|---|
| Pi 等級 | `off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`（`src/providers/model-schema.ts`）；`xhigh`/`max` 為 opt-in |
| 模型描述 | `reasoning: boolean` + `thinkingLevelMap`：字串＝送給 provider 的值，`null`＝不支援，缺鍵＝provider 預設（到 `high` 為止） |
| 夾取 | `clampThinkingLevel`（`src/models.ts`）：不支援時**先往上**找最近的支援等級，找不到再往下 |
| 預算型 provider | `DEFAULT_THINKING_BUDGETS` minimal 1024／low 2048／medium 8192／high 16384；`adjustMaxTokensForThinking` 確保至少留 1024 token 給答案（`src/api/simple-options.ts`） |
| 記錄 | assistant 訊息的 `thinkingLevel`（Pi 請求的）與 `providerThinkingLevel`（實際送出的原生值） |
| 取樣參數 | `samplingParamsByThinkingLevel`：夾取後依「模型預設 → 該等級 → 請求」逐鍵合併，只用於 OpenAI 相容 API |

同一個 `reasoning: 'medium'` 在 Anthropic 新模型變成 adaptive thinking 的 `effort`、舊模型變成 `budget_tokens`，在 Chat Completions 依 `compat.thinkingFormat` 變成 `reasoning_effort`、`reasoning: { effort }`、`thinking: { type }`、`enable_thinking` 或 `chat_template_kwargs`（十一種格式）。thinking 串流以 `thinking_*` 事件送出；Chat Completions 端點會從 `reasoning_content`、`reasoning`、`reasoning_text` 任一欄位讀取（`src/api/openai-completions.ts`）。

---

## 8. Tool 與 schema

- **TypeBox**：`Tool.parameters` 是 TypeBox `TSchema`，`Type`、`Static`、`TSchema` 由 pi-ai 重新匯出。選擇 TypeBox 是因為 schema 本身就是 JSON（可序列化、可跨服務傳送），又能以 `Static<T>` 推導參數型別（README「Tools」）。Google 不收 `anyOf/const` 形式的 enum，所以提供 `StringEnum` helper。
- **驗證不在串流內**：`toolcall_end` 的參數「完整但未驗證」，由呼叫者用 `validateToolCall(tools, toolCall)`（`src/utils/validation.ts`）驗證；它先處理 `argumentsError`，再把 optional 的 `null` 正規化、`Value.Convert` 做型別轉換（字串 `"3"` → 數字），非 TypeBox 的純 JSON schema（例如 MCP）另走 coercion。失敗時丟出可讀訊息，慣例是當成 `isError: true` 的 tool result 回給模型重試。
- **constrained sampling**：`constrainedSampling: { type: 'json_schema', strict: 'prefer' | 'require' }` 或 `{ type: 'grammar', variants: { openai_lark, openai_regex } }`。`prefer` 在不支援時退回一般 tool calling，`require` 直接失敗。Anthropic 若因 strict 工具超過上限被 400 拒絕，會**只對被拒絕的請求**降級重送一次，並在 `diagnostics` 記下 `anthropic_strict_tools_fallback`（不會降級已開始的串流）。能力（`supportsStrictMode`、`supportsOpenAIGrammarTools`）由產生的目錄依模型設定，例如 grammar 工具只對 GPT-5+ 且端點不改寫 schema 的 provider 開啟。

---

## 9. 跨 provider 的 context hand-off

**問題**：Claude 的 thinking signature、OpenAI 加密的 reasoning item、Gemini 的 `thoughtSignature` 都只對產生它的模型有效；OpenAI Responses 的 tool call ID 長達 450+ 字元且含 `|`，Anthropic 要求 `^[a-zA-Z0-9_-]+$` 且最多 64 字元。同一段歷史要能送給任何模型。

**解法**：每個 API 在轉換前呼叫 `transformMessages(messages, model, normalizeToolCallId?)`（`src/api/transform-messages.ts`），以 `provider + api + model` 三者相同判斷「同一個模型」：

| 輸入 | 同一模型 | 不同模型 |
|---|---|---|
| thinking block | 保留；有 signature 或 redacted 即使文字為空也保留（重播需要） | **丟棄**（不轉成文字：可讀 thinking 當文字送，會被新模型當成自己的回覆） |
| text block | 原樣（含 `textSignature`） | 只留 `text` |
| tool call | 原樣 | 移除 `thoughtSignature`；ID 經該 API 的 `normalizeToolCallId`，對應的 tool result 用同一張映射表改寫 |
| 圖片（模型不收圖） | — | user/toolResult 中連續的圖片換成一個文字 placeholder |
| `stopReason` 為 `error`/`aborted` 的 assistant | **整則略過**（部分內容可能造成 API 錯誤，例如「reasoning without following item」） | 同左 |
| 沒有結果的 tool call | 在下一則 assistant/user 之前補上 `isError: true`、`"No result provided"` 的合成結果；夾在中間的 system message 延後到結果之後 | 同左 |

另有 `splitErrorToolResultImages`：Anthropic 與 Bedrock 上的 Claude 不收 error tool result 內的圖片，於是把圖片移到該回合所有 tool result 之後的同一則 user 訊息，原位留下說明文字。

觀察：README「Continuing After Abort」示範把 aborted 的部分回覆推回 context 後繼續；依 `transformMessages` 的第二輪處理，這則 aborted 訊息實際上不會被重播給模型，模型看到的是「使用者要求繼續」而不是部分內容（依程式碼推論，未以測試確認）。

---

## 10. Auth resolution

| 元件 | 責任（`src/auth/types.ts`） |
|---|---|
| `ModelAuth` | 單次請求的 auth，只能是 `apiKey`、`headers`、`baseUrl`；其他都算 provider config，走 `env` |
| `ApiKeyAuth` | `resolve({ ctx, credential, signal })`：stored key 與環境來源逐欄合併；選用 `check()`（無副作用的可用性檢查，用於 `resolve` 會執行指令時）與 `login()` |
| `OAuthAuth` | `login` / `refresh` / `toAuth` 三分；`isSubscription` 標記訂閱制 |
| `CredentialStore` | 每個 provider 一筆、type-tagged；`modify(fn)` 是**唯一寫入路徑**（序列化的 read-modify-write，可跨 process 上鎖） |
| `AuthContext` | `env()`、`fileExists()`，可注入，瀏覽器中為空 |

解析順序（`src/auth/resolve.ts` 的 `resolveProviderAuth`）：

```
options.apiKey（explicit） ─有→ 以 apiKey 解析（帶 options.env）
        │無
stored credential ─oauth→ 必要時鎖內 refresh → toAuth
        │          └api_key→ ApiKeyAuth.resolve(credential)
        │無（或 type 無對應 handler → undefined，不 fallback）
ambient：ApiKeyAuth.resolve(undefined) → 環境變數、AWS profile、gcloud ADC、workload identity…
```

關鍵不變量與理由：

- **stored credential 擁有該 provider**：有存就不看環境變數；refresh 失敗不會悄悄改用 env key（`ModelsError("oauth")`，credential 保留供重新登入）。避免使用者以為在用訂閱、實際卻扣 API 額度。
- **double-checked locking**：token 剩不到 5 分鐘就 refresh；鎖內再檢查一次，多個請求或多個 process 只 refresh 一次（refresh token 會輪替，重複 refresh 會讓其中一方失效）。
- **refresh 一旦開始就忽略呼叫者的 signal**，只受 15 秒 timeout 約束：provider 可能已經輪替 refresh token，取消會丟掉唯一有效的 token。signal 只取消「等鎖」這一段。
- `lazyOAuth` 讓 provider 宣告 OAuth 卻不 import 實作；`envApiKeyAuth(name, envVars)` 是標準行為（stored key 勝，其次第一個有值的環境變數）。
- `options.env` 是 provider-scoped 的環境覆寫，優先於 `process.env`，用於同一 process 內不同請求用不同帳號/區域，或不讓環境變數漏進某次呼叫。

coding-agent 的優先序（`packages/coding-agent/docs/models.md`）：`--api-key` → `auth.json` → `models.json` 的 `apiKey`（可為 `$ENV`、`!command`，指令於請求時執行、不快取）→ provider 環境變數或 ambient 雲端憑證。

---

## 11. Token 與成本追蹤

`Usage`（`src/types.ts`）：`input`、`output`、`cacheRead`、`cacheWrite`、`cacheWrite1h`（只有 Anthropic 回報）、`reasoning`（`output` 的子集）、`totalTokens`，以及 `cost.{input,output,cacheRead,cacheWrite,total,totalFromProvider}`。

- `calculateCost`（`src/models.ts`）：以 `input + cacheRead + cacheWrite` 選出**整個請求**適用的最高價格 tier（例如 OpenAI 長 context 加價）；1 小時 cache write 以 2 倍 input 價計。
- **`total` 是「最佳可得」**：OpenRouter 回報實際收費（含 BYOK 上游成本）時以它為準並設 `totalFromProvider: true`；各分項仍是目錄估算，可能加不到 `total`。
- Anthropic 回報的 `responseModel` 與請求不同（伺服端 fallback）時，依目錄的 `allowedFallbackModels` 改用該模型的價格。
- 估算：`estimateContextTokens` 以最後一則有 usage 的 assistant 為基準，之後的訊息以 3.5 字元/token、圖片 4800 字元估算（`src/utils/estimate.ts`）；`clampMaxTokensToContext` 保留 4096 token 安全邊際。
- tool result 可帶自己的 `usage`（例如 codemode 內的分類呼叫），不計入主 context。

---

## 12. Prompt cache

- **`cacheRetention: 'none' | 'short' | 'long'`**（預設 `short`，`PI_CACHE_RETENTION=long` 相容舊行為）由各 API 對應：Anthropic 以 `cache_control: { type: 'ephemeral', ttl?: '1h' }` 標在 system、最後一個工具與最後一則 user/assistant 文字（`getCacheControl`，`src/api/anthropic-messages.ts`）；OpenAI Responses 用 `prompt_cache_key`（截至 64 字元）與 `prompt_cache_retention: "24h"`；OpenAI 相容端點可設 `cacheControlFormat: 'anthropic'`。
- **`sessionId`** 是 cache 與路由的鑰匙：送 session-affinity header（`sessionAffinityFormat`：`openai`、`openai-nosession`、`openrouter` 的 `x-session-id`），Codex 的 WebSocket 連線依 session 重用 5 分鐘。
- **`promptCache: { short, long }`**（秒）宣告模型的 cache 壽命，coding-agent 的 cache warming 只對已知壽命的 tier 運作（`packages/coding-agent/docs/models.md`）。
- 第 5 節的 mid-conversation system message 與原生 tool 增減，目的都是**讓前綴不變**。virtual model 文件也明說：continuation 與 retry 留在原模型以保住 cache 與 thinking signature，換模型就失去 cache（`virtual-models.md`）。

---

## 13. 錯誤、overflow、重試與 abort

**錯誤是資料**。`Models` 的 `generateImages()`、`classify()` 永不 reject，失敗回傳 `stopReason: "error"` 的結果；串流失敗是 `error` 事件。`ModelsError` 的 `code`（`model_source`、`model_validation`、`provider`、`stream`、`auth`、`oauth`，`src/utils/models-error.ts`）只用於 `getAuth()`、`login()` 等非請求操作，且把 cause 併入 `message`，因為呼叫者通常只顯示 `message`。`diagnostics` 記下 adapter 的降級與恢復（已遮蔽敏感資料）。

**context overflow**（`src/utils/overflow.ts` 的 `isContextOverflow`）分三種：

1. 錯誤訊息比對約 30 個 provider 專屬 regex（並排除 `ThrottlingException: Too many tokens` 這類速率錯誤）；HTTP 413 一律算 overflow；
2. 靜默 overflow：`stop` 但 `input + cacheRead > contextWindow`（z.ai）；
3. 截斷 overflow：`length`、output 為 0、input ≥ 99% context（Xiaomi MiMo）。

pi-ai 只負責判斷；壓縮與重試由 coding-agent 的 `agent-session.ts` 決定。自訂 provider 遇到未知的 overflow 訊息時，應正規化成 `context_length_exceeded`，且不得把限流改寫成 overflow（`custom-provider.md`）。

**兩層重試**：

| 層 | 位置 | 行為 |
|---|---|---|
| 請求層 | `retryProviderRequest`（`src/utils/provider-retry.ts`），Anthropic、OpenAI Responses/Completions、Azure、Google 等 adapter 把 SDK 的 `maxRetries` 設為 0 改用它（Bedrock、Mistral、Codex 未使用） | 鏡像 OpenAI/Anthropic SDK 的政策：`x-should-retry`、408/409/429/5xx、連線錯誤；遵守 `retry-after(-ms)`，指數退避 0.5s→8s 加 jitter；伺服器要求等待超過 `maxRetryDelayMs`（預設 60s）就**立即失敗**並在訊息中寫明要等多久 |
| agent 層 | `isRetryableAssistantError` + `RetryPolicy`（`src/utils/retry.ts`），由 coding-agent 套用 | 以訊息分類可重試錯誤（overloaded、rate limit、5xx、upstream 中斷、「retry delay」…），配額、計費、訂閱上限明確排除；`baseDelayMs * 2^(n-1)`，上限 60s |

**為什麼**：短暫的抖動在請求層吸收；長時間等待交給外層，使用者看得到、也能取消（`retry.ts` 註解引用 #1123）。

**Abort**：`options.signal` 中止後，adapter 把終端訊息標為 `aborted`，保留部分內容與用量。`operationSignal()` 替沒給 signal 的公開 API 補一個，provider 實作因此永遠收到具體的 signal、必須遵守；`raceWithAbortSignal` 讓呼叫者可以準時返回，同時繼續觀察被放棄的 promise 以免未處理的 rejection（`src/utils/abort.ts`）。`Models.refresh({ signal })` 即使自訂 provider 不配合，也會準時回傳 `aborted: true`。

---

## 14. 圖片生成與分類

兩者是**一次性操作**，不共用 chat 介面：`generateImages(model, { input })` → `AssistantImages`；`classify(model, { state, images?, questions })` → `ClassifierResult`（`choice`／`score`／`bool` 三種題型，答案都帶機率）。`stream()` 拒絕圖片模型；分類模型不出現在 `/model`，coding-agent 只經 codemode 或 `ctx.modelRegistry.classify()` 使用（`packages/coding-agent/docs/models.md`）。

| API | 實作 |
|---|---|
| `openrouter-images` | 目前唯一的圖片生成 provider |
| `typesafe-system-one`、`cloudflare-workers-ai-system-one` | System One 協定；圖片形式由 `compat.imageInput`（`assets`／`images`／`state-image-urls`）決定，未設時依 provider、URL、ID 偵測 |
| `openai-decisions` | OpenAI Decisions API（GPT-6 Luna）；`bool` 轉 predicate；需要 API key，OAuth 登入時 `filterAllModels` 把它隱藏 |
| `llama-cpp-classify` | 把 llama.cpp 上的 chat 模型變成分類器：每題一個 prompt（state、所有題目、再一次 state、單一 token 標籤），讀下一個 token 的 logprobs 做 softmax；共用前綴讓 server cache 只算一次 state |

設計重點：與 chat 共用 `Provider`、auth、`Usage`、`ProviderRequestOptions`（`onPayload`、`signal`、`headers`），但各有獨立的 `images`／`classifiers` 實作 map，以 `model.api` 分派。

---

## 15. Custom provider 與擴充點

| 需求 | 最小整合（`custom-provider.md`） |
|---|---|
| 支援的 API 後面加模型 | `models.json` 的 `providers.<id>.models`（需要 `baseUrl` + `api`） |
| 改既有 provider 的端點或 header | `models.json` 只設 `baseUrl`／`headers`，目錄與 auth 不變 |
| 調整單一模型的 metadata | `modelOverrides` |
| 動態探索模型 | `createProvider({ fetchModels })` 或 `Provider.refreshModels` |
| `/login` 流程 | 原生 `OAuthAuth`（或 legacy `ExtensionOAuthConfig`） |
| 不支援的線路格式 | 實作 `stream`/`streamSimple`（優先重用現有 API 實作） |
| 依請求選模型 | `pi.registerVirtualModel({ route })`（coding-agent） |

橫切的擴充點：`onPayload`（檢查或替換 payload）、`onResponse`（狀態與 header）、`onProviderStreamEvent`（正規化前的原始事件，例如 OpenRouter metadata）、`transformHeaders`、`identity`（User-Agent 與 attribution header）、`fetch` 注入、`env` 覆寫。測試用的 `fauxProvider()`（`src/providers/faux.ts`）以佇列提供腳本化回覆、模擬 token 計數與 prompt cache、逐段串流 tool 參數；佇列空了回傳錯誤訊息而不是 hang。

**Virtual model**（`packages/coding-agent/docs/virtual-models.md`）把「選擇」與「派送」分開：session 記錄使用者選的 `(virtual model, level)`，每則 assistant 訊息記錄實際的 `(physical model, level)`；`route()` 依 `reason`（`user`／`continuation`／`retry`／`direct`）決策，可保存 JSON 狀態於 session 分支。provider 只會收到 physical model，所以重播與手動換模型走同一條 hand-off 路徑。

---

## 16. 設計取捨摘要

| 取捨 | 選擇 | 代價 |
|---|---|---|
| 一個 adapter 對多家 vs 每家一個 | API × compat | `compat` 欄位多（Chat Completions 有二十多個），且部分靠 URL 偵測 |
| 中立選項 vs 原生選項 | 兩者並存（`streamSimple` / `stream` + `hasApi`） | 兩套參數語意需維護對應 |
| 例外 vs 資料 | 回傳串流後一律資料 | 呼叫者必須檢查 `stopReason` |
| 目錄放程式碼 vs 遠端 | 內建產生 + pi.dev overlay + 快取 | 版本間新舊判斷、型別分片的相容邏輯 |
| auth 在模型層 vs 應用層 | 模型層（provider 擁有 auth） | `ai` package 需含 OAuth、檔案鎖語意等較重的責任 |
| thinking 跨模型 | 丟棄、不轉文字 | 換模型後失去推理脈絡 |

---

## 對照本框架

1. **API／Provider 切分直接借自 Pi，但規則更嚴**。design.md 4.2 的 `ai/api`（線路）與 `ai/provider`（端點、金鑰、特性）就是這個分法；不同的是本框架的 API **不讀環境變數、不依 provider 名稱或 URL 判斷**，差異全寫成零值為標準行為的 `Compat`。Pi 的 `openai-completions` 依 `baseUrl` 自動偵測 compat、Anthropic adapter 讀 `PI_CACHE_RETENTION`，彈性較大，但行為較不透明。
2. **沒有 `Models` 集合與 auth 子系統**。Pi 的 `Models` 把路由、auth 解析、OAuth refresh、`CredentialStore` 都放在模型層；本框架遵守「Kernel 無全域 registry」，`ai.ChatModel` 是單一模型的介面，`provider.FromEnv` 只選一個，金鑰歸應用程式或 LLM Proxy。若日後支援訂閱制 OAuth，Pi 的「`modify` 是唯一寫入路徑、鎖內 double-check、refresh 開始後忽略取消」三條規則值得照搬。
3. **串流合約同構、表達不同**。Pi 是帶共用活 `partial` 的事件流加 `result()`；本框架是 `iter.Seq2[Chunk, error]`，以 `Index` 定位、`ai.Accumulator` 組裝，不分享可變狀態。兩者都遵守「錯誤是資料」與「無效的工具參數交給驗證回報」（Pi 的 `argumentsError`、本框架保存成 JSON 字串）。
4. **跨 provider 正規化幾乎一對一**：`ai.Normalize` + `transcript.Prepare`／`SplitErrorImages` 對應 Pi 的 `transformMessages`／`splitErrorToolResultImages`（丟棄他人 thinking、tool call ID 轉換、補合成結果、圖片以文字代替）。主要差異：Pi 以 `provider+api+model` 判斷「同一個模型」，本框架依 signature 的**形式**判斷歸屬，因為同一個 provider 名稱可能走不同 API（OpenRouter、Azure）。
5. **保住 prompt cache 的目標相同，機制不同**。Pi 把 system message 做成 transcript 內的差異（`sections`、`toolsAdded/Removed`），再依模型能力原位送出或收合，Anthropic 還用原生 `tool_addition`／`tool_removal`；本框架以 `Loadout` Step 加尾端差異，停用的工具保留宣告。Pi 原生 inline tool 增減的做法，可以補上本框架目前「新增宣告必定讓 cache 失效」的缺口。
6. **重試**：`ai/retry` 的參數（2 秒起、上限 60 秒、jitter）取自 Pi。本框架包住時把 SDK `MaxRetries` 設 0，原本因此不再遵守 `Retry-After`；現已借鑑 Pi 的 `retryProviderRequest`：adapter 把 `retry-after(-ms)` 放進 `ai.APIError.RetryAfter`，`ai/retry` 取它與退避的較大者，超過 `MaxDelay` 就立即把錯誤交給外層（design.md 9.1）。
7. **目錄與成本**：內建目錄是 `ai/catalog`，資料取自 Pi 的目錄、寫成靜態的 Go 資料，provider 的建構子查表填入 `ModelInfo`（含 `Pricing`）；目錄沒有的模型由應用程式（欄位或 `provider.WithInfo`）或 proxy 的 `Catalog` 提供。OpenRouter 回報收費時以回報值為準，這點與 Pi 相同。Pi 的分段價格 tier 與 `cacheWrite1h` 已補上（只有一段的 `Pricing.LongContext`；`Usage.CacheWriteLong` 配 `Pricing.CacheWriteLong`，價格由目錄給、不寫死 2 倍）；`totalFromProvider` 旗標，以及靜默 overflow 偵測（`usage.input > contextWindow`，本框架的 `internal/overflow` 只比對錯誤訊息），都是可以直接補上的小功能。
8. **thinking 與路由**：本框架的 `ai.Thinking` 有 default、off 與六個依序排列的等級（minimal／low／medium／high／xhigh／max）；模型沒有的等級由 `internal/effort.Clamp` 取**較低**的最近等級（Pi 先往上），寧可少想也不默默多花錢。各模型支援的等級依模型 ID 寫在 `internal/gpt`、`internal/claude`，不像 Pi 的 `thinkingLevelMap` 放進目錄，也沒有 `providerThinkingLevel` 記錄；模型路由靠包住 `ChatModel` 的 Model（Router、`ai/fallback`），沒有 Pi virtual model 那種「選擇」與「派送」分開記錄的設計。DeepSeek Harness 則是直接以 `llm-pi-ai` adapter 包 pi-ai 當作多 provider 後端（[deepseek-harness-llm.md](deepseek-harness-llm.md)），借用最完整。
