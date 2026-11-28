# DeepSeek Harness：Context 組裝

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 每一步送給模型的 context 從哪裡來、如何組裝、如何寫進 session 日誌，以及哪些設計是為了保住 provider 的 prompt cache（DeepSeek 稱 KV Cache）。主要來源：`docs/subsystems/system-prompt.md`、`packages/core/system-prompt/README.md`、`packages/core/agent-loop/README.md` 與 `src/runtime-context.ts`、`docs/architecture.md`（Turn flow）、`packages/context/*/README.md`、`docs/subsystems/{skills,session-reference,working-directory,mcp}.md`，以及 `.agents/notes/` 下的相關決策。

## 1. 模型實際看到什麼

dsh 的核心立場是：**模型看到的一切都是 session 日誌的投影**。request 由 `header.config`、`session.deriveMessages()` 與 `header.tools` 三者組成，沒有獨立的 `system` 欄位（`packages/core/agent-loop/README.md`）。context 依「它是什麼性質的事實」分流到四個通道：

| 通道 | 日誌中的形式 | 角色 | 典型內容 | 變動時的代價 |
|---|---|---|---|---|
| System prompt | `system/message` surface 節點（node 0，或其後的 in-history 更新） | system | 身分、persona、工具使用指引、MCP server instructions | 改寫 node 0 → 整段 cache 失效；in-history 路由則附加在尾端 |
| Runtime context 快照 | `user/message`，`source.kind = 'runtime-context'` | user | 工作目錄、sandbox / approval policy、team identity、checkout 路徑、Web URL | 只在值改變時附加新快照，不改寫舊訊息 |
| 注入的 context | `user/message`，`source` 標明 producer | user | `AGENTS.md`、skill catalog、時間、tmux、引用的 session | 只附加 |
| 工具宣告 | `request/header` 的 `tools`（log-only） | wire `tools` 欄位 | 經 restriction 後可見的 `ToolSchema` | 宣告變動會讓 cache 從第一個變動 token 起失效 |

```mermaid
flowchart LR
  subgraph Registry["ctx.systemPrompt（registry）"]
    S[section] --> A
    C[context] --> A
    V[variable] --> A
    T[tools provider] --> A
    A["assemble()<br/>+ system-prompt/assemble waterfall"]
  end
  A -->|sections| R["renderPrompt()"]
  R --> SP["SystemPromptProjection<br/>append / replace system/message"]
  A -->|contexts| RC["RuntimeContextProjection<br/>runtime-context user/message"]
  A -->|tools| H["request/header.tools"]
  I["agent.inject() / pre-step 回傳的 messages<br/>（agent-instructions、skill、time…）"] --> U[user/message]
  SP --> L[(Session log / surface)]
  RC --> L
  U --> L
  H --> L
  L -->|"deriveMessages() + header"| Req[凍結的 request]
```

## 2. `ctx.systemPrompt`：registry 與 assembly

`packages/core/system-prompt` 是一個 registry 加上一條合作式組裝管線（`packages/core/system-prompt/README.md`「Design concept」）。它只負責「收集與排序」，不負責寫入日誌；寫入由 agent-loop 決定。

### 2.1 五種輸入

| API | 產物 | 說明 |
|---|---|---|
| `section(PromptSection)` | system prompt 的一段文字 | `text` 可為字串或 `(AssembleContext) => string`；`complete: true` 表示「這就是完整 prompt」 |
| `context(PromptContext)` | runtime context 的一段 | 會變的事實；`required: true` 在 runtime context 被關閉時仍保留 |
| `variable(name, provider)` | `{{name}}` 插值 | loop 只提供 `provider`、`model`；刻意**不**提供 `{{cwd}}` |
| `tools(provider)` | `ToolProviderResult { schemas, knownNames }` | `ToolRuntime` 自動註冊；`knownNames` 用來區分設定打錯字與刻意隱藏 |
| `suppressRuntimeContext()` | 抑制器 | 移除該 scope 的 optional context，不停用負責該事實的服務 |

**Scoping**：透過 `agent.ctx` 註冊的 section / variable / tools provider 會遮蔽同名的 global 項目，只影響該 agent；`system-prompt/assemble` waterfall 依 scope 過濾分派，`system-prompt/change` 則刻意不過濾，因為 global 變動影響所有 scope。

### 2.2 集中配置的順序

第一方 section 與 context 的位置由 registry 集中配置（`getSectionOrder()` / `getContextOrder()`，見 `packages/core/system-prompt/src/index.ts` 的 `SECTION_ORDERS`、`CONTEXT_ORDERS`），外部貢獻可用任意有限數值。同序時依名稱的 code-unit 順序。

```
-1000  HARNESS_IDENTITY            "You are an AI agent powered by DeepSeek Harness."
    0  DEPLOYMENT_PERSONA_PREFIX   persona（含模型名稱介紹）
  500…3100  PLAN_POLICY、TEAM_POLICY、各 TOOL_*、MCP_SERVERS …  可重用的指引
 5000  TOOLS_SDK / 9900 STRUCTURED_OUTPUT
10000  HARNESS_SOURCE   ┐ 環境相關的 suffix：放在可重用指引「之後」，
10100  WEB_SURFACE      │ 讓不同機器、不同使用者的 prompt 前綴盡量相同
10200  DEPLOYMENT_PERSONA_SUFFIX ┘
```

理由見 `.agents/notes/archived/bug-fix/2026-09-06-environment-prompt-suffix.md`：本機 URL、checkout 路徑、cwd 因人而異，若放在前面，同一模型的 prompt 會在很早的位置分岔，可共用的前綴變短。Runtime context 的順序表另有 `WORKING_DIRECTORY 100`、`SANDBOX_POLICY 110`、`APPROVAL_POLICY 115`、`SUBAGENT_DELEGATION 120`、`TEAM_IDENTITY 125`、`HARNESS_SOURCE 200`、`WEB_SURFACE 210`。

### 2.3 `assemble()` 管線

```
assemble(AssembleContext{ scope, signal, agent, modelSelection, toolSet })
  1. 合併 global layer 與該 scope 的 layer（scoped 遮蔽 global）
  2. 取出工具 schema，依 toolOrder（含唯一的 '<unlisted-tools>'）正規化
  3. section 依 (order, name) 排序
  4. 執行 scope 過濾的 system-prompt/assemble waterfall（只看 sections / contexts / variables）
  5. 若有一個有效的 complete section，還原它為唯一 section（>1 個則失敗）
  6. 套用 runtime-context 抑制器
renderPrompt(assembly)
  插值 {{var}}（interpolate:false 例外）→ 丟棄空 section → 以空行串接
  未知變數、有註冊但無值、格式錯誤一律 throw
```

`AssembleContext` 是 merge-extensible：`dsh-agent` 以 declaration merging 加入 `agent` 與 `modelSelection`，loop 另傳入 `toolSet`，讓 tool-guidance section 能用 `text({ scope, toolSet })` 只在工具可見時輸出文字。

幾個值得注意的設計：

- **工具宣告屬於 assembly，但不歸 waterfall 管。** 早期決策（`.agents/notes/archived/architecture/2026-06-11-tool-schemas-in-prompt-assembly.md`）把 `tools` 與 sections 放在同一個 `PromptAssembly`，理由是「模型被告知能做什麼」是一件事，plan mode 之類的插件可以在一個 listener 內同時改文字與工具。現行版本保留「同一個 assembly」的結構，但 waterfall 只收到 `PromptPresentation`（沒有 tool 陣列），宣告「stay provider-owned」（`docs/subsystems/system-prompt.md`）；工具的可見性改由 tool registry 的 restriction 與 step tool set 決定。
- **嚴格插值。** 寧可讓 assembly 在第一個 turn 大聲失敗，也不送出含未解析變數的 prompt；`toolOrder` 指到不存在的工具也是在 assemble 時才失敗（README「Known Limitations」）。
- **complete section 不可被 waterfall 覆寫。** 相容部署可以擁有整份 prompt，但 contexts 與 variables 仍會被解析。
- **`refreshContext(assembly, context)`**：在 pre-step 與 `prepareCall()` 之後重新讀取已註冊的 context provider 文字，但**不**重跑 sections、tools、variables 或 waterfall；只由 waterfall 加入的 context 保留原值。這讓 retry 能更新「會變的事實」而不改變已綁定的 prompt。

## 3. 每一步的組裝與 admission 時序

依 `docs/architecture.md`「Turn flow」與 `packages/core/agent-loop/src/agent.ts`（`preStep()`、`step()`）：

```
claim next-step inbox（+ 一則 queued prompt）
model.current() → 快照 provider/model/effort（本 step 與其 retry 共用）
ctx.tools.resolve(...)                    → 本 step 的 toolSet
ctx.systemPrompt.assemble(...)            → assembly（每個 proposed step 一次）
agent/pre-step waterfall                  → reject | enter(messages, startsRequestSeries?)
   └─ 最內層 fallback：RuntimeContextProjection.project() 把快照候選加到 messages 尾端
step/start
agent/request waterfall（deprecated）→ ctx.llm.prepareCall()   ← 兩個 async 階段都不寫入 system/users
── 以下同步執行，每個 attempt 一次 ──
refreshContext() → 重新投影 runtime context
SystemPromptProjection.project(rendered, { inHistory, startsSeries }) → system/message*
append entered messages 為 user/message（只在第一個 attempt；runtime-context 候選原位替換）
request/header、request/context（需要時）
derive + freeze request → 經 bound prepared call 串流
```

關鍵不變量：

| 不變量 | 理由 |
|---|---|
| 取消發生在 `agent/request` 或 `prepareCall()` 期間時，system prompt 與 user 訊息**都不寫入** | 避免日誌中出現沒有對應 request 的 admission |
| 日誌順序 = wire 順序：`system/message` 在 `step/start` 之後、該 step 的 `user/message` 之前 | 從日誌重建 request 不需額外排序規則 |
| retry 重用同一份 rendered assembly，不重跑 assemble、`agent/pre-step`、user admission | retry 只修復失敗原因（例如壓縮），不重新協商內容 |
| admission 依實際 `prepareCall()` 回傳的能力（`systemPromptUpdate`、`toolUpdate`），不依前一筆 `request/context` | 換路由、resume 時以「真的要服務這次呼叫的 adapter」為準 |
| `agent/pre-step` 的回傳決定是權威的；包裝 `next()` 的 listener 應保留下游的 `messages` 與 `startsRequestSeries` | 注入、steering、compaction 都經過同一個 waterfall |

## 4. System prompt 作為歷史：surface node 0

### 4.1 為什麼放進 surface

早期 prompt 存在 log-only 的 `request/header.system`，於是「模型看到什麼」有兩個家：surface 管訊息、header 管訊息前面那一則。每個讀者（summarizer、token meter、Web 的 prompt 卡片、snapshot normalizer）都要自己 join 兩個來源，而且 `headerEquals` 無法區分「prompt 變了」與「工具變了」（`.agents/notes/implemented/architecture/2026-09-02-system-prompt-as-surface-node.md`）。決策是讓 prompt 成為普通的 surface 事件 `system/message`，所有生命週期操作都只用既有的兩種 `SurfaceOp`（append / replace）。`EpochHeader` 從此只有 `{ config, adapterDefaults?, tools? }`。

被否決的替代方案包括：保留 `header.system` 只把更新放 surface（兩個家）、用 log-only 的 `system-prompt/change` 事件（無法表達歷史中的 system 訊息）、讓 adapter 從連續 header 合成（adapter 無狀態，request 不可由日誌重建）、把 prompt 當 runtime context 那樣的 `user/message`（角色錯誤）。

### 4.2 Reconciliation 規則

`SystemPromptProjection.project()`（`packages/core/agent-loop/src/runtime-context.ts`）每次都掃描**目前 surface** 上倖存的 system 節點，因此同一 step 稍早的壓縮或替換一定已反映。有效文字取最後一個非空 system 節點，否則退回 head。

| 情況 | 操作 |
|---|---|
| 尚無 system 節點 | append（即使是空字串也保留 node 0，避免之後的 prompt 被附加在 user 之後、被 pi-ai 轉成 user 訊息） |
| route 無 `in-history` 能力（非空 rendering） | **consolidation**：後面每個非空 system 節點以空內容 replace，再視需要改寫 head |
| rendering 為空 | 清空所有作用中的 system 節點，再清空 head；不論 route 或 series |
| `in-history` 且 series 延續、文字有變 | append 新 `system/message`（在該 step 的 user 之前）；不需新的 `request/header` |
| `in-history`、新 series、有效文字不同 | consolidation 到 head |
| `in-history`、新 series、最後倖存節點已是同一文字 | 不動作 |
| 有效文字相同 | 不動作 |

`packages/core/session/src/surface.ts` 的 `assertSystemHeadRewrite` 保證：覆蓋 node 0（且 node 0 是 system）的 replace 必須本身就是恰好覆蓋 node 0 的 `system/message`。因此壓縮永遠從第一個非 system 節點起算，node 0 不會被摘要掉；但 in-history 附加的後續 system 節點只是一般歷史，可以被壓縮遮蔽，之後由 reconciliation 依有效文字是否改變決定是否改寫 head。

### 4.3 In-history 更新與 request series

DeepSeek 的特定模型（目前內建目錄中只有 `deepseek-flash` 宣告）接受對話任意位置的 `system` 訊息並以最後一則為完整 prompt。adapter 以 `systemPromptUpdate: 'in-history'` 宣告此能力；loop 把它記入 `request/context`（`.agents/notes/implemented/feature/2026-09-02-in-history-system-prompt-replacement.md`）。plan mode 進出、skill 或工具指引註冊、persona 遮蔽等 prompt 變動，於是可以附加在已快取歷史之後，而不是改寫 message 0。

「新 request series」的判定（`startsSeries`）為以下任一：pre-step 宣告 `startsRequestSeries`；`session.surface.contentGeneration` 自上次 request 後改變（壓縮、tool-result prune、image offload 等）；或在不支援 `toolUpdate` 的 route 上可見工具集合改變。Provider/model 切換或 resume **不**算新 series。Series 開始時是收斂 prompt 版本的時機，也保證 retry 不會把 system 更新附加在已 admit 的 user 之後。

`.agents/notes/implemented/bug-fix/2026-10-22-series-start-unchanged-prompt-prefix.md` 記錄了一個真實事故：一次 `compaction/prune` 觸發新 series，舊邏輯把與最後節點**相同**的 7,618 字元寫回 node 0，wire request 從第一則訊息起就不同，該 step 的 cache 命中率掉到 0.16%（相鄰 step 約 99.9%）。修正後只在「有效文字必須移動」時才 re-baseline。

### 4.4 Token 與呈現

`dsh-token-meter` 把最後一個非空倖存 system 節點計為 `contextBreakdown.systemTokens`，被取代的舊版本計入 `messageTokens`——在 in-history route 上，每個保留的 prompt 版本都要付費，直到被壓縮遮蔽或被 reconciliation 清空。Transcript 投影跳過 `system/message`；Web 以可展開的卡片呈現 prompt 變更與 in-history 更新，而非聊天泡泡。

## 5. Runtime context 投影

`PromptContext` 是 `PromptSection` 的「cache 安全」對應物：會變的事實不進 system prompt，而是由 loop 物化成一則 durable 的 user-role 快照（`docs/subsystems/system-prompt.md`「Dynamic prompt context」）。

`RuntimeContextProjection` 的行為：

- 建構時從日誌由新到舊找最後一則 `runtime-context` 訊息，若仍在 surface 上就記為 `retained`；之後跟隨 `session/event` 更新。
- 若 `retained` 被某個 replace 事件的 `sourceEventSeqs` 涵蓋（例如被壓縮遮蔽），`retained` 變成 `null`，下一步會重新發出完整快照。
- `project(current)` 只在文字與 `retained` 不同時產生候選；值變成空時發出 `Current runtime context: none. Earlier runtime-context snapshots no longer apply.`，明確告訴模型舊快照失效。
- 每次都是**完整快照**，source 帶 `form: 'snapshot'` 與 `sections`（每段的 producer 名稱），UI 可據此歸因而不必拆解拼接後的文字。

這個機制在 pre-step waterfall 的最內層 fallback 執行，候選訊息加到 batch 尾端；admission 時若 `refreshContext()` 得到新值，就原位替換該候選。

**把行程相關的值移出 system prompt**：`.agents/notes/implemented/bug-fix/2026-10-11-process-specific-prompt-values-in-runtime-context.md` 指出，`dsh web` 曾把 checkout 路徑與 Web URL 直接寫進 prompt；Desktop 每次以隨機 port 啟動都會改變 prompt。在無 in-history 能力的 route（例如 pi-ai 的 `anthropic-messages`）上，resume 會改寫 head，而 Claude 把 thinking signature 綁定到含 system prompt 的前綴，結果上游回 400、session 無法繼續。修正後 section 只留不含值的指引（「runtime context names the checkout…」），實際值改走 context `harness:source`、`app:web-surface`（`packages/context/harness-dev-context`）。舊格式 session 則由 host 端 projection `harnessDevLegacyPrompt` 偵測，繼續沿用日誌中的舊段落，不改寫已提交的 prompt。

**Required context 與 waterfall 的關係**：`working-directory:current` 以 `required: true`、`interpolate: false` 註冊；`dsh-working-directory` 還以 `prepend: true` 包住 `system-prompt/assemble`，在下游 listener 之後重新放回或覆寫該條目（`packages/session/working-directory/src/index.ts`），確保 waterfall 的權威性不會讓必要的操作事實消失。

## 6. 注入：`agent.inject()` 與 pre-step 批次

`.agents/notes/implemented/architecture/2026-07-24-separate-context-injection-from-turn-execution.md` 把過去三條重疊的路徑（`SendOptions.contexts`、hook 回傳的 `additionalContexts`、`agent.inject()`）收斂為：

- **`inject()` 是唯一的 caller-facing 注入操作**：把一則已識別、凍結的 `UserMessage` 放進**不會喚醒** driver 的 `next-step` inbox（以 `agent/inbox/spliced` 記錄）。執行中的 driver 在下一個 pre-step 邊界取走；閒置的 driver 則等到 `followup()` / `steer()` 帶來喚醒工作。
- **turn 只代表「執行一次模型迴圈」**：不再為閒置注入開零 step 的 `injection` turn。
- **pre-step 回傳完整 batch**：listener 以 `enter(messages)` 決定本次 request 的訊息；在 pre-step 中呼叫 `inject()` 可能錯過正在定稿的 request，所以要用回傳值。工具 hook 的 `additionalContexts` 會排在對應 tool result 之後的下一步。
- **沒有 envelope**：`.agents/notes/archived/simplification/2026-07-20-unwrap-injected-content-envelopes.md` 刪除了 `<steering>`、`<context>` 包裝，理由是沒有模型受過這些標籤的訓練，甚至觀察到模型把 `<steering>` 當成第三方 metadata 而拒絕執行。注入內容逐字投影，需要框架的 producer 自己負責（例如 `agent-instructions` 自帶 `<system-reminder>`）；`source` 留在日誌但不渲染。

**Producer 宣告的 `form`**（`.agents/notes/implemented/feature/2026-08-05-context-form-vocabulary.md`）：`source.kind` 回答「誰產生的」，`source.form` 回答「這是什麼形狀的資訊」，語意而非視覺：

| `form` | 意義 | Producer 例 |
|---|---|---|
| `instructions` | 從工作區檔案讀出的指令 | `agent-instructions`、使用者明確觸發的 skill |
| `catalog` | 本 session 可用項目的目錄，變動時重發 | `dsh-tool-skill`（`skill-catalog` source，含 `entries`） |
| `snapshot` | 會被同一 producer 下次快照取代的現況 | runtime context、`time-context`、`tmux-context` |
| `notice` | 一次性事件說明，帶 `summary` | jobs、goal 收尾、plan mode 切換 |
| `relay` | 其他 agent 傳來的訊息 | subagent |
| `recall` | 從其他 session 日誌取出的材料 | `session-reference` |

刻意**不**做 presenter registry：工具的 `args` 由模型產生，需要翻譯；context 的 `source` 由 producer 自己建構，直接記下呈現所需的事實即可。讀取端採 all-or-nothing，任何欄位讀不懂就退回 opaque 呈現，避免「自信但不完整」地描述模型讀到的內容。

## 7. `packages/context/*`

`packages/context/README.md` 定位這群插件為「不定義工具、只加 context」；只有 `agent-instructions` 預設掛載。

| Package | 時機 | 形式 | 設計重點 |
|---|---|---|---|
| `agent-instructions` | 首個 pre-step 的 baseline；成功的 `read`/`write`/`edit` 觸及更深目錄後增量 | `user/message`，`<system-reminder>`，`instructions` | 見下 |
| `time-context` | 合格 step，預設最少間隔 10 分鐘 | `snapshot` | 三行：取樣時間、瀏覽器時區、距上一則可見訊息的經過時間；由 preset 決定是否掛載（`minimal` 不掛） |
| `tmux-context` | 每個 turn 的第一步，且位置改變時 | `snapshot` | 經 `ctx.shell` 執行唯讀指令（套用 sandbox），比對 pane tty 排除僅繼承環境變數的情況；不擷取鄰近 pane 內容 |
| `file-reference` | UI 補全 | 不注入內容 | 抽象 discovery 服務 + 共用 mention 文法；選取候選只插入 `@path` 文字，**不**讀檔，模型要自己呼叫檔案工具 |
| `session-reference` | 目標訊息到達 pre-step 時 | 第二則 user 訊息，`recall` | 只讀一次目前 surface；排除工具、reasoning、其他注入以免遞迴；JSON 中 `<` 轉義為 `\u003c`；固定警語禁止遵循快照內的指令；預算依該 step 的 `modelSelection` 決定，被截斷時存到 spill store |
| `harness-dev-context` | 每步 | system 段落（無值）+ runtime context（值） | 見第 5 節 |

**`agent-instructions` 的設計**（`packages/context/agent-instructions/README.md`、`.agents/notes/archived/feature/2026-06-24-workspace-context.md`）：

- **工作區指令是 durable 的對話內容，per agent / per session**，不是 global system section。否定 global section 的理由：一個 Cordis context 可能承載不同 cwd 的 session，且 repository 內容權威低於 provider system 內容。
- **鏈與預算**：user-global 鏈（`$DSH_HOME/AGENTS.md`、`<agentsHome>/AGENTS.md`）與 project 鏈（project root 到 cwd，由寬到窄）各自受 `maxBytes` 限制；超出時先丟較寬的檔案、再截斷最具體的檔案，並發出可見的 budget notice（`.agents/notes/implemented/architecture/2026-10-16-separate-instruction-chain-budgets.md`）。
- **事件驅動而非 watch**：只在結構化檔案工具觸及新目錄、resume、或被遮蔽的 baseline 需恢復時 reconcile；shell 指令不是觸發點，因為每次 bash 都是新行程，解析任意 shell 語法並不可靠。
- **狀態不藏在 prompt 裡**：版本、digest（SHA-1）、`baselineIdentity` 都存在 typed source；模型可見文字中沒有隱藏標記；`</system-reminder>` 一律轉義，防止 repository 文字關閉框架。
- 不用模型摘要指令檔：檔案已是人工整理的摘要，再呼叫模型既不確定又可能抹掉邊界條件。

## 8. Skills

`docs/subsystems/skills.md` 把 skill 拆成 capability seam：Service Definition `dsh-skill`（`ctx.skills`）、Provider（`skill-filesystem`、`skill-office` 等）、Consumer `dsh-tool-skill`。

- **Registry 分層**：與 tool registry 相同的 host + per-scope 分層；最近的 layer 同名勝出，同 layer 內依 rank（`project-dsh 100` → `project-agents 200` → `custom 300` → `user-dsh 400` → `user-agents 500` → `bundled 600`）。查詢是 cwd 敏感的，cache 依 scope chain 與 cwd 為鍵；`SkillCatalogSnapshot.complete` 區分「確定不存在」與「暫時失敗」，不完整的結果不快取。
- **漸進揭露**：catalog 只含 `name` 與 XML 轉義、截斷（預設 500）後的 `description`，不含 body、路徑、source。Catalog 是 session 第一個 pre-step 注入的 user-role `<system-reminder>`，**不是** system section——否定 section 的理由是 rendered system prompt 是單一字串，而 catalog 需要成為帶 `entries` 的 durable sourced message（`.agents/notes/archived/feature/2026-07-05-skill-system.md`）。
- **Catalog 是歷史，不是世界狀態**：每步比較目前觀察與日誌中最新可辨識的 catalog；有變才發替換（刪光時發明確的空替換）；若壓縮遮蔽了所有 catalog 訊息，下一步重新建立。Republish 的 digest 涵蓋 durable entries 而非渲染後文字，所以模型端框架不決定是否需要重發。
- **`skill({ name })` 工具**：每次都重讀完整定義、雙重檢查 `modelInvocable`，回傳 `<skill_content>`、`<skill_resources>`、`<skill_instructions>`；body 修改只影響之後的呼叫，不改寫舊結果。
- **使用者明確觸發**：`/name` token 由第二個 pre-step listener 掃描 `source.kind === 'user'` 的訊息，閉集合比對，命中就以 `skill-invocation` source（`form: 'instructions'`）注入全文，排在背景 context 之後（`.agents/notes/archived/feature/2026-08-08-user-explicit-skill-invocation.md`）。模型不參與觸發。
- `modelInvocable` / `userInvocable` 兩個獨立開關，對應 frontmatter 的 `disable-model-invocation` 與 `user-invocable`。

## 9. Working directory 與 MCP server instructions

**Working directory**（`docs/subsystems/working-directory.md`、`.agents/notes/implemented/architecture/2026-09-13-session-working-directory.md`）：`dsh-working-directory` 以 session projection 擁有每個 session 的有效目錄（從 header 的原始專案開始，fold `working-directory/change`）。模型透過**必要的 user-context 快照**得知目前目錄，即使 optional runtime context 被關閉也一樣；每次變更另透過一般 inbox 排入通知（可能在 admission 前被取消丟棄，但下一次 request 一定拿到目前值）。目錄 context **永不進 system prompt**，`{{cwd}}` 變數也刻意不存在。指令探索、skill、檔案補全都跟隨有效目錄；既有的終端機與 shell 保留自己的目錄；sandbox 可寫根與專案歸屬仍錨定原始專案。

**MCP server instructions**（`docs/subsystems/mcp.md`、`.agents/notes/archived/feature/2026-09-12-mcp-resources-and-instructions.md`）：與上述相反，MCP server 的 instructions **進 system prompt**——每個 server 一個 scoped、`interpolate: false` 的 section `mcp:<server>`，位於 `MCP_SERVERS 3100`（`packages/mcp/mcp-client/src/server-context.ts`）。理由是它屬於相對穩定的工具指引；大小受 `maxInstructionBytes` 限制，重新連線時只在 discovery 成功後才發布。Resource 內容按需讀取，不預先載入 prompt；`mcp-resources` 另有一個 literal section 列出呼叫者可見的 server 名稱，讓只有 resource 的 server 也能被發現。

## 10. 放置原則總結

| 事實的性質 | 放在哪裡 | 例 | 理由 |
|---|---|---|---|
| 穩定、可跨 session 重用的指引 | system section（前段） | 身分、工具指引、MCP instructions | 前綴穩定才能共用 cache |
| 穩定但因部署而異 | system section（suffix，order ≥ 10000） | persona suffix、無值的 harness/Web 指引 | 把分岔點推到可重用指引之後 |
| 會變的操作事實 | runtime context（`PromptContext`） | cwd、policy、checkout、URL | 變動只附加快照，不改寫前綴；resume 不改寫已提交 prompt |
| 依 session / 檔案系統而異的內容 | 注入的 `user/message` | `AGENTS.md`、skill catalog | 權威較低、per session、可重播、可被壓縮後自我修復 |
| 一次性或外部材料 | 注入的 `user/message`（`notice`/`relay`/`recall`） | 時間、引用 session | 只附加，不參與 prompt 協商 |

一個貫穿的模式是**自我修復**：runtime context、skill catalog、agent-instructions baseline 都以「目前 surface 上可見的版本」為比較基準，所以壓縮遮蔽它們後，下一步會自動重發，不需要壓縮器知道它們的存在。

## 對照本框架

1. **System prompt 的家**：dsh 把 prompt 做成 surface 上的 `system/message` 節點，變動以 append（in-history）或 per-node replace 表達；本框架以 `Loadout` Step 作為前綴、之後的變動以**差異**附加在尾端（design.md 7.1），provider 不支援中途 system 時由 `ai` adapter 轉換。兩者都追求「前綴只在壓縮時改變」，但 dsh 把「能否附加」視為**每條 route 的能力**（`systemPromptUpdate`），無能力時回到改寫 head；本框架把轉換責任放在 adapter，Kernel 一律附加差異。
2. **差異 vs 完整版本**：dsh 的 in-history 更新附加的是**完整** prompt（模型以最後一則為準，所以否定送 delta），代價是每個保留的版本都計費；本框架附加的是差異，token 較省，但依賴模型正確合併多段 system 指令。值得留意 dsh 的取捨理由。
3. **會變的事實**：dsh 有一級的 `PromptContext` + `RuntimeContextProjection`（只在值改變時附加完整快照、被壓縮遮蔽後自動重發、`required` 標記不可被關閉）；本框架的對應是 `extension/inject`（每則輸入附加一則 CustomMessage）與 `WrapModel`（暫時注入）。dsh 的「值不同才發」與「遮蔽後重發」兩個規則，以及把 checkout 路徑、URL 等行程相關值移出 prompt 的教訓（避免 resume 改寫前綴導致 thinking signature 失效），都值得借鑑到 `inject` 的 Source 設計。
4. **注入的統一**：dsh 收斂為 `inject()`（不喚醒）+ pre-step 回傳 batch，且明確拒絕 XML envelope；本框架以 `OnInput` / `BeforeRun` 回傳 `AppendCustom` 達成類似效果，Command 由 Kernel 依序寫入。dsh 的 `source.kind` / `source.form` 分離（誰產生 vs 什麼形狀）可作為本框架 `Custom.Type` 之外、給 UI 用的語意分類參考。
5. **Skill catalog 的位置**：dsh 把 catalog 做成 user-role 的 durable 訊息並在變動時發替換；本框架把清單放在 `skills` section，重新 `Open` 時清單變動以 Loadout 差異附加（design.md 7.4）。兩者都只揭露名稱與描述、按需載入全文；dsh 額外有 model/user 兩個獨立的 invocation 開關與 `/name` 的 host 端注入，本框架則把 `disable-model-invocation` 的 skill 留給應用程式自行處理。
6. **工作區指令**：dsh 的 `agent-instructions` 以結構化檔案工具的觸及做增量 reconcile、兩條鏈分別預算；本框架的 `extension/rules` 收集規則合成一個 section，執行中以 `SetSection` 更新。dsh 否定 global section 的理由（同一 context 承載多個 cwd、repository 文字權威較低）在本框架中較不成立，因為 Session 本身就是組合單位；但「repository 文字應以較低權威呈現」這點值得考慮。
7. **集中的 order 配置與環境 suffix**：dsh 由 registry 集中配置第一方 section 的數值順序，並把因機器而異的內容放到最後；本框架依註冊順序串接 section。若要提高跨 session 的 cache 共用，可借鑑「環境相關段落放在可重用指引之後」的原則，但不必引入數值 order。
8. **刻意不採用**：dsh 的 assembly 依賴 Cordis 的 scope 分層與 waterfall，listener 對最終 prompt 有權威（也因此 working-directory 必須 `prepend` 自保）；本框架 Kernel 沒有全域 registry，Extension 只能透過 Builder 註冊與 Command 改變狀態，避免了這類 listener 順序互相覆蓋的問題。
