# Pi：Coding agent 核心（AgentSession 與執行時）

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

`@earendil-works/pi-coding-agent`（`packages/coding-agent`）把 `pi-agent-core` 的 `Agent`（見 [pi-agent-core.md](pi-agent-core.md)）變成一個能用的 coding agent：session 檔、compaction、Extension、模型與認證、內建工具、設定、system prompt、信任模型。核心是 `AgentSession`（`src/core/agent-session.ts`，4,479 行），所有介面（TUI、print、JSON、RPC、SDK）都共用它；介面層另見 [pi-interfaces.md](pi-interfaces.md)。

主要來源：`packages/coding-agent/README.md`、`docs/how-pi-works.md`、`docs/configuration.md`、`docs/settings.md`、`docs/security.md`、`docs/containerization.md`、`docs/mcp.md`、`docs/sdk.md`，以及 `src/core/*.ts`、`src/core/tools/*.ts`、`src/extensions/*`。

---

## 1. 分層與元件

```
┌──────────────────────────────────────────────────────────────────┐
│ main.ts / modes/*      選模式、選 session、決定 cwd、I/O              │
├──────────────────────────────────────────────────────────────────┤
│ AgentSessionRuntime    持有「目前的」AgentSession + 其 services；     │
│                        new / switch / fork / import 時整組替換        │
├───────────────────────────────┬──────────────────────────────────┤
│ AgentSessionServices（綁 cwd） │ AgentSession（綁一個 session 檔）   │
│  ModelRuntime                  │  事件分派與持久化、prompt 管線、     │
│  SettingsManager               │  tool registry / loadout、system    │
│  ResourceLoader                │  prompt、compaction、retry、bash、   │
│  diagnostics                   │  tree 導航、ExtensionRunner 綁定     │
├───────────────────────────────┴──────────────────────────────────┤
│ pi-agent-core Agent    transcript、佇列、hook 欄位、單一 run           │
├──────────────────────────────────────────────────────────────────┤
│ pi-ai                  Message、Models、streamSimple、CredentialStore │
└──────────────────────────────────────────────────────────────────┘
```

| 元件 | 檔案 | 責任 | 不負責 |
|---|---|---|---|
| `AgentSession` | `src/core/agent-session.ts` | 一段對話的全部行為；把 session 語意「疊」到 `Agent` 的 hook 欄位上 | 換掉自己（開新 session、切換 cwd） |
| `AgentSessionRuntime` | `src/core/agent-session-runtime.ts` | 替換 session：teardown → 重建 services → 建新 session → 通知介面 rebind | 對話內容 |
| `AgentSessionServices` | `src/core/agent-session-services.ts` | 一個有效 cwd 下一致的一組服務；建立時只回傳 diagnostics，不印、不 exit | 選擇 session |
| `createAgentSession` | `src/core/sdk.ts` | 組裝：決定模型與 thinking、建立 `Agent`（streamFn、transformContext、onPayload…）、`CacheWarmer`、`AgentSession` | — |
| `SessionManager` | `src/core/session-manager.ts` | JSONL entry 樹、active leaf、投影（`buildSessionProjection`） | 執行 |
| `ExtensionRunner` | `src/core/extensions/runner.ts` | 事件分派、`bindCore` 把 session 能力交給 Extension | 狀態 |

設計重點：`AgentSession` 是「可以被丟掉」的。cwd 一變（例如 `/resume` 到別的專案的 session），專案設定、資源、provider 註冊、模型都必須依新 cwd 重新解析，所以 `AgentSessionServices` 也跟著重建（`agent-session-services.ts` 的註解：「These services are recreated whenever the effective session cwd changes」）。`main.ts` 因此先決定最終 cwd，再建立 services；啟動時的 settings manager 只用來查 `sessionDir`。

---

## 2. 組裝：從 services 到 session

`createAgentSession`（`src/core/sdk.ts`）的順序：

1. 讀既有 session（`sessionManager.buildSessionContext()`），有資料就 `restoreModelFromSession`，否則 `findInitialModel`（`model-resolver.ts`）：`--models` scope 的第一個 → settings 的預設（且有 auth）→ 已知 provider 的預設模型 → 第一個可用模型。thinking level 同樣先還原、再看 per-model 設定、最後夾到模型支援範圍內。
2. 建立 `CacheWarmer` 與 `Agent`。`Agent` 的 callback 全部轉接上層：
   - `streamFn` → `modelRuntime.streamSimple`，順便把 session 請求交給 cache warmer；
   - `transformContext` → Extension 的 `context` 事件；
   - `onPayload` / `onResponse` / `onProviderStreamEvent` → `before_provider_request`、`after_provider_response`、`provider_stream_event`；
   - `convertToLlm` 外包一層 `blockImages` 過濾（每次讀設定，中途改設定立即生效）。
3. 新 session 先寫 `model_change`、`thinking_level_change` entry，resume 時補寫缺的 metadata。
4. `new AgentSession({...})`，建構子內 subscribe agent 事件、安裝 hook、建 tool registry，並從 transcript 還原工具 loadout。

`extensionRunnerRef` 是可變的 `{ current?: ExtensionRunner }`：`Agent` 的 callback 在執行當下才讀它，`/reload` 換掉 runner 不必重建 `Agent`。

`AgentSessionRuntime.switchSession()` 的流程（`newSession`、`fork`、`importFromJsonl` 同型）：

```mermaid
sequenceDiagram
  participant M as Mode
  participant R as AgentSessionRuntime
  participant S as 舊 AgentSession
  participant F as createRuntime factory
  R->>S: emit session_before_switch（可取消）
  R->>S: abort()（先把被中斷的 turn 寫進舊檔）
  R->>S: session_shutdown → beforeSessionInvalidate → dispose()
  R->>F: createRuntime({cwd: 目標 session 的 cwd, sessionManager})
  F-->>R: 新 session + services + diagnostics
  R->>M: rebindSession(新 session)（重新 subscribe、bindExtensions）
```

先 abort 再 shutdown 的理由寫在 `teardownCurrent`：被中斷的回覆與工具結果要先持久化到「舊」檔，才能換檔。介面的訂閱屬於舊 session，必須由介面自己 rebind（`examples/sdk/13-session-runtime.ts`）。

---

## 3. AgentSession 的內部分工

`AgentSession` 沒有拆成多個類別，而是以區段分工（檔內 `// ====` 標題）：

| 區段 | 主要成員 | 說明 |
|---|---|---|
| Agent hook 安裝 | `_installAgentToolHooks`、`_installAgentRequestProjection`、`_installAgentNextTurnRefresh`、`_installAgentBoundaryHooks`、`_installHiddenDeclarationsProjection`、`_installAgentForcedPromptProjection` | 把 session 語意接到 `Agent` 的公開欄位上 |
| 事件與持久化 | `_handleAgentEvent`、`subscribe`、`_emit` | Extension 先、listener 後；`message_end` 時寫入 `SessionManager` |
| Prompting | `prompt`、`steer`、`followUp`、`sendCustomMessage`、`sendUserMessage`、`_startRun` | 指令、模板、佇列、run 外層迴圈 |
| 工具 | `_toolRegistry`、`_toolDefinitions`、`setActiveToolsByName`、`_applyToolLoadout`、`_restoreToolsFromTranscript` | 註冊與啟用分開；loadout 由 transcript 還原 |
| System prompt | `_rebuildSystemPrompt`、`_preparePromptAndToolLoadout` | 結構化 sections，差異寫成 system message |
| 模型 / thinking | `setModel`、`cycleModel`、`setThinkingLevel` | 預設只影響 session；`persist` 才寫全域設定 |
| Compaction / retry | `compact`、`_checkCompaction`、`_runAutoCompaction`、`_prepareRetry` | overflow 恢復、門檻壓縮、暫時性錯誤重試 |
| Bash | `executeBash`、`recordBashResult` | 使用者的 `!` 指令（不是模型的 bash 工具） |
| Tree | `navigateTree`、`getUserMessagesForForking` | 同檔內換 leaf，可選分支摘要 |
| Extension | `bindExtensions`、`_bindExtensionCore`、`reload` | 把 UI、mode、command actions 交給 runner |

### 3.1 用「包住前一個」疊 hook

`Agent` 的擴充點是可變欄位（`beforeToolCall`、`prepareRequest`、`finishTurn`、`transformContext`…），一個欄位一個擁有者。`AgentSession` 安裝時先存下原值再包一層，例如：

```ts
const previousFinishTurn = this.agent.finishTurn;
this.agent.finishTurn = async (turn, signal) => {
  const extensionContinue = await this._dispatchTurnEndBoundary(turn.message, turn.toolResults);
  const previousDecision = await previousFinishTurn?.(turn, signal);
  ...
};
```

各 hook 承擔的 session 職責：

| `Agent` 欄位 | AgentSession 放進去的東西 |
|---|---|
| `beforeToolCall` / `afterToolCall` | Extension 的 `tool_call`（可擋）／`tool_result`（可改），再依模型限制正規化圖片 |
| `prepareRequest` | 每次請求都從 `SessionManager` 重建投影（不信任記憶體中的 messages）；virtual model 在這裡路由到實體模型，路由後若超過門檻再壓縮 |
| `prepareNextTurnWithContext` | 下一個 turn 前檢查門檻壓縮、重算 system prompt 與 tool loadout，產生 system patch |
| `finishTurn` | 派送 `turn_end` 邊界事件，Extension 可要求 `continue` |
| `transformContext` | 隱藏 `prepareLoadout` 指定的宣告；`forceSystemPrompt` 時把 system 訊息收斂成一個 head |

Extension 換掉後 hook 不必重裝：callback 執行時才讀 `this._extensionRunner`。

### 3.2 一次 run 的管線

```mermaid
flowchart TD
  P["prompt(text)"] --> C{"/指令?"}
  C -- Extension command --> H[handled，立即執行，即使正在串流]
  C -- 否 --> I["input 事件（可 handled / transform）"]
  I --> E["展開 /skill:name 與 prompt template"]
  E --> Q{"isStreaming?"}
  Q -- 是 --> Q2["steer / followUp 佇列（未指定則丟錯）"]
  Q -- 否 --> A["檢查 model 與 auth"]
  A --> SR["_startRun"]
  SR --> PR["_prepareRun：必要時先壓縮 → before_agent_start →<br/>user 訊息 + nextTurn 訊息 + handler 訊息，前面加 system patch"]
  PR --> AP["agent.prompt(messages)"]
  AP --> PA{"_handlePostAgentRun：<br/>可重試錯誤？overflow？佇列有訊息？"}
  PA -- 是 --> CT["agent.continue()"] --> PA
  PA -- 否 --> BS{"agent_before_settle 要 continue？"}
  BS -- 是 --> CT
  BS -- 否 --> ST["agent_settled"]
```

這解釋了兩個事件的差別：`agent_end` 是一次低階 `Agent` run 結束；外層迴圈還可能重試、壓縮後重送、處理排隊訊息，全部做完才發 `agent_settled`。`agent_end` 事件被改寫成帶 `willRetry`，讓 UI 知道後面還有。

### 3.3 關鍵不變量

| 不變量 | 做法 / 理由 |
|---|---|
| `SessionManager` 是 finalized context 的權威 | `prepareRequest`、`_refreshFinalizedContext` 每次從 projection 重建；SDK 文件明說「指派 `session.agent.state.messages` 不會取代持久化的 context」 |
| context-only 訊息不能插在 tool call 與其 result 之間 | `_pendingCustomMessages` 與 `_pendingBashMessages` 在 `turn_end` 或 run 結束才 flush（`_handleAgentEvent` 的註解） |
| 同一 session 同時只有一個 run | `_isAgentRunActive` 在 `_startRun` 一開始就設；`before_agent_start` 期間送來的訊息會排進這個 run |
| compaction 進行中不接受 prompt | `prompt()` 直接丟錯，請呼叫端重試 |
| overflow 只恢復一次 | `_overflowRecoveryAttempted`；context overflow 不算可重試錯誤，交給 compaction |
| `agent_settled` 期間再 prompt 不重入 | `_isEmittingAgentSettled` 時把動作放進 `_deferredSettledActions` |
| 持久化在事件分派之後 | Extension 與 listener 先看到 `message_end`，再 `appendMessage`；pi 是單機程式，沒有「先記錄再前進」的要求 |

---

## 4. System prompt 與 context files

### 4.1 結構化 sections，存在 transcript 裡

`src/core/system-prompt.ts` 把 prompt 拆成有名字的 sections：`preamble`（未包 tag）、`tools`、`rules`、`docs`、`addendum`（`APPEND_SYSTEM.md`）、`project_context`（context files）、`skills`、`cwd`，加上 Extension 自訂的 sections，每段以 `<name>…</name>` 包住。

**問題**：prompt 會在對話中變（啟用工具、Extension 改規則、MCP server 連上），但直接改開頭會讓 prompt cache 全部失效，resume 時也無法知道當初送了什麼。
**做法**：prompt 不是 `Agent.state.systemPrompt`（建立時是空字串），而是 transcript 中的 `role: "system"` 訊息。`_preparePromptAndToolLoadout` 用 `diffSystemPromptSections` 比對「transcript 重播出來的 sections」與「現在應有的 sections」，只把差異（`null` 表示刪除）寫成一則新的 system message；工具宣告的變化以 `toolsAdded` / `toolsRemoved` 表示。resume 時 `_restoreToolsFromTranscript` 從這些訊息還原 loadout。
**例外**：`before_agent_start` 回傳 `systemPrompt`（`forceSystemPrompt`）時，transcript 仍記結構化 sections，只在請求投影時把所有 system 訊息收成一個 head。

工具以 `promptSnippet`（一行說明，沒有就不列）與 `promptGuidelines`（規則條目，去重）參與 `tools` 與 `rules` sections；例如 `edit.ts` 貢獻「edits[].oldText must match exactly」這類規則。只有 bash 而沒有 grep/find/ls 時，才加一條「用 bash 做檔案操作」。

### 4.2 context files 的發現

`loadProjectContextFiles`（`src/core/resource-loader.ts`）：

| 來源 | 順序 | 每個目錄的候選檔 |
|---|---|---|
| agent 目錄（`~/.pi/agent`） | 最前 | `AGENTS.override.md`、`AGENTS.md`、`AGENTS.MD`、`CLAUDE.md`、`CLAUDE.MD`，取第一個存在的 |
| cwd 往上到根目錄的每一層 | 由根往下排（越近 cwd 越後面） | 同上 |

- `AGENTS.override.md` 只取代**同一個目錄**的 `AGENTS.md`/`CLAUDE.md`，不影響其他層。
- 巢狀 linked worktree：worktree 自己的 context file 會「遮蔽」主 repo 的同名檔，避免同一份規則載入兩次（`findShadowedContextFile`，以 realpath 比較）。
- **context files 不受 project trust 管制**（`docs/security.md`）：它們只是文字，載入與否不改變執行權限；反過來說，信任也不會讓內容變安全。
- `SYSTEM.md`（取代預設 prompt）與 `APPEND_SYSTEM.md` 則屬受保護資源：受信任的專案檔優先於 agent 目錄的同名檔，不合併。

---

## 5. 模型與認證

```
AuthStorage（auth.json，proper-lockfile，0600）
   └─ RuntimeCredentials（記憶體覆蓋：--api-key、setRuntimeApiKey，不落地）
        └─ ModelRuntime（implements pi-ai Models）
             ├─ builtin providers（remote catalog / OpenRouter 個人化目錄）
             ├─ models.json（ModelConfig）＋ FileModelsStore（catalog 快取）
             ├─ extension providers（registerProvider / registerNativeProvider）
             └─ virtual models（registerVirtualModel，逐請求路由）
ModelRegistry ─ 給 Extension 的同步 facade；內部一律用 ModelRuntime
model-resolver ─ 純函式：解析 "provider/id"、--models scope、初始模型、還原模型
```

| 元件 | 取捨 |
|---|---|
| `ModelRuntime`（`model-runtime.ts`） | 唯一的「模型 + auth」權威；持有一份 snapshot（all、available、auth 狀態），網路刷新可關（`PI_OFFLINE`、`allowModelNetwork`） |
| `provider-composer.ts` | 把 builtin、`models.json`、Extension 三層組合成 provider，**組合時不讀憑證**，認證延到請求時 |
| `AuthStorage` | 只是 `CredentialStore`；「provider auth 編排屬於 ModelRuntime 與 pi-ai」（檔頭註解）。多個 pi process 共用 auth.json，所以有檔案鎖與 revision 檢查 |
| `ModelRegistry` | 舊 API 相容層；Extension 多半在同步情境，先 `await refresh()` 再同步讀 |
| `model-resolver.ts` | `provider/rest` 只是提示：`zai/glm-5` 可能是 gateway 的模型 id；模稜兩可時回報，而不是猜一個較弱的匹配 |
| virtual models（`virtual-models.ts`） | 選擇可以是虛擬模型，但「虛擬模型永遠不會到達 provider」：`prepareRequest` 以 `reason: user / continuation / retry` 路由，router 狀態寫成 `pi.virtual-model-state` custom entry，跟著分支走 |

`prompt()` 在開始 run 前檢查 auth，OAuth 失效時提示 `/login`；實際請求的 auth 每次由 `ModelRuntime` 解析（OAuth 預設要求剩餘五分鐘有效），長時間工具執行後也不會帶著過期 token。

---

## 6. 內建工具、bash executor、巢狀呼叫

| 工具 | 預設啟用 | 重點 |
|---|---|---|
| `read` | ✓ | 文字（offset/limit）與圖片；結構化輸出給 codemode |
| `bash` | ✓ | 尾端截斷（2,000 行 / 50KB），完整輸出寫暫存檔；注入 `PI_SESSION_ID`、`PI_SESSION_FILE`、`PI_PROVIDER`、`PI_MODEL`… |
| `edit` | ✓ | `edits[]` 多段替換，每段對原檔比對；比對時正規化智慧引號、Unicode 破折號與空白（`edit-diff.ts`） |
| `write` | ✓ | 整檔寫入 |
| `grep` / `find` / `ls` | — | `rg`/`fd` 不存在時自動下載（`utils/tools-manager.ts`） |
| `powershell` | — | Windows；與 bash 同一套 Operations 模式 |

架構上的選擇：

- **definition-first**：每個工具先是 `ToolDefinition`（含 prompt snippet、guidelines、renderer），再以 `wrapToolDefinition` 包成 `AgentTool`。SDK 傳入的純 `AgentTool` 也會被合成最小的 definition，讓 registry 只有一種形狀。
- **Operations 介面**：`ReadOperations`、`BashOperations`（只有 `exec(command, cwd, {onData, signal, timeout, env})`）等，讓同一個工具定義跑在 SSH、容器或 micro-VM（`docs/extensions.md` 的 SSH 範例、`examples/extensions/gondolin`）。`spawnHook` 可在執行前改 command/cwd/env。
- **同檔寫入序列化**：工具預設並行，`edit`/`write` 以 `withFileMutationQueue` 依 realpath 排隊；不同檔仍並行。
- **使用者 bash ≠ 模型 bash**：`!cmd` 走 `AgentSession.executeBash` → `executeBashWithOperations`（`bash-executor.ts`），結果記為 `bashExecution` 訊息進 context；`!!cmd` 不進 context。串流中執行的結果先暫存，run 結束才 flush。Extension 可經 `user_bash` 事件接手（例如導向沙箱）。

**巢狀工具呼叫**（`src/core/nested-tool-calls.ts`）。問題：codemode 腳本會在一個 tool call 內呼叫其他工具，`Agent` 的 loop 看不到它們，權限 hook 也可能被繞過。做法：`ctx.executeTool()` 由 `NestedToolCallRunner` 經 pi-agent-core 的 `runToolCall` 執行，套用同一組 `beforeToolCall`/`afterToolCall`（事件帶 `parentToolCallId`），並把呼叫紀錄與 usage 寫到外層 tool result 的 `nestedCalls` / `usage`。紀錄有上限（256 筆、單筆參數 8KB、總計 32KB），超過就標記為不完整，避免 transcript 膨脹。

---

## 7. 設定分層

| 層 | 位置 | 規則 |
|---|---|---|
| 全域 | `<agent-dir>/settings.json` | 永遠載入；`defaultProjectTrust`、`cacheWarming` 只能放這裡 |
| 專案 | `.pi/settings.json` | **信任後**才載入；`sessionDir` 例外（選 session 時就要讀） |
| 執行時 | CLI flag、`SettingsManager.inMemory()` | SDK 可完全不碰檔案 |

- 合併是 deep merge（專案覆蓋全域，巢狀物件逐鍵合併），資源清單相加。`defaultTools` 有特殊語法：只含 `+name`/`-name` 時是修改繼承的清單，有一般名稱時是取代。
- 寫回只寫「本次修改過的欄位」（`modifiedFields`、`modifiedNestedFields`），在檔案鎖內讀現檔再合併：多個 pi process 同時改不同設定時不會互相覆蓋。寫入經 `writeQueue` 序列化；檔案解析失敗時不寫，避免把壞檔覆蓋成空設定。
- 未信任時寫專案設定會丟錯（`assertProjectTrustedForWrite`）。

---

## 8. Cache warmer 與 output guard

**Cache warmer**（`src/core/cache-warmer.ts`）。問題：Anthropic 等 provider 的 prompt cache 有 TTL，使用者讀回覆、想下一步的期間 cache 過期，下一則訊息就要付完整的寫入成本。做法：

- 重送「最後一個 session 請求」本身，輸出上限 1 token，在 TTL 的 90%（至少留 10 秒）時刷新。
- 只在預期節省 ≥ US$0.05 時才做；idle 模式以實測常數 `IDLE_CONTINUATION_PROBABILITY = 0.15` 估計使用者會回來的機率，並縮短最長期限（streaming 60 分鐘、idle 30 分鐘）。
- `isReplayable`：Anthropic 以 budget 計算 thinking 的模型，改 `max_tokens` 會改 cache key，所以不暖。
- 只暖「目前選擇的模型」且 transcript 仍延伸自該請求前綴的請求（`cacheContextIsCurrent`）；虛擬路由或被 Extension 改寫的請求不暖。
- 刷新用量記為 usage entry（計入 session 總額、不進 context），Extension 可以用 `cache_warming_decision` 事件覆寫決定。

**Output guard**（`src/core/output-guard.ts`）。print/JSON/RPC 模式 stdout 是協定通道，但 Extension、依賴套件隨手 `console.log` 會汙染它。`takeOverStdout()` 把 `process.stdout.write` 導到 stderr，只有 `writeRawStdout` 能寫真正的 stdout，並處理 `EAGAIN`/`ENOBUFS` 重試與 backpressure。細節見 [pi-interfaces.md](pi-interfaces.md)。

---

## 9. 信任與安全模型：刻意不做權限系統

Pi **不在每次工具呼叫前詢問**，也沒有內建 sandbox。`docs/security.md` 的論證：

1. 工具、Extension、package installer、language server 都以 pi process 的 OS 權限執行；Extension 就在同一個 process 裡，能讀 prompt、憑證、session。process 內的確認對話框擋不住同 process 的程式碼。
2. prompt injection 可以來自檔案、註解、指令輸出、模型回覆；「看 transcript」「審查 diff」都**不是**安全邊界。
3. 因此安全只能來自限制 process 能碰到的檔案、憑證、程序與網路：容器、VM、sandbox。

| 執行方式 | 保護到什麼 |
|---|---|
| 直接以使用者身分執行 | 該使用者碰不到的東西 |
| 整個 pi 在容器 / VM / sandbox 內 | 沒暴露進去的主機資源（通常是最實際的最強選項） |
| pi 在主機、只把內建工具導進隔離環境（Gondolin） | 經那些工具的動作；pi 本身與其他 Extension 仍在外面 |

`docs/containerization.md` 提供 Docker、Docker Sandboxes（proxy 在出站時替換憑證，sandbox 內只有 placeholder）、OpenShell、Gondolin 的設定。

**Project trust 只管「載入什麼」**：發現 `.pi/settings.json`、`.pi/mcp.json`、`.pi/extensions|skills|prompts|themes`、`.pi/SYSTEM.md`、`.agents/skills` 等時才需要決定；決定順序是 CLI `--approve`/`--no-approve` → 使用者層 Extension 的 `project_trust` 事件（第一個 yes/no 勝出）→ `~/.pi/agent/trust.json` 中最近的祖先目錄 → `defaultProjectTrust`（預設 `ask`；非互動模式下 `ask` 視同拒絕）。它防的是「clone 一個 repo、啟動就執行它的 Extension」，不限制工具能做什麼。

需要審批的人改用 Extension：`tool_call` handler 可以擋呼叫（`examples/extensions/permission-gate.ts`、`protected-paths.ts`、`confirm-destructive.ts`），工具的 `annotations`（`readOnlyHint`、`destructiveHint`… 與 MCP 同義）提供判斷依據；MCP 呼叫、巢狀呼叫都經過同一條管線。

---

## 10. MCP 整合點

Core 對 MCP 只做「驗證與保存註冊」（`src/core/mcp-servers.ts` 檔頭）：

- 連線、`/mcp` 指令、讀 `mcp.json` 都在**內建 Extension**（`src/extensions/mcp`，用獨立的 `@earendil-works/pi-mcp` client，不依賴官方 SDK）。內建清單 `src/extensions/index.ts` 標為 `replaceable`：任何 Extension 註冊 `/mcp`、`codemode` 或 `tool_search`，就取代內建版本而不是並存。SDK session 預設不載入內建 Extension，要自己加。
- 工具命名 `mcp__<server>__<tool>`；`exposure` 決定模型怎麼碰到它：`codemode`（預設，只能從腳本呼叫、不宣告）、`deferred`（`tool_search` 載入後才宣告）、`direct`、`hidden`，`toolExposure` 可逐工具覆寫。
- 理由是 cache 與 context 預算：大量 MCP 宣告位在 cache 最前面，改由 codemode／tool_search 間接取得，server 連上時只在對話尾端附加 `mcp_servers` section，不改工具宣告。
- `--tools` 的 allowlist 預設不過濾 MCP 工具（它們仍可經 codemode 使用），除非清單裡有 `mcp__` 開頭的項目（`AgentSession` 的 `_allowlistFiltersMcp`）。
- 專案 `.pi/mcp.json` 受 project trust 管制；Extension 可用 `pi.registerMcpServer()` 加 session 範圍的 server。

---

## 11. 設計取捨總覽

| 取捨 | 得到 | 代價 |
|---|---|---|
| 一個大 `AgentSession` 承擔所有 session 行為 | 所有介面共用、行為一致；Extension 的 `bindCore` 只需一個來源 | 4,479 行、狀態旗標多（`_isBeforeSettle`、`_abortDuringBeforeSettle`…），重入規則靠註解維持 |
| hook 以「包住前一個」安裝在 `Agent` 公開欄位 | agent-core 保持極小、無事件匯流排 | 順序靠安裝順序，多方擴充得自己串 |
| system prompt 與工具 loadout 存成 transcript 的 system 訊息差異 | resume 可重現、prompt cache 不失效 | 投影邏輯分散在多個 `transformContext` 包裝 |
| services 綁 cwd、session 可整組替換 | 跨專案 resume 正確套用專案設定 | 介面必須處理 rebind |
| 不做權限系統，只做 project trust | 不給假安全感；權限策略交給 Extension 或 OS 隔離 | 預設行為對未隔離的使用者風險高，靠文件提醒 |
| MCP、codemode、tool search 做成可替換的內建 Extension | core 不認識 MCP 協定；第三方可整套替換 | SDK 使用者要自己組 |

---

## 對照本框架

- **共用一個 session 物件的思路相同，持久化時序相反**：本框架「新增 `session` 層，應用程式與 Extension 用同一組 Command」借自 `AgentSession` 被 TUI、RPC、print 共用的做法。差別在 pi 先分派事件、在 `message_end` listener 中才 `appendMessage`，狀態主要在記憶體；本框架 `agent` 每個事實先經 `Commit` 寫入 Store 才前進，狀態 = `Project(Path)`，crash 後 `Open` 即可接續。pi 的 `prepareRequest` 每次從 `SessionManager` 重建投影，其實已接近「投影是權威」，只是沒有延伸到 crash 恢復。
- **hook 的組合方式**：pi 以 `previousX` 手動包住 `Agent` 欄位、6 個 `_install*` 方法決定順序；本框架改成固定的 hook 點、組合順序即註冊順序（design.md 第 2 章原則 6、第 10 章），hook 回傳 Command 而非直接改 runtime context，避開 pi 必須用 `_isEmittingAgentSettled`、`_deferredSettledActions` 這類旗標處理的重入。
- **Loadout 借自 pi 的 system message sections patch 與 `toolsAdded`/`toolsRemoved`**，並再往前走一步：pi 移除工具時送出 `toolsRemoved`，本框架停用工具時保留宣告（`Loadout.Disabled`）、只在尾端附註，壓縮時才真正移除，以免整段 cache 失效（design.md 7.1）。工具的 `promptSnippet`/`promptGuidelines` 對應本框架 `extension/rules` 的規則提供者。
- **內建工具與執行環境**：本框架 `extension/read`…`bash` 明說對應 pi 的同名工具；pi 的 `*Operations` 介面在本框架成為各 package 自己最小的 `Env`（design.md 9.9）。差異：本框架 `find`/`grep` 是純 Go、不下載 `rg`/`fd`，測試不依賴主機；pi 的 `withFileMutationQueue`（同檔寫入序列化）本框架的 `edit` 未見對應（`extension/edit/edit.go` 沒有鎖），而本框架的並行預設較保守（需明確標示 `Parallel`），風險較低，但仍值得考慮。
- **安全立場一致，審批機制不同**：兩者都不把權限當 Kernel 功能（本框架第 10 章「Manifest 與權限宣告：內嵌程式擋不住」與 pi 的 security.md 同一論點）。pi 的審批是 `tool_call` 中同步等待 `ctx.ui.confirm`；本框架需要跨 process 暫停，所以是可恢復的 Gate（`extension/approval`），並把 `policy` 做成官方 Extension，而 pi 只放在範例裡。
- **應用層功能留給組合根**：settings 分層、auth.json、models.json、context file 發現、project trust 在 pi 是 coding-agent 的一部分；本框架刻意不做（第 10 章「YAML 設定檔」「UI、slash 指令」屬應用層），`examples/coder` 自己讀 AGENTS.md。pi 的 context file 規則（`AGENTS.override.md` 只蓋同目錄、worktree 遮蔽、不受信任管制）可作為應用程式的參考實作。
- **仍值得借鑑**：(1) cache warmer 以預期節省金額決定是否刷新、且只暖「transcript 仍延伸其前綴」的請求，可做成 `WrapModel` 層的 Extension；(2) 巢狀呼叫紀錄的大小上限（256 筆、8KB/32KB）——本框架巢狀呼叫已走同一條 Gate 並計入 `Result.Usage`，但紀錄是否設上限值得檢查；(3) settings 只寫回修改過的欄位、在鎖內合併，適用任何多 process 共用的設定檔。
- 與 DeepSeek Harness 相比：dsh 連 agent loop 本身都是可替換的 Cordis plugin，pi 則是一個不可替換的 `AgentSession` 加上可替換的內建 Extension（MCP、codemode、tool search），本框架介於其間：Kernel 固定，其餘全部是 Extension。
