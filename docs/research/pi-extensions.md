# Pi：Extension 系統與資源／套件生態

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

Pi 的 README 開宗明義：「Pi ships with powerful defaults but skips features like sub-agents and plan mode. Ask Pi to build what you want, or install a package that does it your way.」（`packages/coding-agent/README.md`）。這句話決定了整個擴充系統的形狀：核心只提供 agent loop、session tree、內建工具與 TUI，其他功能（權限閘門、plan mode、subagent、MCP、codemode）都放在**同一個 process 內、具有完整權限的 TypeScript extension** 裡。本文整理這套系統的元件分工、載入流程、事件語意、隔離與 reload，以及圍繞它的資源（skills、prompt templates、themes）與 Pi packages 生態。

---

## 1. 元件與責任劃分

| 元件 | 責任 | 來源 |
|---|---|---|
| `loader.ts` | 以 jiti 匯入模組、建立每個 extension 的 `ExtensionAPI`、管理載入期的暫存與交易（commit／discard）、目錄 discovery 規則 | `packages/coding-agent/src/core/extensions/loader.ts` |
| `ExtensionRuntime` | **所有 extension 共用**的一份 action 表（`sendMessage`、`setActiveTools`…）；載入期是丟例外的 stub，`bindCore()` 後換成真實作；session 替換後失效（stale） | 同上 `createExtensionRuntime()` |
| `ExtensionRunner` | 依載入順序分派事件，每種事件有專屬的組合語意（`emitToolCall`、`emitContext`、`emitInput`、`emitBoundary`…）；建立各種 `ctx`；收集錯誤；解析指令／快捷鍵衝突 | `src/core/extensions/runner.ts` |
| `types.ts` | 事件、結果、`ExtensionAPI`、`ExtensionContext` 家族的型別（2300 行，是事實上的規格） | `src/core/extensions/types.ts` |
| `wrapper.ts` | 把 `ToolDefinition` 包成 pi-agent-core 的 `AgentTool`，注入 `ExtensionToolContext` | `src/core/extensions/wrapper.ts` |
| `AgentSession` | 把 runner 接到 agent-core 的 `beforeToolCall`／`afterToolCall`／`transformContext` hook；合併內建工具與 extension 工具；實作 `reload()` | `src/core/agent-session.ts` |
| `DefaultResourceLoader` | 決定要載入哪些 extension／skill／prompt／theme、處理 project trust 的兩段式載入、內建 extension 的替換 | `src/core/resource-loader.ts` |
| `DefaultPackageManager` | 解析 settings 中的 `packages`、安裝 npm／git 來源、過濾資源、決定 scope 與 identity | `src/core/package-manager.ts` |
| `createEventBus()` | extension 之間的無型別 pub/sub | `src/core/event-bus.ts` |

```
 settings.json / .pi/ / -e / SDK
            │
            ▼
 PackageManager.resolve() ──► ResolvedPaths（extensions, skills, prompts, themes + metadata）
            │
            ▼
 ResourceLoader.reload()
   ├─ (trust pre-pass) 只載 user/global + CLI extensions ─► project_trust
   ├─ loadExtensionsCached(paths) ─► loader: jiti import ─► factory(pi) ─► Extension{handlers,tools,…}
   ├─ builtin:<name> 內建 extension（可被取代）
   └─ skills / prompts / themes / AGENTS.md / SYSTEM.md
            │
            ▼
 AgentSession._buildRuntime()
   ├─ new ExtensionRunner(extensions, runtime, …)
   ├─ runner.bindCore(actions)  ← 載入期排隊的 provider／MCP／virtual model 在此 flush
   └─ _refreshToolRegistry()    ← 內建工具 + extension 工具 + SDK customTools
            │
            ▼
 agent-core Agent：beforeToolCall / afterToolCall / transformContext → runner.emit*()
```

關鍵分層：pi-agent-core 只知道幾個通用 callback；**事件名稱、ctx、UI、session 控制都屬於 coding-agent 層**。`AgentSession` 只安裝一次 hook，而 callback 在執行時才讀 `this._extensionRunner`，所以 reload 換掉 runner 不需要重裝 hook（`_installAgentToolHooks` 的註解）。

---

## 2. 載入：模組、factory 與 jiti

### 2.1 Discovery

| 位置 | 規則 |
|---|---|
| `~/.pi/agent/extensions/`、`.pi/extensions/` | 只看一層：`*.ts`／`*.js`；子目錄的 `index.ts`／`index.js`；或子目錄 `package.json` 的 `pi.extensions` |
| settings 的 `extensions` | 檔案或目錄；目錄先看 manifest／index，否則掃描其中的檔案 |
| settings 的 `packages` | npm／git／本機套件（第 9 節） |
| `-e <path|npm:|git:>` | 只在這次執行有效（scope `temporary`） |
| `builtin:<name>` | 隨 Pi 出貨的 extension：`llama.cpp`、`codemode`、`tool-search`、`mcp`（`src/extensions/index.ts`） |
| SDK `createAgentSession({ extensions })` | inline factory，名稱為 `<inline:name>` |

「只看一層」是刻意的：大型套件必須用 manifest 宣告入口，避免遞迴掃描把 helper 模組當成 extension（`discoverExtensionsInDir` 的註解）。

### 2.2 jiti 的三種模式

文件說「透過 jiti 載入，所以 TypeScript 不需編譯」。原始碼的實際分支（`loadExtensionModule`）：

| 執行形態 | jiti 入口 | 模組解析 |
|---|---|---|
| 一般 Node（npm 安裝的 dist） | `jiti`（lazy transform：先試原生載入，失敗才載入 Babel 轉譯） | `alias`：把 `@earendil-works/pi-*`、`typebox` 指到 Pi 自己的 dist 檔案 |
| 原始碼 TS 執行（開發） | 同上 | `virtualModules` + `tsconfigPaths` |
| Bun 編譯 binary／Node SEA／bundled Node | `jiti/static`（讓 bundler 嵌入 Babel） | `virtualModules`、`tryNative: false` |

所以並不是 Node 的 strip-only 型別剝除；是 jiti 的「原生優先、必要時 Babel 轉譯」（`jiti-loader.ts`、`jiti-static-loader.ts` 的註解）。`moduleCache: false` 讓每次匯入都重新求值，這是 `/reload` 能真正換掉程式碼的前提。

**為什麼要 alias／virtual modules？** 問題：extension 若自帶一份 `@earendil-works/pi-tui`，`instanceof`、registry、TUI 元件就和宿主不是同一份類別。解法：宿主把這些 import 映射到自己的實例（`virtual-modules.ts`），並要求套件把它們列在 `peerDependencies: "*"` 而不是 `dependencies`；偵測到違規時發出 extension warning（`docs/packages.md`）。`@earendil-works/pi-ai` 根路徑刻意指向 `compat` 入口，讓舊 API 的 extension 繼續可用。舊名 `@mariozechner/*`、`@sinclair/typebox` 也映射到同一份。

### 2.3 Factory 與載入狀態機

Extension 是 `export default function (pi: ExtensionAPI): void | Promise<void>`（`ExtensionFactory`）。非同步 factory 會被 await，完成後才進入 `session_start`、`resources_discover` 與 provider flush。

```
        createExtensionAPI()
              │
          [loading] ── factory throws ──► [failed]：discard()，取消載入期訂閱，API 之後一律丟例外
              │ factory resolves
              ▼ commit()：寫入 flag 預設值、套用排隊的 provider/MCP/virtual model 變更
          [active]
              │ reload / new / resume / fork
              ▼ runtime.invalidate()
          [stale]：所有 pi.* 與舊 ctx 丟出「ctx is stale…」，event bus 訂閱自動取消
```

不變量與理由：

- **註冊在載入期可用、動作不可用**。`registerTool`、`on` 寫進 extension 自己的集合；`sendMessage` 等 action 在 `bindCore()` 前是丟例外的 stub。因為 factory 執行時 session、model registry 可能還不存在。
- **載入是交易**。factory 拋錯時，透過 `applyRuntimeChange` 排隊的 provider／MCP 變更不會套用，載入期的 event bus 訂閱會撤回；失敗的 extension 不留下半套註冊。
- **factory 不得啟動長壽資源**。factory 可能在根本不會開 session 的呼叫中執行（例如 `pi --list-models`），背景程序、socket、watcher 要延到 `session_start`，並在 `session_shutdown` 冪等關閉（`docs/extensions.md` 的 Long-lived resources）。

---

## 3. ExtensionAPI：可以註冊什麼

| 類別 | API | 生效時機 | 同名衝突 |
|---|---|---|---|
| 事件 | `pi.on(event, handler)` → 回傳 unsubscribe | 立即；不影響進行中的 dispatch（handler 清單先 snapshot） | 全部執行 |
| 工具 | `registerTool(def)` | 載入期或之後皆可，立即 `refreshTools()` | 覆蓋內建工具（無警告）；extension 之間先載入者勝，另記診斷 |
| 工具外觀 | `exposure`（`direct`／`model-only`／`codemode`／`deferred`／`hidden`）、`namespace`、`annotations`、`prepareLoadout`、`reachesTools` | 隨工具 | — |
| 指令 | `registerCommand(name, { handler, getArgumentCompletions })` | 立即 | 全部保留，依載入順序加後綴 `/review:1`、`/review:2` |
| 快捷鍵 | `registerShortcut(key, …)` | 互動模式建立 keybinding 時 | `restrictOverride` 的內建鍵跳過；其他內建鍵與 extension 之間後者勝，皆記警告 |
| CLI flag | `registerFlag(name, { type, default })`、`getFlag()` | factory 中 `getFlag` 只拿到預設值 | 先載入者勝 + 診斷 |
| 模型 | `registerProvider`、`unregisterProvider`、`registerVirtualModel` | 載入期排隊，`bindCore` flush；之後立即生效 | provider 依 registry 規則 |
| MCP | `registerMcpServer`、`getMcpServers` | 載入期註冊者在 session 開始時連線 | 他人已註冊的名稱直接拋錯；`mcp.json` 同名優先 |
| 渲染 | `registerMessageRenderer`、`registerEntryRenderer`、`registerToolRenderer`、`registerMarkdownTransformer` | 立即 | markdown transformer 依載入順序串接 |
| Session | `sendMessage`、`sendUserMessage`、`appendEntry`、`setSessionName`、`setLabel` | 需 bind 後 | — |
| 狀態 | `setActiveTools`、`setModel`、`setThinkingLevel`、`getAllTools`、`getCommands`、`getSettings`、`exec` | 需 bind 後 | — |
| 協作 | `pi.events.on/emit` | 立即 | 無命名空間保護 |

兩個值得注意的設計：

1. **工具覆蓋按「槽」繼承渲染**。覆寫 `read` 卻沒給 `renderCall`／`renderResult` 時，沿用內建的渲染；但 `promptSnippet`／`promptGuidelines` **不**繼承，必須自己寫。理由：執行與呈現是兩件事，包一層存取控制不該被迫重寫 UI；prompt 文字則屬於語意，繼承可能錯配。
2. **工具不能取消註冊**，只能用 `exposure: "hidden"` 重新註冊收回。這讓「工具名稱」在 session 內保持穩定，transcript 中的舊 tool call 永遠找得到定義。

---

## 4. 事件模型

### 4.1 生命週期

```mermaid
flowchart TD
    Cmd{"/name 是 extension 指令?"} -->|是| H[執行 handler，不觸發 input]
    Cmd -->|否| In[input] --> Exp["/skill:、/template 展開"] --> BAS[before_agent_start]
    BAS --> AS[agent_start] --> T[[turn_start → context → context_with_system → provider hooks → message_* → tool_* → turn_end]]
    T --> AE[agent_end] --> More{"retry/compaction/佇列?"}
    More -->|是| AS
    More -->|否| BS[agent_before_settle] --> C{"continue?"}
    C -->|是| AS
    C -->|否| ST[agent_settled]
```

`agent_end` **不是**閒置訊號（之後可能還有自動 retry、compaction 重試、follow-up）；要知道「Pi 不會再自己跑」只能用 `agent_settled`。這是把「低階 agent run」與「使用者感知的一次回覆」分成兩層的結果。

### 4.2 事件清單與語意

| 類別 | 事件 | 能做什麼 |
|---|---|---|
| 啟動 | `project_trust` | 回 `{ trusted: "yes"|"no"|"undecided", remember? }`；第一個 yes/no 勝出，只有 user/global 與 CLI extension 參與 |
| 資源 | `resources_discover` | 回傳額外的 `skillPaths`／`promptPaths`／`themePaths`（累加） |
| 資源 | `mcp_servers_change` | 有人處理它，代表「我負責連線 MCP server」 |
| Session | `session_start`／`session_shutdown`（帶 `reason`） | 建立與清理 session 範圍的資源與記憶體狀態 |
| Session | `session_before_switch`／`_fork`／`_compact`／`_tree` | 閘門：回 `{ cancel: true }` 短路；compact／tree 還能提供自訂摘要 |
| Session | `session_compact`、`session_compact_failed`、`session_tree`、`session_info_changed` | 通知 |
| Agent | `before_agent_start` | 注入一則持久訊息、修改 `systemPromptOptions`（結構化，可 diff）或整份 `systemPrompt`（串接） |
| Agent | `turn_end`、`agent_before_settle` | **boundary**：提出 draft entries（`custom`、`custom_message`、`context_edit`、`compaction`）與 `continue` |
| Agent | `agent_start`／`agent_end`／`agent_settled`／`turn_start`、`ui_prompt_start/end` | 通知 |
| 訊息 | `message_start`／`message_update`／`message_end` | `message_end` 可替換最終訊息（role 不可變） |
| 請求 | `context` | 只看對話（不含 system 訊息）的深拷貝，回傳新陣列；串接 |
| 請求 | `context_with_system` | 看完整 transcript（含 system 與工具宣告 patch），回傳值原樣送出 |
| 請求 | `before_provider_headers`（就地改）、`before_provider_request`（換 payload）、`after_provider_response`、`provider_stream_event` | provider 層的觀察與改寫 |
| 請求 | `cache_warming_decision` | 最後一個回 action 的勝出 |
| 模型 | `model_select`、`thinking_level_select` | 通知 |
| 工具 | `tool_execution_start/update/end` | 通知；`_end` 對每個 finalized call 都會發（含被擋、未知工具） |
| 工具 | `tool_call` | 就地改 `event.input`（不再驗證）；回 `{ block, reason, terminate }`，第一個 block 短路 |
| 工具 | `tool_result` | 像 middleware 串接，回部分 patch（`content`、`details`、`isError`、`usage`…） |
| 使用者 | `user_bash`（`!`、`!!`） | 回 `{ operations }`（換後端，如 SSH）或 `{ result }`（直接給結果） |
| 使用者 | `input` | `continue`／`transform`（串接）／`handled`（第一個勝出，不進 agent） |

### 4.3 六種組合語意

`docs/extensions.md` 的 Handler Composition 把上表歸納成六種模式，`runner.ts` 每種各有專屬的 `emit*`：

| 模式 | 例子 | 實作重點 |
|---|---|---|
| 通知 | `agent_start`、`message_update` | 回傳值忽略；串流事件上不要做慢工作 |
| 就地修改 | `tool_call.input`、`before_provider_headers.headers` | 後面的 handler 看得到前面的修改 |
| 串接轉換 | `input`、`context`、`tool_result`、`message_end`、`before_provider_request` | 每個 handler 收到上一個的輸出 |
| 閘門 | `tool_call`、`session_before_*`、`user_bash`、`input: handled` | 第一個否決者短路 |
| 可行動邊界 | `turn_end`、`agent_before_settle` | 每個 handler 看到目前為止的 proposal 與用它重建的 `context`；全部跑完後整體驗證再 append |
| 最後覆寫 | `cache_warming_decision` | 最後一個回 action 者勝 |

順序規則只有一條：**extension 載入順序，再來是同一 extension 內的註冊順序**。沒有 priority。

### 4.4 幾個設計細節的「為什麼」

- **`context` 拿不到 system 訊息**。問題：extension 做 windowing 或從 compaction 摘要切片時，很容易把系統提示與工具宣告一起切掉。解法：`emitContext` 只交出對話；若回傳的陣列有變，`restoreSystemMessages` 把目前的 prompt sections 與工具宣告重放成一則開頭的 system 訊息；沒變就保留原位置，讓支援 mid-conversation system 訊息的模型保住 cache prefix。真要動 system 的，用第二階段 `context_with_system`，並自負「index 0 必須是 system」的責任。
- **`before_agent_start` 偏好結構化修改**。改 `systemPromptOptions.sections`／`selectedTools` 時，Pi 對 prompt sections 做 diff，只附加一則 patch system 訊息；直接回 `systemPrompt` 則整份替換，每次變更都是 cache miss。
- **boundary 用 draft 而不是直接寫入**。`turn_end` 在 assistant 與 tool result 已持久化之後、低階 `turn_end` 之前執行；handler 只能回傳 draft，`emitBoundary` 每輪都用 `buildContext(entries)` 重建預覽，最後整批驗證。驗證失敗就整批丟棄（`valid: false`），避免「部分套用的語意錯誤」；但文件也坦白「persistence is not transactional」。`continue: true` 保證「至少再一次」provider 請求，不會疊加；無條件 `continue` 會造成無限迴圈，需自行加守衛。
- **`tool_call` 前先排空事件**。Pi 在呼叫 handler 前等先前的 agent 事件流過 `AgentSession`，所以 `ctx.sessionManager` 已包含目前的 assistant 訊息；但並行模式下，同一則訊息裡兄弟 tool call 的結果不保證可見。
- **巢狀工具呼叫走同一條路**。`ctx.executeTool()` 發出的呼叫同樣經過驗證、`tool_call`、`tool_result`，事件帶 `parentToolCallId`、id 為 `<parent>/<n>`；不進 transcript，只在呼叫者的結果上留有上限的 `nestedCalls` 紀錄。權限 extension 因此不會被 codemode 繞過。

---

## 5. ExtensionContext 家族與 UI

| Context | 拿到的地方 | 額外能力 |
|---|---|---|
| `ProjectTrustContext` | `project_trust` | 只有 `cwd`、`mode`、`hasUI` 與 select/confirm/input/notify |
| `ExtensionContext` | 所有事件 handler、快捷鍵 | `ui`、`mode`、`hasUI`、`cwd`、`isProjectTrusted()`、唯讀 `sessionManager`、`modelRegistry`／`model`、`signal`、`isIdle()`／`abort()`、`compact()`、`getContextUsage()`、`getSystemPrompt()`、`shutdown()` |
| `ExtensionToolContext` | 工具 `execute()` | 加上 `tools`、`executeTool()` |
| `ExtensionCommandContext` | 指令 handler | 加上 `waitForIdle()`、`newSession()`、`fork()`、`navigateTree()`、`switchSession()`、`reload()`、`getSystemPromptOptions()` |
| `ReplacedSessionContext` | `withSession` callback | 綁定到新 session 的 `sendMessage`／`sendUserMessage` |

**為什麼 session 控制只給指令？** 問題：事件 handler 在 agent run 裡面執行，若在 `tool_call` 中呼叫 `fork()`，fork 要等 agent 閒置，而 agent 正在等 handler，會死鎖。解法：只有使用者觸發的指令（在 run 之外）拿得到這些方法；工具若想觸發 reload，要記下請求，在 `agent_settled` 用 `sendUserMessage("/cmd", { expandPromptTemplates: true })` 轉成指令（`examples/extensions/reload-runtime.ts`）。

**Stale ctx**。session 替換後舊 `pi` 與舊 ctx 會丟出明確的錯誤訊息。`withSession` 仍在舊 closure 中執行（舊 instance 可能已跑完 shutdown 清理），所以只能捕獲字串、id 這類純資料。文件專門用一節「footguns」說明，顯示這是使用者常犯的錯。

**UI 能力**（`ExtensionUIContext`）：對話框 `select`／`confirm`／`input`／`editor`（可帶 timeout 與 `AbortSignal`）、`notify`、footer `setStatus`、`setWidget`（編輯器上／下）、`setFooter`／`setHeader`／`setTitle`、working indicator、`addAutocompleteProvider`（疊在內建之上，不認識的就委派）、`setEditorComponent`（如 vim 模式）、`custom()`（完整 TUI 元件與 overlay）、主題切換。依模式降級：

| 模式 | `ctx.mode` | `hasUI` | 行為 |
|---|---|---|---|
| 互動 | `tui` | true | 全部可用 |
| RPC | `rpc` | true | 對話框與通知走 JSON 協定；`custom()` 回 `undefined` |
| JSON | `json` | false | UI 方法是 no-op |
| Print | `print` | false | extension 照跑但不能詢問 |

未綁定 UI 時 runner 使用 `noOpUIContext`：`confirm` 回 `false`、`select` 回 `undefined`。因此「沒有 UI 就預設拒絕」是自然的 fail-closed 結果，前提是 extension 正確處理 `false`。

---

## 6. Extension 之間：順序、衝突與 event bus

**順序**由資源解析決定（第 10 節）。同一份順序同時用於事件分派、工具先到先得、flag 先到先得、指令後綴編號。

**內建 extension 可被取代**。`codemode`、`tool-search`、`mcp` 標為 `replaceable`；`omitReplacedExtensions()` 發現其他 extension 註冊了同名的工具、指令或 flag（例如第三方 MCP extension 註冊 `/mcp`），就**不載入**內建版本並發出警告，而不是讓兩者同時連線同一批 server。理由寫在註解：「a loaded extension cannot be unloaded」，所以這個判斷必須在載入後、綁定前做。

**衝突是診斷，不是失敗**。`detectExtensionConflicts()` 對工具與 flag 的重名產生 error 等級的診斷，但「Keep all extensions loaded… precedence is handled by load order」。

**Event bus**（`pi.events`）是包住 Node `EventEmitter` 的無型別 channel：

- `emit` 不等待 handler（handler 是 async 包裝，錯誤以 `console.error` 吞掉）。
- 整個 ResourceLoader 共用一個 bus，跨 reload 存活；但每個 runtime 透過 `trackEventBusSubscription` 追蹤自己的訂閱，`invalidate()` 時全部取消，舊 instance 不會收到新事件。
- 沒有命名空間或型別；慣例是 `my-ext:event` 這種前綴（`examples/extensions/event-bus.ts`）。

這是刻意的最小機制：extension 之間要更強的契約時，可以直接 import 對方的 npm 套件，但 Pi 也警告「installed packages load with separate module roots」，不保證共享實例（`docs/packages.md`）。

---

## 7. 錯誤隔離

| 位置 | 行為 | 理由 |
|---|---|---|
| 模組匯入／factory 拋錯 | 記入 `errors`，跳過該 extension，其他照常；API 進入 `failed` | 單一壞 extension 不應讓 Pi 無法啟動 |
| 一般事件 handler | `emit()` 捕捉，`emitError()` 通知 listener（UI 顯示），繼續下一個 handler | 觀察型 extension 的 bug 不該中斷 agent |
| `tool_call` handler | `emitToolCall` **不捕捉**；`AgentSession._beforeToolCall` 把例外轉成阻擋 | 安全閘門必須 fail-closed |
| `user_bash` handler | 記錯後重新拋出，命令被擋，不會退回本機執行 | 同上：可能是遠端執行的替代者壞了 |
| boundary handler | 記錯，後面的 handler 照跑；整批 draft 驗證失敗則全部丟棄 | 避免部分套用 |
| 工具 `execute` 拋錯 | 轉成 `isError` 結果交給模型 | 錯誤是給模型看的資料 |
| provider 註冊失敗 | `bindCore` 中逐一捕捉，記為 `register_provider` 錯誤 | 一個壞 provider 不影響其他 |
| event bus handler | `console.error` 後吞掉 | bus 是 fire-and-forget |
| 套件安裝失敗 | 警告、略過該套件資源；下次啟動或 `/reload` 重試（`pi install` 本身則非零結束） | 離線也能啟動 |

注意這不是**安全**隔離：extension 與 Pi 同 process、同權限，可以讀 prompt、憑證與 session（`docs/security.md`）。Pi 的隔離只針對「可靠性」，安全邊界交給作業系統、容器或 VM（`examples/extensions/sandbox/`、`gondolin/` 就是把工具執行搬進沙箱的 extension）。

---

## 8. Hot reload 與 session 替換

`/reload`（或指令內 `ctx.reload()`）的流程（`AgentSession.reload()`）：

```
emit session_shutdown{reason:"reload"} ─► oldRunner.invalidate()（舊 pi/ctx 變 stale）
 ─► settingsManager.reload() ─► resetApiProviders()
 ─► resourceLoader.reload()：clearExtensionCache()，jiti 重新匯入（moduleCache:false）
 ─► _buildRuntime()：新 ExtensionRunner；沿用舊 flag 值；保留目前 active tools，
     新 extension 晚註冊的工具（如 MCP）先列為 pending
 ─► emit session_start{reason:"reload"} ─► resources_discover{reason:"reload"}
```

- agent 執行中不能 reload；`await ctx.reload()` 之後的程式碼仍是**舊版本**，建議 `await ctx.reload(); return;`。
- `/new`、`/resume`、`/fork` 也走「shutdown → 重建 runtime → start」，但用 `loadExtensionsCached`：同一 cwd 下重用已匯入的 factory（不重新求值模組），但**重新執行 factory**，得到新的 extension instance；cwd 改變時清快取。
- 主題另有檔案層級的 hot reload：只監看作用中的 `<agent-dir>/themes/<name>.json`（`docs/themes.md`）。

**這套設計成立的前提是「記憶體狀態只是快取」**。文件的 State Management 一節要求有狀態的 extension 把狀態放進工具結果的 `details`（或 `appendEntry` 的 custom entry），並在 `session_start` 與 `session_tree` 從 `getBranch()`（不是全部 entries）重建；`examples/extensions/todo.ts` 是範本。這樣 reload、resume、`/tree` 換分支之後，狀態自然跟著分支走。

---

## 9. Pi packages 與套件管理

**問題**：一個功能常常同時需要 extension（程式）、skill（說明）、prompt template（工作流）、theme；要能用一個識別碼分享、固定版本、在專案間共用。

**解法**：Pi package 就是一個目錄或 npm 套件，用慣例目錄（`extensions/`、`skills/`、`prompts/`、`themes/`）或 `package.json` 的 `pi` manifest 宣告資源（`src/core/pi-manifest.ts`）。

| 來源 | 例子 | 安裝位置（user／project） | 版本 |
|---|---|---|---|
| npm | `npm:@foo/bar@1.0.0` | `~/.pi/agent/npm/`／`.pi/npm/` | 有版本即固定 |
| git | `git:github.com/u/r@v1`、https URL | `~/.pi/agent/git/<host>/<path>`／`.pi/git/` | tag／commit 固定；update 只 reconcile，不移動 ref |
| 本機 | `./pkg` | 原地載入，不複製、不安裝依賴 | — |
| `-e` 暫用 | `pi -e npm:…` | agent 目錄下的 tmp | ref 納入 hash，各自 checkout |

架構重點：

- **Identity 與 scope**。npm 以套件名、git 以不含 ref 的 repo URL、本機以絕對路徑識別（`getPackageIdentity`）。project 與 user 都宣告同一套件時 project 取代 user；project 項目設 `autoload: false` 時則變成疊在 user 項目上的過濾 delta（`dedupePackages`）。
- **過濾只能收窄**。settings 的物件形式可用 glob、`!pattern`、`+path`、`-path` 選資源，但「Filters narrow the package manifest. They do not expose resources that the package itself did not declare.」
- **依賴政策**。只安裝 `dependencies`（npm 用 `--omit=dev --legacy-peer-deps`，pnpm／bun 關閉 auto-install-peers），以免把宿主提供的 `pi-*` 再裝一份。原始碼中套件安裝參數未見 `--ignore-scripts`（`package-manager.ts`），也就是第三方套件的 lifecycle script 會執行；這與「extension 本來就有完整權限」的信任模型一致。
- **Changelog**。套件更新後，下次啟動在「Extension Updates」顯示比上次看過版本更新的 `CHANGELOG.md` 條目。
- **CLI**：`pi install|remove|update|list`、`pi config`（啟用／停用資源與內建 extension）。`pi update --self` 也在同一個 `package-manager-cli.ts`。

**install-lock 是另一回事**。`packages/coding-agent/install-lock/` 是從根 lockfile 產生、給 pi.dev 安裝程式固定 **Pi 自身**傳遞依賴的 lockfile；生成腳本 `scripts/generate-coding-agent-install-lock.mjs` 對帶 lifecycle script 的依賴有明確 allowlist（`README.md` 的 Supply-chain hardening）。managed 安裝的自我更新用 `proper-lockfile` 鎖住 `<root>/update`，在 staging 目錄 `npm ci --ignore-scripts`，以 `--version` 煙霧測試後原子地切換 `current-version`，並保留目前與正在執行的版本供回滾（`runManagedSelfUpdate`）。換句話說：Pi 對自己的供應鏈非常嚴格，對使用者選擇安裝的套件則交由使用者負責。

---

## 10. Skills、Prompt templates、Themes

三者都是**非程式**資源，形狀刻意由弱到強排列：

| 資源 | 形式 | 進入 context 的方式 | 適用 |
|---|---|---|---|
| Prompt template | `prompts/*.md`，frontmatter `description`、`argument-hint` | `/name args` 在 `input` 之後展開，支援 `$1`、`$@`、`${1:-default}`、`${@:N:L}` | 重複使用同一段提示 |
| Skill | 含 `SKILL.md` 的目錄（Agent Skills 規格），可附 scripts／references／assets | system prompt 只列 `<available_skills>`（名稱、描述、路徑）；模型用 read 工具讀全文；`/skill:name` 強制載入 | 需要更多說明與附檔，但不需要新的執行介入點 |
| Extension | TypeScript | 任意 | 需要工具、閘門、UI |

**Skill 的漸進揭露**（`formatSkillsForPrompt`，`src/core/skills.ts`）：清單只放 metadata，內文等模型判斷需要時才讀，讓大量 skill 不佔 context。讀檔工具被隱藏時，提示改成「用 bash 讀」或不指名工具。`disable-model-invocation: true` 的 skill 不列出，只能用指令叫用。`/skill:name` 展開成 `<skill name=… location=…>References are relative to …</skill>` 區塊加上使用者參數（`agent-session.ts`）。同名時先發現者勝並警告；欄位問題多半只是警告，不中止啟動。

**Themes**：JSON（OKHSL 色值、`vars` 可互相引用），strict schema；內建 `system` 主題從終端回報的 ANSI 色推導，並保證 4.5:1 對比。extension 可透過 `resources_discover` 動態加入任何一種資源路徑（`examples/extensions/dynamic-resources/`）。

---

## 11. Project trust 與資源載入順序

**問題**：clone 一個陌生 repo，裡面的 `.pi/extensions/` 會在啟動時以你的權限執行。**解法**：`.pi/settings.json`、`.pi/mcp.json`、`.pi/{extensions,skills,prompts,themes}`、`.pi/SYSTEM.md`、`.pi/APPEND_SYSTEM.md`、祖先目錄的 `.agents/skills` 都要先通過 trust 才載入（`docs/security.md`）。

兩段式載入（`ResourceLoader.reload({ resolveProjectTrust })`）：

1. **Pre-pass**：強制 `projectTrusted = false`，只載入 user/global 與 CLI extension（`loadProjectTrustExtensions`）。
2. 決定 trust：`--approve`／`--no-approve` → `project_trust` handler（第一個 yes/no）→ `~/.pi/agent/trust.json` 最近祖先的紀錄 → `defaultProjectTrust`（預設 `ask`；非互動模式下 `ask` 等同拒絕）。
3. **Final pass**：重用 pre-pass 已載入的 instance（factory 不重跑），只載入其餘路徑；最後才加入 `builtin:*`，因為 project settings 可能停用它們，而載入後無法卸載。

最終 extension 順序（`resource-loader.ts` 的 `mergePaths(cli, enabled)` 與 `PackageManager.resolve()`）：

```
-e（CLI） → project packages → user packages → project settings `extensions` → user settings `extensions`
  → .pi/extensions（已信任時）→ ~/.pi/agent/extensions → builtin:* → SDK inline factories
```

project 排在 user 前面，是為了讓「cwd 的資源在名稱衝突時勝出」（`resolve()` 的註解）。

Pi 對 trust 的定位很克制：它**只**管「哪些專案資源在啟動時載入」。`AGENTS.md`／`CLAUDE.md` 不受 trust 管制照樣載入；trust 也不限制工具能碰什麼；而且 `sessionDir` 在 trust 之前就讀了。文件直說「Watching the transcript, using project trust, and reviewing changes do not create a security boundary.」

---

## 12. 範例與「不內建」的哲學

`examples/extensions/` 有約 80 個範例檔案與目錄（索引見其 `README.md`），本身就是 API 的參考實作。幾個代表：

| 範例 | 展示的架構手法 |
|---|---|
| `permission-gate.ts`、`protected-paths.ts` | `tool_call` 閘門 + `ctx.ui.confirm`；權限不是核心功能 |
| `plan-mode/` | 組合幾乎所有 API：`registerFlag("plan")`、`/plan`、`Ctrl+Alt+P`、`setActiveTools` 拿掉 edit/write、`tool_call` 做 bash allowlist、`context` 過濾、`before_agent_start` 注入指令、`turn_end` 追蹤 `[DONE:n]`、`appendEntry` 持久化、`session_start` 還原 |
| `subagent/` | 一個 `registerTool`，以 `spawn` 執行獨立的 `pi --mode json -p --no-session` 子程序，串流事件、可並行、Ctrl+C 傳遞；agent 定義是 `~/.pi/agent/agents/*.md`，工作流是 prompt template |
| `todo.ts` | 狀態放在 `details`，從分支重建 |
| `ssh.ts`、`sandbox/`、`gondolin/` | 用工具的 pluggable operations 與 `user_bash` 把執行搬到遠端或 VM |
| `custom-compaction.ts` | `session_before_compact` 提供自訂摘要 |
| `jev-router.ts` | `registerVirtualModel`：規劃與實作分派到不同模型 |
| `preset.ts` | flag + 指令 + `setModel`／`setActiveTools`／`setThinkingLevel` 組成設定組合 |

為什麼 subagent、plan mode 不內建？從原始碼能讀出的理由：

- **做法沒有共識**。subagent 可以是子程序、同 process 的另一個 Agent、或遠端；plan mode 可以是唯讀工具集、獨立模型或審批流程。內建任何一種都會變成其他做法的障礙；做成 extension，使用者可以換掉、fork、或請 Pi 自己寫一個（extensions.md 首行：「Pi can create extensions. Ask it to build one for your use case.」）。
- **API 必須夠用**。官方把 `codemode`、`tool-search`、`mcp` 也寫成（可替換的）內建 extension，只用公開的 `exposure`、`prepareLoadout`、`reachesTools`、`executeTool`——文件明說「another tool can implement the same behavior under a different name」。核心功能用 extension API 實作，就證明了 API 的完整性。
- **核心保持可理解**。核心只負責 loop、session tree、工具、TUI 與正確的 hook 語意；複雜度推到可選、可移除的邊緣。

---

## 13. 設計取捨一覽

| 取捨 | Pi 的選擇 | 代價 |
|---|---|---|
| 隔離 vs 能力 | 同 process、完整權限、可存取內部物件 | 無安全邊界；壞 extension 可以拖垮或洩漏一切 |
| 固定 hook vs 豐富事件 | 約 40 種事件、6 種組合語意 | 學習成本高；文件 3300 行，需要大量「footgun」說明 |
| 可變 handle vs 回傳值 | 給 ctx 方法，並以 context 類型區分可用範圍 | 需要 stale 偵測、deadlock 規則、`withSession` 這類補丁 |
| 衝突處理 | 載入順序優先，產生診斷但不失敗 | 覆蓋內建工具無警告；行為取決於安裝順序 |
| Reload 粒度 | 整個 runtime 重建，狀態從 session 重建 | extension 必須把狀態寫進 session 才能撐過 reload |
| 套件信任 | 使用者自負；只有 project 資源受 trust 管制 | lifecycle script 與 extension 程式碼皆以使用者權限執行 |

---

## 對照本框架

- **擴充單位與組合方式**：Pi 是執行期 discovery 的 TS 模組 `factory(pi)`，有 manifest、packages、settings 與 trust；本框架是 Go 型別 `Install(b *Builder) error`，由組合根靜態給 `[]Extension`（4.7），第 10 章明列不做 manifest、YAML 設定與外部程序 extension。兩邊都要求「註冊時不做 I/O」：Pi 在文件中建議（factory 不開長壽資源），本框架寫成 `Install` 的契約。
- **Hook 數量與語意**：Pi 的六種組合語意大致對應本框架固定的 9 個 hook——`input`→`OnInput`、`before_agent_start`→`BeforeRun`、`tool_call`→`ToolGate`、`tool_result`→`WrapTool`、`turn_end`／`agent_before_settle`→`AfterIteration`／`BeforeSettle`、通知類→`Observe`。決策紀錄明說不採用 `context`／`context_with_system`，暫時轉換統一用 `WrapModel`。Pi 的 boundary「draft entries + `continue`」與本框架「回傳 `[]Command`，含 `Continue`／`End`」幾乎同構，本框架用封閉的 Command 集合取代 draft entry 型別清單。
- **可變 ctx vs Command 值**：Pi 用 `ExtensionCommandContext` 區分哪裡能呼叫 `fork`／`navigateTree`，再用 stale 例外與 `withSession` 補救；本框架把操作做成 hook 回傳的 Command，`Checkout` 只給應用程式在閒置時呼叫（原則 8、決策紀錄）。這是從 Pi 的 footgun 學到、在型別層面消除的部分。
- **閘門與錯誤**：兩者的權限閘門都在參數驗證之後、依序執行。Pi 在 handler 內同步 `await ctx.ui.confirm`，handler 拋錯就擋（fail-closed）；本框架的 `ToolGate` 可回傳 `Suspend`，跨 process 以 `Resume` 交回原本那一層，並且「錯誤是資料」，不靠例外。
- **衝突規則**：Pi 讓 extension 靜默覆蓋內建工具、extension 之間先載入者勝並發診斷、指令加 `:n` 後綴；本框架 `AddTool` 同名時 `Open` 直接失敗，順序只用於 hook 執行，沒有隱性覆蓋。Pi「內建 extension 可被取代」與本框架「官方 extension 與自訂地位相同」出發點一致，但本框架交給組合根決定裝哪個，不需要 `omitReplacedExtensions` 這類推斷。
- **狀態與 reload**：Pi 只是建議「狀態放進 `details`／custom entry，從分支重建」，本框架把它提升為 Kernel 不變量（State = fold(Path)、每次 `Open` 從 Path 重建，對應 `State.Custom`、`State.ToolResults`）。Go 沒有 hot reload；對應做法是應用程式以新的 `[]Extension` 重新 `Open`，效果和 Pi 的「shutdown → 重建 runtime → session_start」相同，而且不需要 stale 偵測。
- **Skill 與 extension 間協作**：兩者都以 `<available_skills>` 做漸進揭露，也都讓 `disable-model-invocation` 的 skill 不列出。Pi 靠模型自己的 read 工具讀 `SKILL.md`，本框架提供專屬的 `skill` 工具與延遲載入的 `Body`（支援資料庫、embed）。Extension 之間，Pi 用無型別的 `pi.events`，本框架用 export Go interface（9.10，如 `rules.Provider`），換到編譯期檢查。
- **仍值得借鑑**：(1) 載入期交易式註冊（commit／discard）讓單一 extension 失敗時只略過自己；本框架目前 `Install` 出錯就讓整個 `Open` 失敗，對多租戶情境可以考慮「可選 extension」的降級策略。(2) `tool_execution_end` 保證每個 finalized call（含被擋與未知工具）都收到結束事件，觀察者寫起來很簡單。(3) 套件 identity 與 scope 規則（project 取代 user、`autoload: false` 只當 delta、過濾只能收窄），可作為應用層 plugin 市集的參考。與 DeepSeek Harness 的 Cordis 相比（[deepseek-harness-cordis.md](deepseek-harness-cordis.md)），Pi 沒有可逆的 effect 註冊，reload 粒度是整個 runtime；本框架同樣選擇重建，而不是細粒度撤回。
