# Pi：Session 格式與樹狀分支

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

本文整理 Pi 如何把一段對話存成 append-only 的 JSONL 樹、如何從樹上的一條路徑重建送給模型的 context，以及 `/tree`、`/fork`、`/clone` 三種分支操作各自的語意。主要來源：

- `packages/coding-agent/docs/session-format.md`、`docs/sessions.md`、`docs/message-types.md`
- `packages/coding-agent/src/core/session-manager.ts`（entry 型別、`SessionManager`、投影函式）
- `packages/coding-agent/src/core/agent-session.ts`（`navigateTree`）、`src/core/agent-session-runtime.ts`（`fork`）
- `packages/coding-agent/src/core/session-export.ts`、`src/core/export-html/index.ts`、`src/migrations.ts`

---

## 1. 要解決的問題

**問題**：coding agent 的對話常常需要「回到稍早的地方換個做法」。若 session 是線性陣列，回頭只能截斷（丟掉後面的歷史）或另存新檔（歷史散落在多個檔案）；壓縮、改模型、Extension 狀態也都需要記錄，否則重新開啟時無法重現。

**具體例子**：使用者讓 agent 用方法 A 重構，做到一半發現走錯路，想回到第 3 則訊息改用方法 B，但又希望 B 分支知道「A 試過、為什麼不行」。之後也可能想再切回 A 的尾端看看。

**Pi 的解法**：

1. 每一筆紀錄（entry）帶 `id` 與 `parentId`，整個檔案是一棵樹；**寫入永遠只 append**，從不修改或刪除既有行。
2. 記憶體裡有一個 `leafId` 指標代表「目前位置」；新 entry 一律成為 leaf 的 child。回頭 = 移動 leaf；分支 = 從舊節點長出新 child。
3. 送給模型的 context 是「root → leaf 這條路徑」的**投影**，由純函式計算；壓縮、context edit、設定變更都是路徑上的 entry，因此自動跟著分支走。
4. 離開一個分支時，可以把它摘要成 `branch_summary` entry 接到新位置（見 [pi-compaction.md](pi-compaction.md)）。

---

## 2. 元件與責任劃分

| 元件 | 位置 | 責任 |
|---|---|---|
| `SessionManager` | `src/core/session-manager.ts` | 唯一的 session 檔讀寫者：載入/遷移/修復檔案、維護 `byId` 索引與 `leafId`、`appendXXX()` 寫入、`branch()`/`resetLeaf()`/`branchWithSummary()` 移動 leaf、`createBranchedSession()`/`forkFrom()` 產生新檔、`list()`/`listAll()` 探索 |
| 投影函式 | 同上，`buildContextEntries` / `buildSessionProjection` / `buildSessionContext` | 純函式：entries + leafId → 模型可見訊息、目前模型與 thinking level |
| `AgentSession` | `src/core/agent-session.ts` | 把 agent 事件轉成 entry（訊息、system 訊息 patch、usage…）；`navigateTree()` 協調樹導航、branch summary 與 Extension 事件；`_refreshFinalizedContext()` 以投影覆寫 `agent.state.messages` |
| `AgentSessionRuntime` | `src/core/agent-session-runtime.ts` | 需要「換檔」的操作：`newSession`、`switchSession`、`fork`（含 `/clone`），會拆掉舊 runtime、以新 `SessionManager` 重建 |
| `ReadonlySessionManager` | `session-manager.ts` 的 `Pick<…>` | 給 Extension 的唯讀視圖（`getBranch`、`getTree`、`buildSessionProjection`…），寫入只能經 `pi.appendEntry` 等 API |
| 匯出 | `src/core/session-export.ts`、`src/core/export-html/` | 目前分支的 JSONL 匯出；整棵樹的自包含 HTML 檢視器 |
| 啟動遷移 | `src/migrations.ts` | 一次性搬移舊版放在 agent 根目錄的 `.jsonl` 檔（與檔案內的 version migration 是兩回事） |

重點分工：**`SessionManager` 不知道 agent loop**，它只是一棵 append-only 樹加一個指標；**`AgentSession` 不直接改檔**，所有寫入都經 `SessionManager.appendXXX()`。這讓投影函式可以在測試、匯出、壓縮準備（`prepareCompaction`）中重複使用。

---

## 3. 檔案佈局：目錄、命名與延遲建立

```
~/.pi/agent/sessions/--<編碼後的 cwd>--/<ISO 時間戳>_<sessionId>.jsonl
```

- **目錄依 cwd 分組**（`getDefaultSessionDirPath`）：去掉開頭的分隔符，`/`、`\`、`:` 換成 `-`，前後加 `--`。`--continue` 因此只需找該目錄最近修改的檔（`continueRecent` → `findMostRecentSession`）。
- **可覆寫位置**：`--session-dir` > `PI_CODING_AGENT_SESSION_DIR` > `sessionDir` 設定（`docs/sessions.md`）。自訂目錄可能混放多個專案，所以 `list()`/`findById()` 在非預設目錄時會再以 header 的 `cwd` 過濾。
- **Session ID** 預設 `uuidv7()`（時間有序），也可由 `--session-id` 指定，須通過 `assertValidSessionId`（英數、`.`、`_`、`-`）。檔名前綴的時間戳把 `:`、`.` 換成 `-`。
- **Entry ID** 是 8 個 hex 字元（`randomUUID().slice(0, 8)`），對 `byId` 檢查碰撞，100 次都撞才退回完整 UUID。短 ID 讓 JSONL 與 UI 好讀，碰撞只需在單一檔案內避免。
- **延遲建立檔案**（`_persist` / `_hasConversation`）：header、model change、system 訊息等「setup」entry 先留在記憶體；**第一則 user 或 assistant 訊息出現時**才以 `wx` 一次寫出所有累積的 entry，之後每筆 `appendFileSync` 一行。理由寫在註解裡：開了 Pi 沒聊天就關掉，不該留下空檔；從 user 訊息（而非第一個 assistant 回覆）開始寫，是為了第一輪沒完成時 prompt 仍在磁碟上（#10000）。
- **寫入失敗回滾**（`_appendEntry`）：持久化丟例外時，把 entry 從 `fileEntries`、`byId` 移除並還原 `leafId`。不變量：**記憶體不能比檔案多出一個可當 parent 的節點**，否則之後的 entry 會指向檔案中不存在的 parent。
- **讀取容錯**（`loadEntriesFromFile`）：以 1 MiB buffer 串流解析，壞行直接略過；第一行不是合法 header 就視為非 Pi 檔（回傳空、`setSessionFile` 對非空檔丟錯而不覆寫）；檔尾缺換行時補一個 `\n`，避免下次 append 黏在殘行上。
- **探索只讀 header**（`readSessionHeader`）：列表與 `findById` 最多掃 1 MiB 找第一個 entry，不載入整個 transcript；超過上限才退回完整載入。

沒有 fsync，也沒有跨行程鎖（未確認是否另有機制）；Pi 是單機 CLI，一個 session 同時只有一個寫入者是預設前提。

---

## 4. Entry 型別

第一行是 `SessionHeader`（`type: "session"`、`version`、`id`、`timestamp`、`cwd`、選用 `parentSession`），不在樹上。其餘都繼承 `SessionEntryBase { type, id, parentId, timestamp }`（`timestamp` 是 ISO 字串；內層 message 的 timestamp 則是毫秒數，`docs/message-types.md`）。

| `type` | 主要欄位 | 進模型 context？ | 寫入者 |
|---|---|---|---|
| `message` | `message: AgentMessage`（user / assistant / toolResult / system / custom / bashExecution） | 是 | `appendMessage`；agent 事件 |
| `model_change` | `provider`、`modelId` | 否（決定目前模型） | 使用者切模型 |
| `thinking_level_change` | `thinkingLevel` | 否（決定 thinking level） | 使用者切 thinking |
| `usage` | `kind`（如 `cache_warm`）、`provider`、`model`、`usage` | 否，只計費 | 不屬於 assistant 訊息的模型用量 |
| `compaction` | `summary`、`firstKeptEntryId`、`tokensBefore`、`systemMessage`、`details`、`usage`、`fromHook` | 是（checkpoint + 摘要） | `appendCompaction` |
| `branch_summary` | `fromId`、`summary`、`details`、`usage`、`fromHook` | 是 | `branchWithSummary` |
| `context_edit` | `targetId`、`replacement: {content} \| null` | 本身不進，改變 target 的投影 | `appendContextEdit`；overflow recovery、Extension |
| `custom` | `customType`、`data` | **否** | `pi.appendEntry`（Extension 狀態） |
| `custom_message` | `customType`、`content`、`display`、`details` | **是**（轉成 user 角色） | Extension 注入 context |
| `label` | `targetId`、`label`（`undefined` = 清除） | 否 | `/tree` 標記、`pi.setLabel` |
| `session_info` | `name` | 否 | `/name`、`--name`、`pi.setSessionName` |

幾個值得注意的設計：

- **沒有獨立的「prompt 狀態」entry**。system prompt 與工具宣告以 `role: "system"` 的 message 記錄：第一次請求寫入完整的 `sections` 與 `toolsAdded`，之後的變化只寫 patch（`sections` 中 `null` 表示移除、`toolsAdded`/`toolsRemoved`）。依序重播（`getCurrentSystemMessage`，`packages/ai/src/utils/transcript.ts`）即得目前的 prompt 與工具。好處是 prompt 變動本身也是 transcript 的一部分、跟著分支走，且前綴不動、尾端附加，不破壞 prompt cache。
- **`custom` 與 `custom_message` 刻意分成兩型**：前者純狀態（重載時 Extension 掃自己的 `customType` 重建內部狀態），後者才進 context。用型別而非旗標區分，讓「這筆會不會被模型看到」一眼可判。
- **摘要不是 message**：`appendMessage` 不接受 `compactionSummary` / `branchSummary` 角色，必須用專門的 `appendCompaction()` / `branchWithSummary()`（`appendMessage` 的註解：讓它們成為頂層 entry，比較好找）。
- **label 也是樹上的 entry**：它有 `parentId`、會推進 leaf。這讓 label 歷史也 append-only，但代價是 `createBranchedSession` 需要特別處理（見 7.3）。
- **模型與 thinking 的「目前值」是路徑上的最後一筆**：`getSessionContextSettings` 由 root 往 leaf 掃，`model_change` 與 assistant 訊息的 `provider/model` 都會更新目前模型；thinking 預設 `"off"`。

---

## 5. id / parentId 樹與 leaf

```
          ┌─ [asst] ─ [user] ─ [asst]                    ← 舊分支（不刪）
[sys]─[user]─[asst]─┤
          └─ [branch_summary] ─ [user] ─ [asst]         ← leafId（目前位置）
```

**不變量**：

1. **Append 一律是 leaf 的 child**，然後 leaf 前進到新 entry（`_appendEntry`）。沒有任何 API 修改既有 entry；`getEntries()` 回傳淺拷貝，註解明說「Entries cannot be modified or deleted」。
2. **leaf 只在記憶體中**。`_buildIndex()` 載入時把 leaf 設成「檔案中最後一筆 entry」。所以 `/tree` 移到別處但沒有寫入任何東西就關掉，重開後會回到最後寫入的位置；一旦在新位置寫了東西，它就是最後一筆。這省掉「目前分支」的持久化與一致性問題。
3. **可以有多個 root**：`resetLeaf()`（重新編輯第一則 user 訊息）或 `branchWithSummary(null, …)` 之後的 entry 會是 `parentId: null`。`getTree()` 也把 parent 找不到的孤兒當作 root 回傳，而不是丟錯——讀取端寬容，寫入端嚴格（第 3 節的回滾）。
4. **子節點依 timestamp 排序**（`getTree`，以迭代避免深樹爆 stack），UI 上新分支在下面。

`getBranch(fromId?)` 從某點走到 root 回傳路徑；`getChildren(id)` 線性掃描 `byId`；label 另外維護 `labelsById` 與時間戳快取，`getSessionName()` 直接倒掃 `fileEntries`（footer 每幀呼叫，避免 `getEntries()` 拷貝）。

---

## 6. 從 entry 重建 context

```mermaid
flowchart LR
  A[entries + leafId] --> B[buildSessionPath<br/>leaf → root 反轉]
  B --> C[buildContextEntries<br/>套用最新 compaction]
  C --> D[buildSessionProjection<br/>套用 context_edit]
  D --> E[SessionContext<br/>messages / model / thinkingLevel]
  E --> F[convertToLlm<br/>自訂角色 → user 文字]
```

1. **路徑**：`buildSessionPath` 從 leaf 沿 `parentId` 走回 root；`leafId === null` 回傳空路徑，`undefined` 則取最後一筆。
2. **壓縮**（`buildContextEntries`）：路徑上若有 `compaction`，只看**最新**的一個，輸出順序為：
   - 該 compaction entry 本身；
   - 從 `firstKeptEntryId` 到 compaction 之前的 entry，但**丟掉 system 訊息**（它們已併入 compaction 的 `systemMessage` checkpoint）；
   - compaction 之後的所有 entry。
   `firstKeptEntryId` 等於自己的 ID 時代表「一則都不保留」。非訊息 entry（label、model_change…）也保留在清單中，讓互動模式能渲染。
3. **Context edit**（`buildSessionProjection`）：對選出的 entry，同一 `targetId` 以**路徑上最後一個** `context_edit` 為準；`replacement: null` 讓 target 不產生任何訊息，非 null 只替換 content、保留角色與 metadata。assistant / toolResult 的字串替換正規化成單一 text block。結果保留出處：每個 `ProjectedSessionEntry` 帶 `sourceEntry` 與它貢獻的 `messages`。
4. **轉訊息**（`sessionEntryToContextMessages`）：`message` → 原訊息（舊檔可能 `content` 為 null，補成空值）；`compaction` → `[systemMessage, compactionSummary]`；`branch_summary` → `branchSummary`；`custom_message` → `custom`；其他 → 無。被保留在範圍內的**較舊** compaction entry 不再貢獻任何訊息（只有 index 0 的那個算）。
5. **`convertToLlm`**（`src/core/messages.ts`）再把 `compactionSummary` / `branchSummary` 包成帶 `<summary>` 標籤的 user 文字、`bashExecution` 轉文字。

**關鍵不變量**：

- **原始紀錄永不改變，只有投影改變**。壓縮、context edit 都是「再 append 一筆說明如何投影」。匯出、計費、歷史搜尋仍能看到被省略的內容（`docs/compaction.md`「Overflow and Length Recovery Ordering」）。
- **context edit 是分支相對的**：移到 edit 之前的節點，target 的原貌就回來了。
- **一份投影、多處共用**：`AgentSession._refreshFinalizedContext()` 直接把 `projection.messages` 設為 `agent.state.messages`，並記錄 message → entry ID 的對應；壓縮準備、門檻估算、HTML 匯出都走同一組函式，避免「UI 看到的」與「模型看到的」分歧。

---

## 7. 分支操作

| 操作 | 是否換檔 | 實作 | 語意 |
|---|---|---|---|
| `/tree` | 否 | `AgentSession.navigateTree()` → `branch()` / `resetLeaf()` / `branchWithSummary()` | 在同一檔內移動 leaf，可選擇摘要被離開的分支 |
| `/fork` | 是 | `AgentSessionRuntime.fork(entryId, {position: "before"})` → `createBranchedSession()` | 從某則 **user 訊息之前**另開新檔，訊息文字放回編輯器 |
| `/clone` | 是 | `fork(leafId, {position: "at"})` | 把目前分支整條複製成新檔 |
| `--fork` / `forkFrom` | 是 | `SessionManager.forkFrom(source, targetCwd)` | 把另一專案的整個 session（全樹）複製進目前 cwd |

### 7.1 `/tree`：同檔導航

`navigateTree(targetId, {summarize, customInstructions, replaceInstructions, label})` 的流程：

1. 串流中或壓縮中拒絕（避免與 agent loop 爭用 leaf）。
2. `collectEntriesForBranchSummary` 找出舊 leaf 與 target 的**最深共同祖先**，收集舊 leaf → 祖先之間的 entry。
3. 發 `session_before_tree`（一定會發，不論是否要摘要）：Extension 可取消、提供自訂摘要、改寫指示或 label。
4. 需要時以 LLM 產生摘要（`generateBranchSummary`，細節見 [pi-compaction.md](pi-compaction.md)）。
5. **決定新 leaf**：選到 user 訊息或 `custom_message` 時，leaf = 它的 **parent**，文字放回編輯器（改寫後送出就成為兄弟分支）；選到其他 entry 時，leaf = 該 entry（接在它後面繼續）。
6. 有摘要 → `branchWithSummary(newLeafId, …)`，摘要成為新位置的 child（新 leaf）；`fromId` 記錄舊 leaf。沒摘要 → `branch()` 或 `resetLeaf()`，**不寫入任何 entry**。label 貼在摘要 entry 或 target 上。
7. `_refreshFinalizedContext()` 重新投影、還原工具 loadout，發 `session_tree`。

設計取捨：把摘要放在「目的地」而不是舊分支尾端，因為它要成為新分支 context 的一部分；舊分支保持原樣，日後切回去也不會看到這段摘要。

### 7.2 `/fork` 與 `/clone`：另開新檔

`AgentSessionRuntime.fork()` 先發 `session_before_fork`（可取消），再：

- target 為 null（從第一則 user 訊息之前 fork）→ 開全新 session，header 的 `parentSession` 指向原檔。
- 否則重新 `SessionManager.open(currentFile)` 後呼叫 `createBranchedSession(targetLeafId)`：只取 root → target 的**單一路徑**寫成新檔。
- 拆掉舊 runtime（`session_shutdown`）、以新 `SessionManager` 建新 runtime，發 `session_start { reason: "fork" }`。

為什麼換檔要經過 runtime 而不是 `AgentSession`：換檔會換掉整個 Extension 執行環境與 agent 狀態，必須在可安全拆建的層級處理；`/tree` 不換檔，所以留在 `AgentSession`。

### 7.3 `createBranchedSession` 的細節

- **label 重建**：label 是樹上的 entry，路徑中可能有「以 label 為 parent」的節點。複製時先把 label entry 抽掉、把剩下的路徑**重新串成一條鏈**（每筆的 `parentId` 改指前一筆），`compaction.firstKeptEntryId` 若指向被抽掉的 label，改指其後第一個保留的 entry；最後依解析後的 `labelsById` 在尾端重新附加 label entry。
- 新檔同樣遵守延遲建立：路徑裡已有對話才立即寫檔。
- 記憶體模式（`--no-session`）直接以新路徑取代目前內容，不產生檔案。

---

## 8. 版本與 migrations

`CURRENT_SESSION_VERSION = 3`，header 的 `version` 缺省視為 1。

| 版本 | 變更 | 遷移（`migrateToCurrentVersion`） |
|---|---|---|
| v1 | 線性序列，compaction 以 `firstKeptEntryIndex` 指位置 | — |
| v2 | 加入 `id` / `parentId` 樹 | `migrateV1ToV2`：依序產生 ID、`parentId` 指前一筆；`firstKeptEntryIndex` 轉成 `firstKeptEntryId` |
| v3 | `hookMessage` 角色改名 `custom`（Extension 統一） | `migrateV2ToV3`：改名 |

- 遷移在載入時**就地改寫記憶體中的 entry**，有任何變更就 `_rewriteFile()` 整檔重寫；這是唯一會覆寫整個檔案的時機（另一個是空檔初始化）。
- 遷移是逐版串接的函式鏈，每步只做一件事。
- 非版本化的相容處理散在讀取端：`sessionEntryToContextMessages` 容忍 null content、沒有 `systemMessage` 的舊 compaction、沒有 leading system 訊息的舊 session（第一次請求再補宣告）、`fromHook` 保留舊欄位名。
- `src/migrations.ts` 的 `migrateSessionsFromAgentRoot()` 是另一層：把早期直接放在 `~/.pi/agent/` 的 `.jsonl` 依 header `cwd` 搬到 `sessions/--cwd--/`（目標已存在就跳過）。

---

## 9. 匯出與分享

| 形式 | 實作 | 範圍 |
|---|---|---|
| JSONL | `serializeSessionBranch` / `exportSessionToJsonl`（`session-export.ts`） | **只有目前分支**：新 header（不帶 `parentSession`），entry 的 `parentId` 重新串成單鏈；可附加 export-only 的尾端 entry |
| HTML | `exportSessionToHtml` / `exportFromFile`（`export-html/index.ts`） | **整棵樹**：header、全部 entries、`leafId`、system prompt、工具宣告 |
| 分享 | `/share` | 上傳 Radius artifact 或私人 GitHub gist（`sessionShareDestination`） |

HTML 是**自包含的單檔檢視器**：模板、CSS、`template.js`、marked 與 highlight.js 全部內嵌，session 資料 JSON 以 base64 嵌入（避免跳脫問題）。`template.js` 在瀏覽器端自己重建樹、標出 active path，並支援 `?leafId=`、`?targetId=` 深連結。內建工具（bash、read、write、edit、ls）由模板直接渲染；自訂工具可先以 TUI renderer 轉 ANSI 再轉 HTML（`preRenderCustomTools`）。`--export <file>` 讓 CLI 不啟動 agent 就能轉檔。

---

## 10. 擴充點

| 擴充點 | 用途 |
|---|---|
| `pi.appendEntry(customType, data)` → `custom` | Extension 狀態持久化；重載或 `session_tree` 後掃 `getBranch()` 重建，狀態因此跟著分支走 |
| `custom_message`（`sendMessage` 或 boundary draft） | 注入進 context 的訊息；`display` 控制 TUI 是否顯示 |
| `context_edit` draft（`turn_end` / `agent_before_settle` 回傳） | 分支相對地遮蔽或替換先前內容 |
| `pi.registerEntryRenderer(customType, …)` | 自訂 entry 在 TUI 的呈現（仍不進 context） |
| `pi.setSessionName` / `pi.setLabel` | 寫 `session_info` / `label` |
| `session_start` / `session_before_switch` / `session_before_fork` / `session_shutdown` / `session_before_tree` / `session_tree` | 生命週期與分支事件；`before_*` 可取消 |
| `ctx.sessionManager: ReadonlySessionManager` | 唯讀查詢樹與投影 |

Pi 自己也用這些擴充點：virtual model 的路由狀態以 `custom` entry（`pi.virtual-model-state`）記錄，與第三方 Extension 地位相同。

---

## 11. 設計取捨小結

| 取捨 | 選擇 | 理由 |
|---|---|---|
| 分支存放 | 同一檔案內的樹，而非每分支一檔 | 分支間共用前綴、不重複儲存；`/tree` 不必換 runtime |
| 目前位置 | 只在記憶體，重載取最後一筆 | 不需要 leaf 的持久化與修復；寫入即定位 |
| 修改歷史 | 只 append「投影指令」（compaction、context_edit） | 審計與匯出保留原貌；分支切換自動還原 |
| ID | 隨機 8 hex，檔內防碰撞 | 人類可讀；不需要跨檔唯一 |
| prompt / 工具 | system 訊息 patch + compaction checkpoint | 可重現送出的內容；前綴穩定利於 cache |
| 檔案建立 | 延遲到第一則對話 | 不留空 session；首輪 prompt 仍落盤 |
| 錯誤處理 | 讀取寬容（略壞行、孤兒當 root），寫入嚴格（失敗回滾） | 舊檔或手改的檔仍可開；新寫入不製造斷鏈 |

---

## 對照本框架

1. **同一個核心模型，借得很直接**：本框架的 `Step{ID, ParentID, Kind, Body}` 對應 Pi 的 `SessionEntryBase`，`Store.Path(head)` 對應 `getBranch(leafId)`，`Project(path)` 對應 `buildSessionProjection`（design.md 4.4、4.5、7.2）。Step 種類幾乎一對一：`Config` ≈ `model_change`/`thinking_level_change`、`Loadout` ≈ system 訊息的 `sections`/`toolsAdded` patch、`Compaction` 帶 Loadout 快照 ≈ `CompactionEntry.systemMessage`、`ContextEdit`、`Custom`、`CustomMessage` 同名同義。
2. **ID 策略不同**：Pi 用隨機 8 hex；本框架用 `ParentID`+Kind+Body 的雜湊（`session/step.go` 的 `stepID`），使 crash 恢復後重寫同一步冪等、相同內容從同一點送出會「合流」到既有節點（design.md 6.3）。這是為了 Pi 沒有的需求：跨 process 恢復與 `sessiontest.CheckRecovery` 的等價性。
3. **leaf 語意相同**：兩者都不持久化目前位置，重開回到最後寫入的一步（design.md 6.3、第 10 章「分支名稱、目前分支的持久化」）；`Session.Checkout` ≈ `branch()`/`resetLeaf()`，且同樣只在閒置時允許。差別是 Pi 的 `navigateTree` 是可由 Extension command 呼叫的方法（需要規定呼叫時機以免死鎖），本框架刻意不把 Checkout 做成 Command。
4. **本框架少了 branch summary、fork/clone 與 label**：`Checkout` 不寫入任何 Step，換檔與跨 Store 複製屬於應用層（第 10 章）。Pi 的「離開分支時把摘要接到目的地」是很實用的 UX，可在本框架以應用層 `Checkout` + `AppendCustom{Content}` 達成，若要普及可考慮官方 Extension 或 helper。
5. **持久化強度不同**：Pi 延遲建立檔案、`appendFileSync` 不 fsync、讀取時略過壞行並補換行；本框架 `filestore` 每次 Append fsync、丟棄被 crash 撕裂的尾行，`Store.Append` 是唯一的耐久點（design.md 6.4）。Pi 的「寫入失敗回滾記憶體，避免斷鏈」與本框架「先記錄再前進」（第 5 章不變量 2）是同一原則的兩種表現。
6. **版本遷移是值得補上的缺口**：Pi 有 header `version` 與逐版遷移鏈（v1→v2→v3），並在讀取端容忍舊欄位；本框架的 `filestore` 目前看不到版本欄位或遷移機制（`session/filestore/filestore.go`）。Step Body 是 `json.RawMessage`，未來改 Kind 語意時，參考 Pi 在 header 記版本、載入時串接遷移，會比散落的相容分支好維護。
7. **匯出與檢視器**：Pi 的自包含 HTML（整棵樹 + 深連結）與「只匯出目前分支」的 JSONL，本框架歸為應用層而未提供；若應用程式需要審計檢視，可直接沿用「資料 base64 內嵌、前端重建樹」的做法。DeepSeek Harness 則另有格式版本鏈與 persistence catalog（[deepseek-harness-session.md](deepseek-harness-session.md) 第 12、13 節），在版本治理上比 Pi 與本框架都正式。
