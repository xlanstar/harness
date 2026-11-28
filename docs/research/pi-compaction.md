# Pi：壓縮

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

本文整理 Pi 的兩種摘要機制：**compaction**（context 太長時把舊歷史換成摘要）與 **branch summarization**（`/tree` 離開分支時把被放棄的路徑摘要後帶到新位置）。兩者都建立在 [pi-session.md](pi-session.md) 的 append-only 樹與投影之上。主要來源：

- `packages/coding-agent/docs/compaction.md`、`docs/sessions.md`、`docs/settings.md`
- `packages/coding-agent/src/core/compaction/compaction.ts`、`branch-summarization.ts`、`utils.ts`
- `packages/coding-agent/src/core/agent-session.ts`（`_checkCompaction`、`_runAutoCompaction`、`compact`、`navigateTree`）
- `packages/coding-agent/src/core/extensions/types.ts`（`session_before_compact` 等事件）
- `packages/ai/src/utils/overflow.ts`（`isContextOverflow`、`isRecoverableLength`）

---

## 1. 元件與責任劃分

**問題**：長時間的 coding session 會超過模型的 context window。直接截斷會讓模型忘記目標與已改過的檔案；整段重送又會被 provider 拒絕。而且「超過」不一定事先看得出來——有的 provider 回錯誤、有的默默截斷、有的回 `stopReason: "length"`。

**Pi 的解法**：把「準備（純函式）」、「摘要（LLM 呼叫）」、「寫入與投影（SessionManager）」、「何時觸發（AgentSession）」四件事拆開，並在準備與寫入之間開一個 Extension 攔截點。

| 層 | 位置 | 責任 |
|---|---|---|
| 觸發與協調 | `AgentSession`：`_compactBeforeNextAssistantResponse`、`_checkCompaction`、`_runAutoCompaction`、`compact()` | 判斷是否壓縮、overflow/length recovery、發事件、寫入 entry、重新投影、決定是否重試 |
| 準備 | `compaction.ts`：`prepareCompaction`、`findProjectedCutPoint`、`estimateProjectedContextTokens` | 純函式：從分支 entry 算出切點、要摘要的訊息、前次摘要、檔案操作 |
| 摘要 | `compaction.ts`：`compact`、`generateSummaryWithUsage`、`completeSummarization` | 序列化對話、呼叫 LLM、合併 split turn、附加檔案清單 |
| 共用工具 | `utils.ts` | `serializeConversation`、`FileOperations` 追蹤、`SUMMARIZATION_SYSTEM_PROMPT` |
| 分支摘要 | `branch-summarization.ts` | 找共同祖先、在 token 預算內收集、產生 branch summary |
| 持久化與投影 | `session-manager.ts`：`appendCompaction`、`buildContextEntries` | 寫 `CompactionEntry`（含 system checkpoint），投影時以摘要取代舊歷史 |

檔頭註解明說：「Pure functions for compaction logic. The session manager handles I/O」。壓縮從不刪除 entry，只是再 append 一筆「從這裡開始，舊的用摘要代替」的投影指令。

---

## 2. 觸發：何時壓縮

### 2.1 門檻

```ts
shouldCompact = enabled && contextTokens > contextWindow - reserveTokens
```

| 設定 | 預設 | 意義 |
|---|---|---|
| `compaction.enabled` | `true` | 只關自動壓縮；`/compact` 仍可用 |
| `compaction.reserveTokens` | `16384` | 剩餘空間低於此值就壓縮；**只決定何時開始**，摘要請求的輸出上限另以模型 output limit 計算（#9512，`generateSummary` 的 `_reserveTokens` 參數已不使用） |
| `compaction.keepRecentTokens` | `20000` | 保留不摘要的近期 token 數 |
| `compaction.modelOverrides["provider/modelId"]` | — | 每個模型各自覆寫 reserve / keep，兩欄各自 fallback；`enabled` 維持全域 |

### 2.2 Token 估算

`estimateContextTokens`：取**最後一個有效 assistant 的 usage**（排除 aborted、error、全零），加上它之後訊息的估算；沒有 usage 時全用估算。估算是 `chars / 4`（圖片固定算 4800 字元，`estimateTokens`），刻意偏高。

`estimateProjectedContextTokens` 再加一道保護：若在該 usage 之後路徑上出現 `context_edit` 或 `compaction`，usage 反映的是**舊的、較大的** context，不能信任，改為整份投影重新估算（system 訊息只算重播後的目前版本一次）。

### 2.3 三個檢查點

```mermaid
sequenceDiagram
  participant U as 使用者
  participant S as AgentSession
  participant L as agent loop
  U->>S: prompt
  S->>S: ① _prepareRun → _checkCompaction(lastAssistant)
  S->>L: run
  loop 每個 turn
    L->>L: assistant 回覆、工具結果寫入
    L->>S: ② prepareNextTurnWithContext → 門檻檢查
  end
  L-->>S: agent_end
  S->>S: ③ _checkCompaction(final message)：overflow / length / threshold
```

| 檢查點 | 程式位置 | 檢查內容 | 重試？ |
|---|---|---|---|
| ① 新 prompt 前 | `_prepareRun` → `_checkCompaction(lastAssistant, false)` | 上一輪最後的 assistant（含 aborted）；接住使用者中斷後留下的大 context | 否（新 prompt 本身就會送出） |
| ② turn 之間 | `_installAgentNextTurnRefresh` → `_compactBeforeNextAssistantResponse` | 工具結果寫入後、下一次 assistant 回覆前，以投影估算比較門檻；virtual model 改在路由決定後對實際模型檢查 | 不需要（直接以新投影繼續） |
| ③ 低階 run 結束後 | `_handlePostAgentRun` → `_checkCompaction(message)` | overflow、recoverable length、threshold | overflow/length 可重試一次 |

② 是為了長的多輪工具迴圈：若只在 run 結束時檢查，一次 run 內累積的工具輸出就可能直接撞牆。文件註明：若這批工具結果已讓 run 結束、且沒有排隊訊息需要再回覆，就跳過此檢查。

### 2.4 `_checkCompaction` 的防誤觸條件

- **訊息來自別的模型就不判 overflow**：從小 window 模型切到大 window 模型後，舊模型的 overflow 錯誤不該觸發新模型壓縮。
- **訊息早於最新 compaction 就跳過**：避免壓縮剛完成、第一次 prompt 又被舊的 usage 觸發。
- 錯誤訊息或全零 usage 時改用估算，讓持續遇到 529 之類錯誤的 session 仍能壓縮；但估算所依據的 usage 若早於最新 compaction，同樣跳過。

---

## 3. Overflow 與 length recovery

**問題**：門檻是估算，實際請求仍可能超限。超限的表現依 provider 而異（`isContextOverflow`，`packages/ai/src/utils/overflow.ts`）：

1. 明確錯誤：錯誤訊息符合 overflow pattern（排除 rate limit 等非 overflow pattern）。
2. 靜默 overflow：`stop` 但 `input + cacheRead > contextWindow`（註解舉 z.ai）。
3. length 型 overflow：伺服器截斷輸入、輸出為 0（註解舉 Xiaomi MiMo）。

另外 `isRecoverableLength`：`stopReason === "length"` 且輸出 **低於** 模型原本的 `maxTokens`——代表不是輸出上限用完，而是 context 不夠放輸出。

**處理規則**（`_checkCompaction` 的 case 1、2）：

| 情況 | 動作 | `willRetry` |
|---|---|---|
| overflow 但回覆成功（`stop`） | 壓縮，保留已完成的回覆；不重試（`agent.continue()` 無法接在完成的回覆後） | false |
| overflow 錯誤或 recoverable length | 以 `context_edit(null)` 遮蔽失敗的 assistant 及其 tool results（`_omitRecoveryAttempt`），壓縮，成功才以新 run 重試 | true |
| 本輪已嘗試過一次 | 發 `compaction_end` + `session_compact_failed`，錯誤訊息建議縮小 context 或換大模型 | — |

`_overflowRecoveryAttempted` 在新的 user 訊息開始、或出現非 error / length 的 assistant 時重設，所以是「每個失敗點最多一次 compact-and-retry」，不會無限循環。

**順序不變量**（`docs/compaction.md`）：

```text
寫入最後的 assistant → turn_end → agent_end
→ append context_edit（遮蔽失敗嘗試）
→ session_before_compact → append compaction（成功時）
→ 以全新 run 重試
```

- 失敗的嘗試**仍留在原始紀錄**並且照常出現在 `turn_end`/`agent_end`；只是之後的投影看不到它。匯出、計費、歷史搜尋都還能看見。
- 遮蔽 assistant 時一併遮蔽**它的 tool results**：未配對的 tool result 會讓下一次請求失敗（#11227）。
- 壓縮失敗或被取消時，**保留遮蔽、不寫 compaction、不排內部重試**，排隊中的工作照一般規則處理。

---

## 4. 準備：`prepareCompaction` 與切點

`prepareCompaction(pathEntries, settings)` 是純函式，輸入目前分支、輸出 `CompactionPreparation`（或 `undefined` 代表無事可做，例如分支最後一筆已是 compaction）。

### 4.1 範圍

1. 先 `buildSessionProjection(pathEntries)`：在**已套用 context_edit 的投影**上工作，被遮蔽的 entry 不影響切點、摘要、token 估算。
2. 若已有前次 compaction（投影 index 0 且有訊息的那個），`previousSummary` 取其摘要，範圍從它之後開始——也就是前次的 **kept 區段**也會被納入這次的摘要範圍。這讓「上次保留下來的訊息」在下次壓縮時被併入摘要，而不是永遠以原文保留。
3. `tokensBefore` 由投影重新估算，反映實際被取代的 context 大小。

### 4.2 切點規則（`findProjectedCutPoint`）

```
從尾端往回累計 estimateTokens，直到 ≥ keepRecentTokens
  → 取「該位置或之後」最近的合法切點
  → 再往前吞掉不產生 context 的 metadata entry（遇到 compaction 或可見 entry 停）
  → 判斷是否 split turn
```

| 規則 | 理由 |
|---|---|
| 合法切點：user、assistant、bashExecution、custom、branchSummary、compactionSummary | 都是可以作為 context 起點的訊息 |
| **永不切在 toolResult** | tool result 必須跟在它的 tool call 之後；切在 assistant 上時其 tool results 自然被保留 |
| 尾端工具結果單獨就超過預算時，取最後一個切點（保留前面的 assistant tool call） | 不會因單一巨大結果退回「全部保留」 |
| 往前吞 metadata entry | model_change、label 等緊貼著保留區時一併保留，不被孤立在摘要側 |
| recovery 遮蔽尾段可前移一格 | 若切點之後只剩被遮蔽的 assistant 嘗試（加上不可見 metadata）、且沒有替換到輸入的 edit，切點前移，讓過大的輸入本身也能被摘要 |

### 4.3 Split turn

「user-message span」= 一則 user（或 custom、bashExecution、summary）訊息到下一則之間的所有 turn。正常情況切在 span 邊界；單一 span 就超過 `keepRecentTokens` 時，切點會落在 span 中間的 assistant，此時：

```
entries:  usr  ass  tool  ass  tool  tool | ass  tool
          └──── turnPrefixMessages ─────┘ └─ kept ─┘
isSplitTurn = true，messagesToSummarize = 之前的 span（可能為空）
```

`CompactionPreparation` 因此有兩組訊息：`messagesToSummarize`（完整的舊 span）與 `turnPrefixMessages`（被切開 span 的前半）。system 訊息與舊 compaction entry 一律排除（`getMessagesFromProjectedEntryForCompaction`），因為 prompt 狀態由 checkpoint 處理，不是對話內容。

---

## 5. 摘要生成

### 5.1 對話序列化

`serializeConversation` 把訊息轉成純文字而非保留成 chat 訊息：

```
[User]: …
[Assistant]: …
[Assistant tool calls]: read(path="foo.ts"); edit(path="bar.ts", …)
[Tool result]: …（超過 2000 字元截斷並註明截掉多少）
```

- **轉成文字是為了讓模型不要「接著對話」**，配合 `SUMMARIZATION_SYSTEM_PROMPT`：「Do NOT continue the conversation… ONLY output the structured summary」。
- **thinking 不納入**：provider 回傳的多是推理摘要，重播的 thinking 常不在模型實際 context 中，納入可能讓摘要請求比被摘要的 context 還大。
- tool result 截斷：`read`、`bash` 的輸出是 context 的大宗，摘要不需要全文。

### 5.2 Prompt 與累積式摘要

| 情境 | Prompt | 結構 |
|---|---|---|
| 首次 | `SUMMARIZATION_PROMPT` | Goal / Constraints & Preferences / Progress（Done、In Progress、Blocked）/ Key Decisions / Next Steps / Critical Context |
| 已有前次摘要 | `UPDATE_SUMMARIZATION_PROMPT` + `<previous-summary>` | 同上格式，規則：保留既有資訊、加入新進度、把 In Progress 移到 Done、更新 Next Steps |
| split turn 前半 | `TURN_PREFIX_SUMMARIZATION_PROMPT` | Original Request / Progress So Far / Context Needed to Continue；「只摘要上面明確出現的內容」 |
| `/compact <指示>` | 附加 `Additional focus: …` | — |

格式固定是為了讓摘要可被下一次 UPDATE 可靠地合併——累積式摘要需要穩定的「欄位」才能逐次更新。所有 prompt 都要求「保留精確的檔案路徑、函式名、錯誤訊息」。

split turn 時先產生歷史摘要（沒有舊 span 時沿用 `previousSummary` 或 `"No prior history."`），再產生 turn prefix 摘要，合併為：

```
<歷史摘要>

---

**Turn Context (split turn):**

<turn prefix 摘要>
```

兩次呼叫的 usage 以 `combineUsage` 合併。

### 5.3 摘要請求的防護（`completeSummarization`）

- `cacheRetention: "none"`：一次性 prompt 不寫 cache；沒有 sessionId 時給新的 `uuidv7()` 作路由 ID。
- 以 `retryAssistantCall` 包住：暫時性串流中斷照 `settings.retry` 重試，確定性錯誤與 abort 立即返回。
- **`stopReason: "length"` 視為失敗**（`getSummarizationFailure`）：截斷的摘要不得成為 checkpoint。
- 回覆含 tool call 視為失敗。
- 模型支援推理時沿用目前 thinking level。

---

## 6. 寫入 `CompactionEntry` 與投影

`compact()` 回傳 `CompactionResult { summary, firstKeptEntryId, tokensBefore, usage, details }`，由 `AgentSession` 呼叫 `sessionManager.appendCompaction(…)`：

- `systemMessage`：寫入當下以 `getCurrentSystemMessage(projection.messages)` 計算的**完整 prompt + 工具 checkpoint**。投影時它成為壓縮後 context 的 leading system 訊息，kept 範圍內的 system patch 被丟棄（見 [pi-session.md](pi-session.md) 第 6 節）。
- `firstKeptEntryId` 為 null 時寫入自己的 ID（retain-none）。
- `fromHook` 標示是否由 Extension 產生（舊欄位名）；`usage` 計入 session 費用。

壓縮後模型看到的：

```
[system checkpoint] [user: "The conversation history before this point was compacted…<summary>…</summary>"]
[firstKept 起的訊息…] [compaction 之後的訊息…]
```

寫入後 `_refreshFinalizedContext()` 以新投影覆寫 `agent.state.messages`，並估算 `estimatedTokensAfter` 回報給 UI。

---

## 7. File operations 追蹤

**問題**：摘要是自然語言，模型壓縮幾次後很容易忘記「讀過哪些檔、改過哪些檔」，接著重讀或漏改。

**解法**：從結構化資料（tool call 參數）而非摘要文字中萃取，並**跨壓縮累積**：

- `extractFileOpsFromMessage`：assistant 的 `read` / `write` / `edit` tool call 取 `path`；codemode 腳本的巢狀呼叫記錄在 tool result 的 `nestedCalls`，也一併萃取。
- `extractFileOperations`：再併入**前次 Pi 產生的** compaction 的 `details.readFiles` / `modifiedFiles`（`fromHook` 為 true 的不併，因為 Extension 的 `details` 格式由它自己決定）。
- `computeFileLists`：modified = edited ∪ written；readFiles 只列「讀過但沒改」的，排序後去重。
- `formatFileOperations`：以 `<read-files>`、`<modified-files>` 標籤附在摘要尾端，同時存進 `details`，供下次累積。

Branch summary 走同一套，累積來源是被摘要範圍內的 Pi 產生的 `branch_summary` entry。

---

## 8. Branch summarization

觸發：`/tree` 導航且使用者選擇摘要（`branchSummary.skipPrompt: true` 時預設不摘要）。流程見 [pi-session.md](pi-session.md) 7.1，摘要本身：

1. **收集**（`collectEntriesForBranchSummary`）：舊 leaf 走回與 target 的最深共同祖先。**不在 compaction 處停下**——舊分支上的 compaction 摘要本身就是有價值的 context。
2. **預算內準備**（`prepareBranchEntries`）：
   - 第一輪掃**全部** entry 收集累積的檔案操作（即使之後放不進預算）。
   - 第二輪**由新到舊**加入訊息，直到 `contextWindow - branchSummary.reserveTokens`（預設 16384）；超出時若該 entry 是 compaction 或 branch summary、且目前用量低於預算 90%，仍硬塞進去，然後停止。
   - toolResult 不納入（context 已在 tool call 中），model change、label 等也不納入。
3. **產生**：`BRANCH_SUMMARY_PROMPT`（同 compaction 格式但沒有 Critical Context）；支援 `customInstructions` 附加，或 `replaceInstructions` 完全取代 prompt。結果前面加上 preamble「The user explored a different conversation branch before returning here.」，後面附檔案清單。
4. **寫入**：`branchWithSummary(newLeafId, summary, details, fromHook, usage)`，摘要成為目的地的 child；投影時轉成帶 `<summary>` 的 user 文字。

與 compaction 的差異：branch summary 不取代任何 entry、沒有 `firstKeptEntryId`，只是新分支上多一則 context 訊息；被 abort 時回傳 `{ aborted: true }` 並取消整個導航。

---

## 9. Extension 自訂

| 事件 / 擴充點 | 時機 | 能做什麼 |
|---|---|---|
| `session_before_compact` | 手動與自動壓縮，準備完成後 | `{cancel: true}` 取消；`{compaction: CompactionResult}` 提供自訂摘要（可用不同模型、自訂 `details`）。事件帶 `preparation`、`branchEntries`、`customInstructions`、`reason`（`manual`/`threshold`/`overflow`）、`willRetry`、`signal` |
| `session_compact` | 寫入成功後 | 拿到儲存的 `compactionEntry`、`fromExtension` |
| `session_compact_failed` | 失敗或取消 | `errorMessage`、`aborted`、`fromExtension`；供遙測把嘗試與結果配對 |
| boundary draft `{type: "compaction"}` | `turn_end` / `agent_before_settle` 回傳 `entries` | 直接 append 一筆 compaction（`firstKeptEntryId: null` = 全不保留），`tokensBefore` 由 Pi 重新估算、`fromHook: true` |
| `session_before_tree` | 每次 `/tree` 導航（不論是否摘要） | 取消導航；提供自訂摘要（僅在使用者要摘要時採用）；覆寫 `customInstructions`、`replaceInstructions`、`label` |
| `session_tree` | 導航完成 | 拿到 `newLeafId`、`oldLeafId`、`summaryEntry` |
| `compaction_start` / `compaction_end` | agent session 事件（給 UI/RPC） | 顯示進度、結果與錯誤 |
| 匯出的函式 | `serializeConversation`、`convertToLlm`、`generateSummary(WithUsage)` 等 | 自訂摘要時重用 Pi 的序列化 |

設計重點：Extension 拿到的是**已算好的 `preparation`**（切點、訊息、前次摘要、檔案操作、生效設定），只需替換「摘要」這一步；要完全不同的切法也可以，因為回傳的 `CompactionResult` 自帶 `firstKeptEntryId`。範例見 `packages/coding-agent/examples/extensions/custom-compaction.ts`。

---

## 10. 手動 `/compact`

`AgentSession.compact(customInstructions?)`：

1. **先 `abort()` 目前的 agent 操作**；手動壓縮不重試、也不接續被中斷的 turn。
2. `prepareCompaction`；沒有可做的事時回報「Already compacted」或「Nothing to compact (session too small)」。
3. `session_before_compact`（`reason: "manual"`）→ 預設或 Extension 摘要 → `appendCompaction` → `session_compact` → `compaction_end`。
4. 先清除壓縮狀態再發 `compaction_end`，因為 listener 可能立即送出排隊的 prompt。

手動與自動共用 `_runDefaultCompaction` 與同一個 `compact()`，差別只在觸發、是否先 abort、是否可能重試。`abortCompaction()` 可同時取消兩者。

---

## 11. 設計取捨

| 取捨 | Pi 的選擇 | 理由 |
|---|---|---|
| 摘要 vs. 刪除 | 摘要 + 保留近期原文，原始 entry 不刪 | 模型保有目標與決策；審計、匯出、分支切換不受影響 |
| 估算方式 | 有效 usage + 尾段 `chars/4`；遇到 edit/compaction 改全估 | 便宜且偏保守；避免舊 usage 讓壓縮連發 |
| 何時檢查 | turn 之間、prompt 前、run 後三處 | 長工具迴圈內也能及時壓縮；中斷後的大 context 在下次 prompt 前處理 |
| overflow 重試 | 每個失敗點一次，先遮蔽失敗嘗試 | 不無限循環；失敗輸出不污染下一次請求，但留在紀錄 |
| 摘要格式 | 固定 Markdown 欄位 + 累積更新 | 多次壓縮後資訊不漂移；人可讀 |
| 檔案追蹤 | 由 tool call 萃取、存 `details` 累積 | 不依賴 LLM 記得；結構化可傳遞 |
| 摘要失敗 | length stop、tool call 都算失敗 | 不完整的摘要不得成為永久 checkpoint |
| Extension 介入 | 在「準備完成、摘要之前」攔截 | 重用切點與檔案追蹤，只替換策略最常變動的部分 |

---

## 對照本框架

1. **觸發參數直接沿用，但多了比例**：本框架 `extension/compact` 的 `DefaultPolicy` 沿用 Pi 的 16,384 / 20,000 token，並加上相對 `ContextWindow` 的比例、兩者取較小者（design.md 7.5、9.5），解決 Pi 只有絕對值、小 window 模型保留量過大而無法壓縮的問題；Pi 則以 `modelOverrides` 逐模型手動覆寫。
2. **責任切分不同**：Pi 的觸發與切點寫在 `AgentSession`（應用層），Extension 只能在 `session_before_compact` 替換摘要或取消；本框架把整個策略移到 Extension，Kernel 只檢查並寫入 `Compact`（不切在 tool result、`Base` 必須是最新的 Compaction、overflow 只重試一次，design.md 4.9），因此策略可以替換或疊加（例如先 `EditContext` 遮蔽再摘要）。Pi 的 boundary draft `{type: "compaction"}` 其實已接近本框架「hook 回傳 Compact Command」的形狀。
3. **Overflow 恢復的記錄方式不同**：Pi 把失敗嘗試保留在紀錄並以 `context_edit(null)` 遮蔽（連同它的 tool results），再壓縮；本框架在同一次呼叫首次 `ErrContextOverflow` 時丟棄輸出、以 `BeforeModel(Overflow)` 讓 hook 寫入 Compaction 後重試（design.md 第 5 章不變量 3）。Pi 另有**靜默 overflow**與 **recoverable length**（`length` 且輸出低於 `maxTokens`）兩種偵測，本框架設計文件只處理明確的 overflow 錯誤，值得評估是否納入。
4. **Checkpoint 相同、細節不同**：兩者的 Compaction 都帶完整的 prompt/工具快照（Pi 的 `systemMessage`、本框架的 Loadout 快照），kept 範圍內的 system patch 被取代；本框架快照時還會丟棄已停用的工具宣告（design.md 7.5），Pi 未見對應處理（未確認）。
5. **摘要輸入幾乎一致**：本框架的 `compact.Model` 同樣把對話序列化成文字、tool result 截 2000 字元、以 `<previous-summary>` 做累積式摘要（`extension/compact/model.go`）。Pi 額外做了三件本框架目前沒有的事：**固定的 Markdown 欄位格式**（利於逐次合併）、**split turn 的獨立前綴摘要**、以及**由 tool call 萃取並跨壓縮累積的 read/modified 檔案清單**（存在 `details`）。後者成本低、效益明確，最值得借鑑；本框架的 `Compaction.Detail` 已有放置的位置。
6. **失敗語意**：Pi 把 `stopReason: "length"` 的摘要視為失敗、`cacheRetention: "none"`、摘要請求走重試；本框架把失敗寫成 `compact.failed` Custom Step（帶 `Turn.StartID`），讓恢復後同一 Turn 不重試，並在自動壓縮前預估「壓縮後仍超過門檻就不做」（design.md 7.5）——這兩點是 Pi 沒有的、針對 crash 恢復與避免每輪小幅重摘要的強化。
7. **Branch summarization 本框架沒有**：`Checkout` 不寫入 Step（design.md 6.3），也就沒有「離開分支時摘要」的時機。Pi 的做法（共同祖先、由新到舊在預算內收集、摘要接在目的地）可在應用層以 `Checkout` + `AppendCustom{Content}` 重現。DeepSeek Harness 則另有 tool-result pruner 與 image offload 作為摘要前的縮減手段（[deepseek-harness-compaction.md](deepseek-harness-compaction.md) 第 6、7 節），Pi 與本框架都沒有內建。
