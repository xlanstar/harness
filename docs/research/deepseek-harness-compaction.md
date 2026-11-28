# DeepSeek Harness：壓縮

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 如何在 context 接近上限時縮減送給模型的歷史：壓縮的 seam 與資料模型、自動觸發與 overflow 恢復、範圍與摘要的選擇、model-free 的 tool-result pruning 與 image offload、手動 `/compact`、模型切換時的檢查，以及這一切與 request series / prompt cache 的互動。主要來源：`docs/subsystems/compaction.md`、`packages/compaction/*/README.md` 與 `compaction-basic/src/{index,region,summarizer}.ts`、`docs/agent-lifecycle.md`、`docs/upgrade-guide/v0.2.1-alpha.4/model-switch-compaction/guide.md`、`docs/upgrade-guide/v0.2.1-alpha.2/sdk-minimal-image-compaction/guide.md`，以及 `.agents/notes/` 下的相關決策。

## 1. 元件與責任劃分

壓縮在 dsh 中是**一個可選的 capability，不是 agent-loop 主幹的一部分**（`docs/subsystems/compaction.md`），所以它的詞彙不在 core。整體依 capability seam 切分：

| Package | 角色 | 責任 |
|---|---|---|
| `packages/compaction/compaction`（`ctx.compaction`） | Service Definition | 抽象 `CompactionEngine`、`compaction/*` 事件（declaration merging 進 `SessionEventMap`）、`CompactionResult`、checkpoint source、tool-pairing 邊界 helper |
| `packages/compaction/compaction-basic` | Service Provider（唯一官方後端） | 觸發政策、門檻與保留量、範圍選擇、region transaction、以模型摘要 |
| `packages/compaction/compaction-tool-result-pruner`（`ctx.toolResultPruner`） | 可選的 companion | 確定性地截斷過大的 tool result（不呼叫模型） |
| `packages/compaction/compaction-image-offload` | 可選的 recovery 插件 | 把超過 route 預算的舊圖片永久換成文字占位 |
| `packages/compaction/command-compact` | 人類 Consumer | `/compact` 指令 |
| `ctx.tokenMeter`（`packages/llm/token-meter`） | 量測服務（不屬於壓縮 seam） | 估算 request 與每個 surface 節點的 token；壓縮 seam 自己**不擁有任何計價 API** |

兩個刻意的偏離與保留：

- **Seam 依賴 `dsh-session` 與 `dsh-llm`**：一般的 Cordis-only 建議在此不適用，因為三個操作都作用於 agent 擁有的 `Session`，摘要使用 `ContentBlock` 詞彙（`packages/compaction/compaction/README.md`）。
- **不把唯一後端折回 seam package**：`.agents/notes/rejected/simplification/2026-07-19-fold-compaction-package-split.md` 提議合併，但以「計畫中還有其他後端」否決。`summarize()` 是 `compaction-basic` 唯一的 subclass hook，template 或遠端摘要器只需覆寫它，觸發、保留、計價仍沿用。

## 2. 資料模型：鎖、摘要與一次 surface 變更

### 2.1 事件

| 事件 | 角色 |
|---|---|
| `compaction/start { turn }` | 取得**記錄在日誌中的鎖**；`turn` 為數字代表自動壓縮所屬的 turn，`null` 代表獨立的手動嘗試 |
| `compaction/summary { summary, rawOutput?, llmStreamCall?, shadowedRange, shadowedSeqs, shadowedTokenCount, provider, model, maxTokens?, usage? }` | 安全的摘要投影與完整的呼叫信封；讓這次一次性 request 可由「日誌 + 程式碼」重建 |
| `compaction/end { turn, error? }` | 釋放鎖；`error` 表示失敗的嘗試 |
| `compaction/prune` | shadow-price 事件：緊接在一次 replace 之前，為被遮蔽的節點計價，讓純 fold 的消費者不需逐節點狀態就能扣除 |
| `image/offload { targets }` | 由 image-offload 插件宣告；指出要省略的圖片位置（見第 7 節） |

這些事件**全部是 log-only**。`SurfaceEventType` 是封閉的 union（只有產生訊息的事件能帶 `surfaceOp`），所以摘要本身搭在一則 `user/message` 上，帶 `surfaceOp: { op: 'replace', startSeq, endSeq }`——這是摘要壓縮**唯一**的 surface 變更。歷史決策（`.agents/notes/archived/feature/2026-06-18-compaction-capability-seam.md`）認為這不是權宜之計：「摘要本來就是 user-role 的 context」。`deriveMessages()` 之後產出 `[摘要 user 訊息, ...保留的節點]`，被遮蔽的原始事件仍留在日誌，重播是確定的。

替換用的 `user/message` 一律以 `compactCheckpointSource(compactionId, sourceCommandId?)` 建立 source；client 與 wire 端從不依賴 Cordis 的子路徑 `@deepseek-ai/dsh-compaction/checkpoint` import `isCompactCheckpointSource()`，因此不論哪個後端產生、經過持久化或 clone，都能辨識摘要節點。

### 2.2 Region transaction（鎖即交易）

```mermaid
sequenceDiagram
  participant B as compaction-basic
  participant S as Session log
  participant L as ctx.llm
  B->>S: 驗證範圍（tool pairing 平衡）與 live lock
  B->>S: compaction/start（同步 append，先於任何 await）
  B->>L: summarize()（帶 signal）
  alt 摘要失敗
    B->>B: compaction/summary-error waterfall（可記錄 durable 修復後重試）
  end
  B->>S: 重新驗證穩定性（自動：整個 surface；手動：所選 span）
  B->>B: 拒絕沒有縮小的摘要
  B->>S: compaction/summary
  B->>S: user/message（surfaceOp replace = 唯一的 surface 變更）
  B->>S: compaction/end（恰好一次關閉嘗試）
```

不變量與理由：

- **鎖包住整個操作，最後才釋放**：中途 crash 會留下「沒有對應 end 的 start」（可偵測的孤兒鎖），而不是一個謊稱已完成的 `compaction/end`。關閉失敗時刻意留下會阻擋的孤兒。
- **鎖的有效期以 lifecycle 為界**：tail 檢查找最後一個未配對的 start 與最新的 `session/end-seed`；在 end-seed 之後的未配對 start 是 live（回報 `busy`），之前的則是上一個行程的陳舊證據，忽略。live bracket 不可跨越 `turn/start` / `turn/end`。
- **start/end 是時間點，不是排他容器**：手動壓縮摘要期間，閒置的 `inject()` 可以在兩個標記之間附加 context；手動路徑只重新驗證所選 span，因此注入的 context 會保留在替換 checkpoint 之後。
- **`shadowedRange` 是 surface 位置的 span，不是 seq 區間**：先前的 replace 會把新的高 seq 摘要放在舊位置，所以 `start` 可能大於 `end`；權威集合是 `shadowedSeqs`。

### 2.3 `CompactionEngine` 的三個操作

| 操作 | 呼叫者 | 語意 |
|---|---|---|
| `compactIfNeeded(agent, trigger, signal)` | 自動政策 | `trigger` 為 `'pressure'` 或 `'context-overflow'`；無安全範圍時回傳 `null`；介面只表達**意圖**，不暴露 token 計算 |
| `compactNow(agent, signal, sourceCommandId?)` | `/compact` 等 | 閒置時做一次有用的縮減，即使低於門檻；無可壓縮內容時不寫入任何東西 |
| `compactRegion(start, end, agent, signal?)` | 明確指定範圍 | inclusive 的 surface 位置範圍，兩端都必須 tool-pairing 平衡 |

`toolPairingBalancedBefore/After(session, seq)` 由 seam 匯出：安全的切點不能有尚未回答的 assistant tool call 橫跨；平衡依 **surface 順序**計算（不是 seq 順序），以每個 replace generation 重建的 cut-balance cache 回答。

## 3. 自動觸發

`compaction-basic` 在 `auto: true`（預設）時註冊三個 listener（`packages/compaction/compaction-basic/src/index.ts` 的 `_registerAutomaticCompaction()`）：

| 時機 | Listener | 量測基準 | 失敗時 |
|---|---|---|---|
| 每個 proposed step 之前 | `agent/pre-step`（在 `next()` 之前執行） | 最新**已提交**的 routed `request/header` + 目前 surface | 警告後繼續 turn；同一 route 的設定錯誤只警告一次 |
| 模型切換、新 header 寫入前 | `agent/request`（`prepend: true`，先等 routing listener 選定目的地） | **目的地** route 的容量與政策 | 拋出 `MODEL_SWITCH_COMPACTION_FAILED`，保留舊 header |
| 已確認的 context overflow | `agent/request-error`（只處理 `CONTEXT_WINDOW_EXCEEDED`） | 繞過門檻與保留預算 | 保留原始 provider 錯誤（除非已有 durable 進展） |

```mermaid
flowchart TD
  P[agent/pre-step] --> M{measure ≥ threshold?}
  M -- 否 --> N[next()]
  M -- 是 --> PR[toolResultPruner.pruneSession]
  PR --> M2{重新量測 ≥ threshold?}
  M2 -- 否 --> N
  M2 -- 是 --> R[selectCompactableRange + compactRegion]
  R --> M3{仍 ≥ threshold 且 attempt ≤ compactionRetries?}
  M3 -- 是 --> R
  M3 -- 否 --> N
```

### 3.1 為什麼在 pre-step，而不是在 request 上

`.agents/notes/archived/architecture/2026-07-10-after-call-compaction-pressure-and-overflow-recovery.md`：在續行邊界上，前一則 assistant 輸出、所有 tool result、post-tool context 與 steering 都已 durable，壓力政策看到的是完整的成功狀態，不會把 tool call 與 result 拆開；而 `agent/request` 看到的是暫定的 request。沒有 header 的新 session 沒有已完成的 routed request，不做任何事。也因為 pre-step listener 在 `next()` 之前執行，loop 的 runtime-context fallback 與 system prompt reconciliation 都會看到壓縮後的 surface。

### 3.2 門檻與保留量

依 `.agents/notes/implemented/architecture/2026-07-20-routed-model-context-and-compaction-policy.md`：**容量是 adapter 擁有的 route 事實**（`resolveModelInfo()` 的 `context.contextWindow`），token meter 保持與模型無關、無設定，compaction-basic 擁有消費端政策，不另建一份模型 registry。

```
W = route 的 contextWindow，O = 有效 envelope 的 maxTokens（否則 adapter 預設，否則 0），B = headroomTokens（預設 65,536）
threshold = floor(min(W × thresholdRatio(0.8), W − O − B))
retain    = (W − O) × retainRatio(0.16)，或絕對的 retainTokens（二擇一）
```

- 第二個上限保證輸出滿額後仍有空間給壓縮本身的輸入與生成。
- 每次檢查都重新解析，route 或輸出上限改變立即生效。
- `modelPolicies[]` 以精確的 `{ provider, model }` 覆寫任一欄位（含摘要 target、`maxTokens`、`compactionRetries`、`maxOverflowRetries`）。
- 設定錯誤盡早失敗：未知欄位、重複 target、兩種 retention 同時設定、ratio 保留量 ≥ 門檻 ratio，在載入時就拒絕；需要容量才能判斷的錯誤則在第一次使用該 route 時拋出 target-specific 錯誤。缺少容量的 adapter 仍是合法 route：自動路徑只警告並繼續，overflow 恢復不需要容量資訊仍可運作。

## 4. 範圍選擇

`selectCompactableRange(session, measurement, retainTokens)`（`src/region.ts`）：

1. 要求 token meter 的節點順序與目前 surface 完全一致，否則視為 bug 拋錯。
2. 起點是**第一個非 system 節點**——surface node 0 的 system prompt 永不被遮蔽；之後 in-history 附加的 system 節點則是一般歷史，可被遮蔽。
3. 從尾端往回累計 token，直到達到 `retainTokens`，得到保留尾段的起點。
4. 若該切點不平衡，**向前移動**（擴大保留尾段）直到 `toolPairingBalancedBefore` 成立。
5. 沒有可壓縮的內容就回傳 `null`。

邊界保留 tool call/result 配對，但**不保留整個 turn**：一個超大 turn 中較早、已關閉的 step 也能被壓縮。Overflow 恢復以 `retainTokens = 0` 呼叫，得到「保留最新的不可分割單元」之外最大的平衡頭部範圍。

無法處理的情況（`compaction-basic/README.md`「Known Limitations」）：system prompt、工具宣告、session 前綴本身過大；不可分割的非 tool 節點（例如貼上的超大 `user/message`）；以及截斷後剩餘部分仍過大的 tool 單元。

## 5. 摘要

### 5.1 Target 選擇

`summarizeWithLlm`（`src/summarizer.ts`）依序選擇：設定的 `summarizationProvider/Model`（須成對設定）→ 最新 routed request 的 target → `AgentOptions` 的 provider/model；都沒有就拋出明確的錯誤。呼叫直接走 `ctx.llm.stream()`，**不經過** loop 專屬的 `agent/request` 擴充點，`GenerateOptions.purpose = 'compaction'`，並轉傳 signal。

### 5.2 重播前綴以重用 KV cache

`.agents/notes/archived/bug-fix/2026-07-21-compaction-summary-prefix-cache-reuse.md` 把摘要指令從前面（獨立的 system prompt）移到**最後一則 user 訊息**。輸入是：

```
[node 0 的 system/message（逐位元組相同）]
[被遮蔽範圍的訊息，經 deriveEventMessage，含其中的 in-history system 節點]
+ header 的 active tools（即使摘要器不會呼叫工具，也必須帶上以對齊 token 序列）
+ Session.toolHistory()（讓 runtime 投影 deferred / retained 宣告）
[user] COMPACTION_INSTRUCTION
```

因為自動壓縮總是從 surface 頭部起算，被遮蔽範圍正是上一次 routed request 的頭部，整段前綴都能命中 cache，只有尾端指令與摘要輸出不在 cache 中。手動的中段 `compactRegion` 仍然正確，但放棄重用；設定不同的摘要模型也是明確的取捨，不是缺陷。

### 5.3 指令與輸出

- 固定的 Markdown 結構：Primary Request and Intent、Key Technical Concepts、Files and Code、Errors and Fixes、Pending Jobs、Current Work、Next Step、Critical Context；空節寫 `(none)`，不可省略。
- **迭代合併**：若對話中已有 `<compacted-summary>`，那是先前的 checkpoint，不可原樣複製，要保留仍然成立的、丟掉過時的、合併成單一摘要。
- **英文工程語域**：`.agents/notes/archived/bug-fix/2026-07-31-english-compaction-checkpoints.md` 指出，checkpoint 會成為後續 request 的 durable 前綴；多語對話若讓摘要大量使用對話語言，這種語言會跨壓縮週期殘留並影響模型的推理語域。因此要求英文，但精確字面值（路徑、指令、錯誤字串、識別字）保持原樣。
- 只有回傳的文字進入 checkpoint（不含 reasoning 與 tool call）；圖片輸出以 `UNSUPPORTED_CONTENT` 失敗而不是靜默消失。替換訊息為固定前言 + `<compacted-summary>…</compacted-summary>`；前言告訴模型「視為既定背景、直接延續、不要提及 checkpoint」。原始摘要另存在 `compaction/summary`。
- **拒絕不會縮小的摘要**；pressure 路徑在仍高於門檻時最多再壓 `compactionRetries`（預設 1）次，用盡仍未降到門檻就拋錯（pre-step 會把它降級為警告）。

## 6. Tool-result pruner

`compaction-tool-result-pruner` 只在**觸發已成立之後**、範圍選擇之前執行；低於壓力的對話永遠不被修改（`packages/compaction/compaction-tool-result-pruner/README.md`）。

- **確定、一次收斂**：文字超過 `thresholdChars`（8,192 code points）的 tool result 換成 head（4,096）+「middle pruned」標記 + tail（1,024）；設定驗證保證輸出 ≤ 門檻且嚴格小於輸入，不會成長或重複改寫。以 Unicode code point 切割，不會拆開 surrogate pair（grapheme 仍可能被切）。
- **重播安全**：每個替換是新附加的 `tool/result`，保留原事件除 `content` 外的所有資料（call、step、錯誤、metadata），以 `sourceEventSeqs` 引用原事件；圖片等非文字區塊保持相對位置與既有的 offload 選擇。
- **Shadow price**：每個替換之前先寫 `compaction/prune`，以注入的 token meter 為被遮蔽節點計價。
- 剪完後 compaction-basic 以同一個 meter 重新量測；若已低於門檻，**完全不呼叫摘要模型**。
- 替換被拒時整個 pass 同步失敗，已提交的替換保留。

## 7. Image offload

圖片是「另一個容量維度的壓縮」：provider 拒絕 request → 縮減 durable 歷史 → 重試。

- **Adapter 只投影、不決定**：可處理圖片的 route 在 request 時檢查 `LlmImageRequestBudget`；超出時以 `IMAGE_OFFLOAD_REQUIRED` 失敗，並在 `LlmFailure.offloadImages` 指出還要省略幾張最舊的圖片。沒有任何元件在送出前預先規劃 offload。
- **Recovery**：`compaction-image-offload` 在 `agent/request-error` 上依模型 request 順序走訪 surface，跳過 assistant 節點與已標記的圖片，選出所需數量，附加一個 `image/offload` 事件後回傳 `retry`；**不消耗 provider retry 預算**、不記 `llm/retry`。沒有可省略的圖片時就交給下游。
- **只前進、不回退**：預算變大、換 route 或壓縮降低總量後，已省略的圖片不會恢復，因此模型可見前綴與 cache 前綴只會往前移動。省略的圖片以文字占位，指出附件與可讀取的唯讀路徑。
- **設計演進**：先前的設計（`.agents/notes/archived/architecture/2026-09-02-durable-image-offload.md`）以 `surfaceOp: replace` 寫入整則標記過的訊息副本並付 shadow price；現行設計（`.agents/notes/implemented/architecture/2026-09-10-image-offload-events.md`）改為專用的 `image/offload` 事件，只記錄 `{ seq, imageIndexes }`，保留訊息與節點 identity、不帶 `surfaceOp`，以 session 的 message projection 實作（`imageOffloadProjection`）。否定「每次 request 重新計算省略前綴」的理由：換 route、inline fallback 或壓縮可能讓已省略的圖片回來，模型可見的圖片集合就取決於未記錄的 request 準備過程。
- **摘要失敗也能恢復**：摘要 request 不經過 agent 的 error waterfall；compaction-basic 保留完整的 `LlmFailure`，檢查取消與選擇穩定性後，同步分派 `compaction/summary-error`，image-offload 只在所選範圍內記錄省略並回傳 `true`；後端重新推導並重新計價輸入（含 shrink 基準）後重試。每次重試都必須多省略一些，耗盡時交出失敗。已記錄的省略在之後的失敗或取消中仍有效。

## 8. 重試條件

Overflow 恢復（`agent/request-error`）的規則：

| 條件 | 結果 |
|---|---|
| 不是 `CONTEXT_WINDOW_EXCEEDED`，或已取消 | `next()` |
| 本 agent 的 overflow 重試次數 ≥ `maxOverflowRetries`（預設 1） | `next()`，保留原錯誤 |
| `compactIfNeeded('context-overflow')` 之後 `surface.replaceGeneration` 前進 | `{ kind: 'retry' }`，計數 +1 |
| 壓縮拋錯，但 pruning 已讓 `replaceGeneration` 前進 | 仍然 `retry`——已落地的 durable 縮減就是重試的證明 |
| 回傳了結果但沒有替換，或 generation 未前進 | `next()` |

計數在任何成功的 `assistant/message`（即使同一 turn 內工具續行）或 agent 回到 idle 時清除。重試**在同一個開啟的 step 內**進行：失敗的 attempt 以 `assistant/attempt` 結算，下一個 attempt 重新 `prepareCall()`、依實際 surface reconcile 同一份 rendered assembly，不重跑 assembly、`agent/pre-step` 或 user admission（`docs/agent-lifecycle.md`、`packages/core/agent-loop/src/agent.ts` 的 `step()` 迴圈）。`docs/subsystems/compaction.md` 的措辭是「after the failed step closes」，與程式碼中 step 內的 `continue` 不完全一致（未確認是否指 attempt）。

以 **generation 而非回傳值**作為重試依據的理由：只有 durable 的 surface 變化能保證下一次 request 真的不同；沒有替換的「結果」不能授權重試，而只有 pruning 的進展即使沒有 `CompactionResult` 也能授權。

## 9. 手動壓縮：`compactNow` 與 `/compact`

- `compactNow()` 以 `agent.runMaintenance()` 執行，作為 turn 之間的 agent 維護工作：同步保留閒置 admission，選擇範圍（無用則不寫入、回傳 `null`），寫入 `turn: null` 的獨立 bracket，然後摘要；結束後先 flush 關閉的嘗試，才釋放 admission。期間送出的 prompt 照常被接受，依 FIFO 在壓縮結束後才開始。
- 預期的失敗以 `ManualCompactionError` 的封閉代碼表示：`busy`（不留紀錄）、`cancelled`、`changed`（所選 span 在摘要期間改變）、`summary`（無法產生有用摘要）、`commit`（可能已部分變更）、`persistence`（記憶體內已關閉但 flush 失敗）。只有 `compaction/start` 之後的失敗會記為帶 `error` 的 `compaction/end`；取消在必要清理後拋出**原本的** abort reason。
- `command-compact` 只依賴 `compactNow()`，因此可搭配任何後端；把各代碼轉成穩定的使用者訊息（例如 `No compactable history yet.`），不吃掉一個模型 turn。`command/run` / `command/done` 是 log-only，`command/done.sourceEventSeq` 指向 `compaction/summary`，讓 UI 不必解析文字就能把指令與 checkpoint 關聯。SDK 的 prompt 文字不會執行 `/compact`（`sdk-minimal-image-compaction` upgrade guide）。

## 10. 模型切換時的壓縮

`docs/upgrade-guide/v0.2.1-alpha.4/model-switch-compaction/guide.md` 與 compaction-basic README「Switching models」：

1. `agent/request` listener 以 `prepend: true` 包住 routing listener，先 `await next()` 取得最終目的地；此時已提交的 header 仍指向**能摘要這段歷史的舊模型**。
2. 若 provider 或 model 改變，以「舊 header + 新 config」呼叫 `compactPressure(..., requireBelowThreshold = true)`，用**目的地**的容量、輸出保留與政策量測。
3. 需要壓縮時，摘要使用先前的 routed 模型及其設定（明確設定的摘要 target 仍優先）。
4. 歷史必須降到目的地門檻以下才放行；否則拋出 `MODEL_SWITCH_COMPACTION_FAILED`，舊 header 保持不變，已完成的 pruning 或 checkpoint 保留。

這也意味著：目的地必須有已註冊的 adapter、宣告容量，且壓力預算有效——即使歷史很短也一樣；預設 65,536 的 headroom 放不進 64k 以下的 window，需以 `modelPolicies[].headroomTokens` 調整。`auto: false` 關閉此檢查（連同自動壓縮與 overflow 恢復）。

## 11. 與 request series / prompt cache 的關係

dsh 把 cache 影響當作一級的設計輸入，每個 package README 都有「KV Cache effect」一節。壓縮相關的規則可整理為：

| 動作 | 對 cache 的影響 | 對 request series 的影響 |
|---|---|---|
| 摘要替換 | 從第一個被遮蔽的 token 起失效；之前的前綴（node 0）仍可重用 | `replaceGeneration`、`contentGeneration` 前進 → 下一個 request 是新 series（`request/header` reason `series`） |
| Tool-result prune | 從被替換的 tool result 起失效 | 同上 |
| Image offload | 從第一則改變的訊息起失效 | `contentGeneration` 前進（不是 replace）→ 新 series |
| 摘要呼叫本身 | 重播前綴，命中上一個 request 的 cache | 不屬於對話 series |
| 模型切換 | 新模型本來就沒有 cache | 不算新 series |

新 series 的連鎖效果（見 [deepseek-harness-context.md](deepseek-harness-context.md) 第 4 節）：

- **System prompt**：在 in-history route 上，若有效文字不同就把 prompt 收斂回 node 0；若相同則**不動**（`.agents/notes/implemented/bug-fix/2026-10-22-series-start-unchanged-prompt-prefix.md` 修正前，一次 prune 讓 cache 命中率從約 99.9% 掉到 0.16%）。壓縮可能遮蔽 in-history 附加的 prompt 節點，使有效文字退回較舊版本，此時 head 會在 user admission 之前被改寫。
- **工具宣告**：`Session.toolHistory()` 在明確的 series 開始時重建 deferred / retained 宣告。
- **Context 注入者自我修復**：runtime context、skill catalog、`AGENTS.md` baseline 都以「目前 surface 上可見的版本」為比較基準；被壓縮遮蔽後，下一步自動重發。壓縮器不需要知道它們。
- **Token 計量**：`dsh-token-meter` 把 usage 錨定在成功 `assistant/message` 之前的 surface，被替換節點以相鄰的 shadow-price 事件扣除。摘要呼叫不產生 `assistant/message`，所以只看 provider 回報值的 context meter 會在壓縮後「凍結」；修正方式是另發布 `projectedTokens`＝最近一次 provider 樣本 + 之後 surface 增減的啟發式重新計價，只估算差量、錨點仍是 provider 精確值（`.agents/notes/archived/bug-fix/2026-08-05-context-meter-blind-to-compaction.md`）。

## 12. 已知限制與提案中的方向

- Meter 是固定的啟發式估算（缺少 provider usage 時以字元數加結構開銷），只有宣告 request-image pricing 的 route 才有精確的圖片 token。
- Overflow 的分類依賴 adapter 維護的錯誤文字正規化（兩個 DeepSeek adapter 都正規化為 `CONTEXT_WINDOW_EXCEEDED`）。
- **提案：Recallable compaction**（`.agents/notes/proposed/feature/2026-07-06-recallable-compaction.md`，狀態 proposed）。問題：摘要不帶任何指向被遮蔽內容的參照，模型無法讀回；每次壓縮都改寫頭部 checkpoint，前綴 cache 全失；舊摘要被一代代重新摘要。提案把 checkpoint 拆成兩類：**凍結的 index stub**（每個 chunk 一個、約 100–200 token、含關鍵字與由程式組成的 `history_read` 指標，提交後永不改寫）與**唯一可變的 state checkpoint**（工作記憶），並以 `history_read` 工具讓模型讀回原文；以「壓縮後大小必須嚴格小於壓縮前」作為整個 pass 的膨脹防護。此提案尚未實作。

## 對照本框架

1. **Kernel 的職責邊界相近**：本框架 Kernel 只負責 `Compact` Command 的檢查、寫入與投影，策略交給 `extension/compact`（design.md 4.9、7.5）；dsh 也把壓縮做成可選 capability，Service Definition 只有意圖層級的介面，策略在 `compaction-basic`。差異在於 dsh 的「鎖」是日誌中的 `compaction/start`/`end` bracket，本框架以 `Base`（最新 Compaction）做樂觀並行檢查、過期就回 `ErrStaleCompaction`，不需要孤兒鎖的偵測與 lifecycle 邊界判斷，較簡單。
2. **觸發點對應**：dsh 的 `agent/pre-step` 壓力與 `agent/request-error` overflow，對應本框架的 `BeforeModel` 與帶 `ModelPoint.Overflow` 的那一次。兩者都以「durable 變化才重試」為原則（dsh 看 `replaceGeneration`，本框架看是否寫入了 Compaction）、每次呼叫最多重試一次；dsh 額外承認「只有 pruning 的進展」也足以授權重試，本框架若在 overflow 時以 `EditContext` 遮蔽工具結果，可考慮同樣視為進展。
3. **System prompt 與前綴**：dsh 的壓縮範圍從第一個非 system 節點起算，node 0 永不被摘要，只在新 series 且文字不同時才收斂；本框架則在 Compaction 時以「當下應有的 Loadout 快照」重建前綴並丟棄已停用的宣告（design.md 7.5）。本框架「壓縮本來就重建前綴」的立場較直接；dsh「文字相同就不動 node 0」的事故教訓提醒我們：快照若與先前前綴逐位元組相同，不應產生任何差異。
4. **摘要呼叫重播前綴以命中 cache**：dsh 把摘要指令放在最後一則 user 訊息、逐位元組重播 system 與 tools，使摘要呼叫成為原 request 的前綴延伸；本框架的 `compact.Model(m)` 以 `compact.Transcript` 把訊息轉成純文字送出（`extension/compact/model.go`），不會命中原 request 的 cache。dsh 的做法是值得借鑑的成本最佳化，且不影響正確性（代價是摘要 `Func` 需要拿到原 request 的 system 與 tools）。
5. **Model-free 的先行縮減**：dsh 的 tool-result pruner 只在觸發成立後執行、可完全省掉摘要呼叫、以新 `tool/result` 引用原事件；本框架有 `extension/toolresult`（寫入時截斷）與 `EditContext`（之後遮蔽），9.5 也提到「先以 `EditContext` 遮蔽舊工具結果，不夠才摘要」的組合方式。dsh 的「先剪、重新量測、仍不夠才摘要」順序可作為官方 `compact` 的預設選項參考。
6. **圖片與模型切換**：dsh 有獨立的 image offload（adapter 回報需省略的數量、durable 且只前進）與模型切換前以目的地容量檢查並用舊模型摘要；本框架目前在 design.md 中沒有對應機制（切模型是 `Config` Command）。若支援容量差異大的模型切換，「以舊模型、在新 header 寫入前壓縮到目的地門檻以下，失敗則保留舊設定」是可直接沿用的規則。
7. **失敗紀錄**：兩者都把失敗記在日誌（dsh 的 `compaction/end{error}`，本框架的 `compact.failed` Custom Step），crash 後不會盲目重試；dsh 對手動壓縮另有封閉的錯誤代碼集，方便 UI 呈現。
8. **刻意不採用**：dsh 的 region transaction 涉及鎖、span 重新驗證、`compaction/summary-error` 同步 waterfall、shadow-price 事件等多個協議，源於其 surface 以位置替換、事件可交錯寫入；本框架以 Path 投影與 Command 序列化（Run 中排到安全點）避開了大部分並行情境，不需要引入這些機制。
