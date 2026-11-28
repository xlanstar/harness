# DeepSeek Harness：多 Agent 與長時工作

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 如何讓工作「超出一個 turn、超出一個 agent」：委派子 agent（subagent seam）、Agent Teams、腳本化編排（workflow）、同一 session 的長時目標（goal）、背景工作（jobs）、提醒（schedule）、外部觸發（webhook），以及封存 session 時如何停掉這些東西（workspace archive admission）。主要來源：`docs/subsystems/{subagent,agent-team,workflow,goal,jobs,schedule,webhook,workspace}.md`、`packages/subagent/*/README.md`、`packages/experimental/{agent-team,tool-agent-team,agent-team-profile,webhook,tool-ralph}/README.md`、`packages/{goal,jobs,workflow,schedule}/*/README.md`，以及 `.agents/notes/implemented/` 下的設計紀錄。

## 1. 全景：哪些機制、各自落在哪裡

這些機制全部是 Cordis plugin，**沒有一個進入 `agent-loop`**。它們共用三個底層事實：Session log 是唯一的耐久權威、Agent inbox 是唯一的 turn 佇列、process-local 的 live 狀態與耐久狀態刻意分開。

| 機制 | 服務 / 主要 package | 執行單位 | 是否同一 session | 結果回到哪裡 | 跨重啟 |
|---|---|---|---|---|---|
| Subagent（spawn / fork） | `ctx.subagents`，`packages/subagent/subagent` | 子 Session + 子 Agent | 否，子 Session | 父 session 的 settlement notice，或 caller 的 Promise | 子 Session 可冷恢復；inbox 不耐久 |
| 外部 subagent（ACP / Codex / Claude Code / DSH SDK） | 同上，`start()` provider | 另一個 process 的一次執行 | 否 | 同上 | 否，一次性 |
| Agent Teams | `ctx.agentTeams`，`packages/experimental/agent-team` | Lead + 具名 continuable 子 agent | Lead log 存 roster 與 task | 對方 inbox | roster / task 在 Lead log |
| Workflow | `ctx.workflowEngine`，`packages/workflow/*` | 腳本 + 多個 caller-delivery 子 agent | 否 | 工具結果（或 job） | 否，不 journal |
| Ralph | `packages/experimental/tool-ralph` | 固定腳本，每輪一個 fresh 子 agent | 否 | 工具結果 | 否 |
| Goal | `ctx.goals`，`packages/goal/*` | 同一 Agent 的多個 goal round | 是 | 同一對話 | 狀態耐久；續跑授權不耐久 |
| Jobs | `ctx.jobs`，`packages/jobs/*` | 背景 process / workflow run | 是（owner session） | 完成通知注入或喚醒 owner | 僅 `job/registered`/`job/settled` 紀錄 |
| Schedule | `packages/schedule/*` | Host timer | 原 session | 原 session 的 follow-up | Host storage domain |
| Webhook | `ctx.webhookRuntime`，`packages/experimental/webhook` | 新的 root Session | 新 session | 不回報 | 不記錄投遞 |

```mermaid
flowchart TB
  subgraph Model-facing
    TS[tool-subagent<br/>subagent] --> SA
    TC[tool-subagent-control<br/>send_message / interrupt_agent / list_agents] --> SA
    TW[tool-workflow<br/>workflow] --> WE
    TR[tool-ralph] --> WE
    TAT[tool-agent-team<br/>9 tools] --> AT
    TG[tool-goal] --> GS
    TJ[tool-jobs<br/>job_*] --> JR
    TSch[tool-schedule<br/>schedule_*] --> SCH
  end
  SA[ctx.subagents<br/>SubagentManager] -->|prepareContinuable| P1[spawn / fork]
  SA -->|start| P2[acp / codex / claude-code / dsh-sdk]
  WE[ctx.workflowEngine<br/>workflow-ptc] -->|startActivation delivery=caller| SA
  AT[ctx.agentTeams] -->|reserved continuable child| SA
  GS[ctx.goals] --- GRD[goal-round-driver] -->|Agent.followup| AG[(Agent inbox)]
  JR[ctx.jobs] -->|notice / wake| AG
  SCH[Schedule Host timer] -->|schedule/resolve-agent + followup| AG
  WH[ctx.webhookRuntime] -->|new root Session| WS[ctx.workspaceRegistry]
  WS -.->|session-activity / session-stop| SA
  WS -.-> JR
  WS -.-> SCH
```

## 2. Subagent seam

### 2.1 Named-provider registry 與責任劃分

`ctx.subagents`（`SubagentRuntime`）是**具名 provider 的 registry**，加上一個統一的 `SubagentManager`。只掛 service 不會有任何委派能力；要再掛 provider 與模型面工具（`packages/subagent/subagent/README.md`）。

| 元件 | 責任 | 不負責 |
|---|---|---|
| `SubagentManager`（`src/manager.ts`） | identity 與 capacity 預留、啟動、message admission、cold resume、parent ownership、settlement、child-first disposal | 決定 child 是 fresh 還是 seeded |
| Local provider（spawn、fork） | 只實作 `prepareContinuable()`，回傳 detached 資料 `ContinuableCreateSpec { seed? }` | 建立 Agent、投遞、恢復、拆除 |
| External provider（acp、codex、claude-code、dsh-sdk） | 實作 `start()`，回傳 `SubagentRun`（一次執行的 handle） | 多輪、續談 |
| `tool-subagent` | 模型面 `subagent` 工具；每個實例綁一個 provider + 一個 `toolName` | 生命週期路由 |
| `tool-subagent-control` | `send_message`、`interrupt_agent`、`list_agents` 薄轉接 | 授權、residency |

Registration 是 effect-scoped：移除 provider 只擋新的啟動，不撤銷已交出的 run；連 cold resume 也不需要原 provider 仍存在（descriptor 只保留名字）。兩個執行方法都沒實作的 provider 在註冊時就以 `UNSUPPORTED_CAPABILITY` 拒絕。

### 2.2 Start-time capability 與 runtime capability 的切分

Provider 的能力被刻意拆成三種性質不同的宣告（`docs/subsystems/subagent.md` 的 `SubagentProvider`）：

1. **Start-time options**：`SubagentCapabilities { agentOptions, agentPreset, outputSchema, depthLimit }`。manager 在建立任何資源**之前**逐一檢查請求中的選項，不支援就拒絕，而不是默默忽略。
2. **Runtime 執行形態**：由**方法是否存在**決定。有 `prepareContinuable()` → 本地 continuable activation；否則 `start()` → 外部一次性執行。這決定 child 能不能接續訊息、能不能冷恢復。
3. **描述性屬性**：`inheritsParentContext` 不是被驗證的能力，只讓工具產生誠實的描述（fresh：「它看不到這段對話」；fork：「它看不到目前進行中的 turn」）；`agentRouteDefaults` 是 provider 自帶的 provider/model 基準。

| Provider | 方法 | agentOptions | agentPreset | outputSchema | depthLimit | inheritsParentContext |
|---|---|---|---|---|---|---|
| `spawn` | `prepareContinuable` | ✓ | ✓ | ✓ | ✓ | false |
| `fork` | `prepareContinuable` | ✓ | ✗ | ✓ | ✓ | true |
| `dsh-sdk` | `start` | ✓ | ✗ | ✗ | ✗ | false |
| `acp` / `codex` / `claude-code` | `start` | ✗ | ✗ | ✗ | ✗ | false |

（來源：各 provider 的 `src/index.ts`；dsh-sdk 的註解說明 schema、depth、preset 的擁有權「不跨越這個 process 邊界」。）

### 2.3 統一入口：`startActivation()`

`.agents/notes/implemented/simplification/2026-09-17-unified-subagent-activations.md` 把原本分散的 one-shot、continuable、foreground、Job-backed 路徑收斂成一個入口：

```text
startActivation({ provider, label, childId?, request, signal, delivery })
  → SubagentActivation { childId, messageId?, result: Promise<SubagentResult>, dispose() }
```

```mermaid
sequenceDiagram
  participant C as Caller（tool / workflow / team）
  participant M as SubagentManager
  participant P as Provider
  participant A as Child Agent / Run
  C->>M: startActivation(spec)
  M->>M: 檢查 capabilities、depth、預留 identity 與 capacity slot
  alt local
    M->>P: prepareContinuable({cwd, sessionId, parent, signal})
    P-->>M: { seed? }
    M->>A: ctx.agents.create(seed...)（activation-owner scope）
    M->>A: Agent.followup(initialPrompt)
    A-->>M: MessageId（inbox acceptance = publication）
    M->>M: append subagent/catalog 到父 session
  else external
    M->>P: start(resolvedRequest)
    P-->>M: SubagentRun（handshake 完成才 fulfil）
    M->>M: delivery=parent 時 append subagent/catalog
  end
  M-->>C: activation receipt
  Note over M,A: 之後 caller signal 不再能取消；只能 dispose()
```

關鍵不變量：

- **Fulfillment 就是 publication**：receipt 回來時，child 已被接受，且 handle 能取消「這一個」activation。接受之前任何失敗都完整 rollback（handle、Activation、父的 `ownedChildren`），不寫補償事件。
- **Caller signal 只擁有未發佈的工作**：inbox 接受後，取消要走 `dispose()`，它會等待後代 child-first 拆除。
- **Result 在清理之後才 settle**：`result` 在 handle 清理、capacity 釋放、通知送出後才 resolve；清理失敗由 `dispose()` 回報，不覆蓋已捕捉的執行結果。
- **Child 失敗是資料**：`SubagentRun.result` 對 model/transport 失敗以 `stopReason: 'error'` resolve，只有 seam 表達不了的基礎設施錯誤才 reject。`SubagentStopReasonMap`（`completed`/`aborted`/`error`/`max-tokens`/`refusal`）可 merge 擴充，消費者要有 `default` 分支。
- **`diagnostic` 是安全文字**：provider 撰寫、≤4096 UTF-8 bytes、不含工具輸入、檔案內容、環境變數、憑證或原始協定 payload。

`delivery` 決定結果收件人，不改變 local 生命週期：

| `delivery` | 結果去向 | 用途 |
|---|---|---|
| `parent` | settlement notice 以 user-role 狀態訊息進父 inbox（含 final text、`Structured result: <JSON>`、diagnostic） | 模型面 `subagent` 工具（固定使用） |
| `caller` | 只透過 `result` Promise 回給呼叫端，不打擾父 agent | workflow、程式化消費者 |

設計理由（同一份 note）：「每個結果都送父 agent」會在父 agent 正在等 workflow 工具時多一次喚醒與重複 context；「全部改用 Jobs」會在 activation residency 與 Agent inbox 旁多出第二個工作 registry 與取消權威，因此被否決。

### 2.4 In-process child：fresh 與 history-seeded

| | `spawn`（`subagent-spawn-in-process`） | `fork`（`subagent-fork-in-process`） |
|---|---|---|
| 初始對話 | 空白，task 是唯一 user message | 父 log 的「平衡的已完成 turn 前綴」+ task |
| 繼承 | cwd、lineage、provider、model、effort、maxTokens | 同左 + 對話歷史 |
| Preset | 可選獨立 `agentPreset` | 只能加入父的目前 preset revision |
| 不繼承 | 父的 agent-local 工具限制、審批權限 | 同左 |
| 成本 | 新 context，不重複父 token | 重複已保留歷史，但可吃到 provider 前綴快取 |

Fork 的 seed 由 `completedTurnPrefix()` 計算（`packages/subagent/subagent-fork-in-process/src/index.ts`）：取到最後一個 `turn/end` 為止的事件。理由是委派發生時父的 tool-calling turn 還沒結束，不平衡的 turn 無法當成合法的子 session 重播；第一個 turn 之前 fork 等同 spawn。Seed 在建立時**只擷取一次**，成為子 session 自己的耐久 transcript，之後 cold resume 重播這段前綴，而不是重新 fork 父的新歷史。

Seed 的耐久契約與 Session 層共用（`docs/subsystems/persistence.md`、`docs/subsystems/session.md`）：`CreateSessionOptions.seed` 從 seq 0 連續、lossless JSON、平衡；fork 另外提供 `inheritedEventCount` 並設 `meta.isSeeded`；子 session 在繼承切點擁有一個 `session/end-seed { inherited: true }` marker。投影（例如 `subagentCatalog`、`agentTeam`）用 `inheritedEventCount` 忽略繼承來的事件，所以 fork 出來的子 agent 不會「繼承」父的子 agent 或 Team 紀錄。

**KV cache 是 fork 的核心取捨**（`.agents/notes/implemented/architecture/2026-08-10-fork-children-stay-one-shot.md`）：fork 付出重複 token，換的是同 provider/model 下的前綴重用。因此：

- `send_message` 對所有 Agent **全域註冊**，父子的工具 schema、描述、順序 byte-identical；
- 子 agent 的「回報給父 agent」指引與父 id **附加在初始 user task**，而不是 system prompt，避免在繼承歷史前面插入子 agent 專屬的 bytes；
- 結構化輸出、generated SDK、歷史 descriptor 的覆寫都可能破壞前綴，文件明說快取命中是 best-effort。

Ordinary session fork（使用者在 UI 上 fork 一段對話）與 subagent fork 共用 seed 機制但語意不同：`.agents/notes/implemented/architecture/2026-10-23-independent-session-forks.md` 決定 ordinary fork **不記錄來源 id**（不寫 `parentSession`），以免被誤判為 subagent；subagent 則保留直接建立者。

### 2.5 Continuable child：一個 Session、至多一個 Activation

`.agents/notes/implemented/feature/2026-07-28-continuable-subagent-conversations.md` 是整個 seam 最核心的設計：

```text
persisted Session（耐久：identity、transcript、parentSession、depth、subagent/descriptor）
  -> optional live Activation（process-local 的一個「居留期」）
       -> 一個 AgentHandle
       -> Agent inbox：唯一的 turn FIFO
       -> ownedChildren: Set<SessionId>
```

```mermaid
stateDiagram-v2
  [*] --> running: create / cold resume
  running --> waiting: Agent quiescent 但 inbox 非空或仍有 live child
  waiting --> running: waking delivery
  running --> settled: quiescent、inbox 空、children 全部 disposed
  waiting --> settled
  settled --> [*]: AgentHandle.dispose 完成，移除 Activation
  [*] --> running: 之後的 send_message → 冷恢復新 Activation
```

- **狀態不另存**：三個狀態全部從 Agent quiescence、inbox pending、owned-child set 推導，manager 沒有第二套狀態機，也沒有 `queued` 狀態。
- **一個 inbox**：manager 不維護佇列。投遞路由只看 residency——`running` 時排入同一個 inbox、`waiting` 時喚醒、沒有 Activation 時冷恢復。否決「每個 next-turn 一個 Activation」與「manager 自己一個 FIFO」，因為兩個 FIFO 沒有單一排序權威。
- **Cold resume 不經過 provider**：manager 摺疊 `subagent/descriptor`（log-only、不進模型歷史、跨 compaction 保留），用 `ctx.agents.resume()` 重建；`SubagentProvider.resume?()` 刻意不存在。
- **Child-first 拆除**：父 Activation 的 `ownedChildren` 非空就不能 settle。拆除時取消由上往下傳、handle 釋放由下往上；兄弟分支互不阻擋，失敗彙總後回報。因為 Cordis 的 effect 以註冊反序拆除，表達不了動態 child graph，所以另設私有的 activation-owner scope。
- **Settlement 前 best-effort flush**：最終 settle 會 `await ctx.sessions.flush(child.session)`，然後在 child lock 下重新驗證 session seq、inbox、ownership 都沒變；flush 失敗只記 log，不阻止釋放（否則祖先會永遠卡在 `waiting`）。
- **已知缺口**：inbox 與 ownership graph 都是 process-local。已被 inbox 接受但尚未寫入子 log 的訊息，crash 後會遺失且不自動重放；也沒有 durable 父 mailbox、跨 process lease。

**訊息與中斷的授權**：

| 操作 | 授權 | 排程 |
|---|---|---|
| `sendMessage(sender, targetId, …)` | 精確的 live sender；只能送給直接 continuable child，或（若自己是 resident child）直接 parent | Agent 訊息一律 Steer（最近的 step 邊界） |
| 瀏覽器 `subagent.prompt` | 經由精確的 live 直接 parent | 人類選 Queue 或 Steer，可帶圖片 |
| `interrupt(target, authority)` | `{ kind: 'user', parentSessionId }` 或 `{ kind: 'ancestor', agent }` | 只取消目前 turn（`keepInbox`），保留 pending 工作、後代與 residency |

授權在「最後一段沒有 await 的 inbox admission」再檢查一次，所以 materialization 期間被替換的 Agent 不能授權投遞。`MessageSource`（`agent-message`/`relay`、`subagent-settled`/`notice`）只記錄來源，**不能**當作授權。Settlement notice 與 child 自己寫的 `send_message` 刻意是不同 source kind：前者是 runtime 對 child 結局的陳述，不能歸給 child。若 child 已透過 `send_message` 回報答案，notice 仍附 final text——文件接受這個重複，避免結果投遞依賴模型是否遵守指示。

### 2.6 Out-of-process child

| Provider | 隔離方式 | 設定權威 | 權限 | 共同點 |
|---|---|---|---|---|
| `subagent-acp` | 每次一個新 subprocess，ACP `initialize` + `newSession` 握手後才發佈 | 子 process 自己的設定 | 依設定 policy 自動回應 | 一次性執行；只有 resolved cwd 跨邊界；wire 是序列化與驗證邊界 |
| `subagent-codex` | 每次一個新 app-server、一個 ephemeral thread、一個 turn | 原生 Codex 設定（`HOME`、`CODEX_HOME`） | `permissionMode`；未知 server request fail closed | 同上 |
| `subagent-claude-code` | 每次一個 SDK query、一個 CLI process，不持久 product session | 原生 Claude 設定（刻意不設 `settingSources`） | `permissionMode`；停用 `AskUserQuestion` | 同上 |
| `subagent-dsh-sdk` | 每次一個完整 DSH runtime process（JSON-RPC） | 自己的 profile 與 route | 子 runtime 自己的 | 同上；支援 `agentOptions` |

共同設計：外部 child **沒有本地 Session**，不能續談、不能冷恢復；中間訊息與工具流量不進父 session；它們仍參與同一個 capacity pool 與 ownership graph。Disposal 為冪等：關閉 stdin、等待寬限期、SIGTERM、SIGKILL。Dev Note 列出「continuable ACP children」需要持久化遠端 session id，目前未做。

### 2.7 Admission：depth 與 capacity

| 限制 | 預設 | 粒度 | 行為 |
|---|---|---|---|
| `maxDepth`（Host `subagent` 設定） | `1` | 每個委派工具；`0` 禁止委派 | 工具仍可見，啟動時檢查呼叫者深度；`'provider-managed'` 交給外部 provider |
| `maxActiveSubagents` | `8` | 每棵 activation tree（root 不佔名額） | 達上限以 `ACTIVATION_LIMIT_REACHED` 拒絕，**不排隊** |

不排隊的理由寫在 README：等待後代的父 agent 不能去等自己佔著的名額，否則會死結。值在每次新建或冷恢復前取樣，調低不會趕走已在跑的 child。Capacity 是 process-local，不約束累積 session 數或 token。

### 2.8 Discovery

Discovery 的權威是**父 session 的 `subagent/catalog` 事件**（`.agents/notes/implemented/architecture/2026-09-01-parent-owned-subagent-catalog.md`），而不是掃描全部 session 或讀 child log：

- 建立時就知道 parent、childId、mode、label，所以只在成功時 append 一次；沒有補償事件、也不記執行狀態。
- Mode：`continuable`（local）、`external`（只在 `delivery: 'parent'` 時登錄）、歷史的 `one-shot` 與 `unknown`（descriptor 讀不到時保持可見但不授予續談能力）。
- `subagentCatalog` 投影以 64 筆一塊的 persistent chunked list 存放，append O(1)、materialize O(D)。否決 flat array（每次 O(D) 複製）、node-per-fact list（checkpoint JSON 巢狀 D 層）、SQLite index（第二條寫入路徑與一致性協定）。
- `listChildren()` 一次 live-preferred observation；`listDescendants()` 遞迴、pre-order、每個 catalog 讀一次，讀不到的分支回報 diagnostic 而不中止整體。Ordinary session fork 不在 catalog 中，因此也不會被發現。

模型面另有 **model discovery**：`list_subagent_models`（`tool-subagent` 的 `modelDiscovery: true`，每個 tool scope 只能一個 owner）。可用的 child route 清單在 top-level session 建立時取樣並記錄於 session，由 child 繼承、恢復時保留；之後改設定只影響新 session。

### 2.9 模型面工具

| 工具 | 來源 | 回傳 | 重點 |
|---|---|---|---|
| `subagent`（可改名，例如 `subagent_fork`） | `tool-subagent` | `started subagent <childId>`；canonical `{ kind: 'activation', subagentId }` | 永遠背景；沒有 foreground 開關；可選 `cwd`、`agent_preset`、route 欄位 |
| `send_message` | `tool-subagent-control` | `message delivered to agent <id>` + `messageId` | 只回報 acceptance，不等回覆 |
| `interrupt_agent` | 同上 | `interrupt requested for agent <id>` | 回傳時目標未必已停 |
| `list_agents` | 同上 | `<id> [running/inactive] — <label>` | 省略 one-shot 與 external；沒有 cursor 或上限 |
| `list_subagent_models` | `tool-subagent` | route 清單 | 與 `modelSelection` 獨立開關 |

每個 in-process child 的 runtime-context snapshot 會帶固定的 `subagent:delegation` 聲明：權限範圍在啟動時固定、需要審批的操作自動被拒，遇到就在回覆中說明。

## 3. Agent Teams（experimental）

`.agents/notes/implemented/feature/2026-08-05-agent-teams.md` 的出發點：subagent seam 只有「直接父子」權限，缺少同儕通訊、穩定具名 roster 與共享任務板。作者刻意**不**把同儕 id 加進 subagent 控制工具，因為父子權限與 Team 成員資格是不同 domain。

| 概念 | 設計 |
|---|---|
| Lead | 每個 runtime root 都是隱含的 Lead；`TeamId` = root `SessionId`（不同 brand）；沒有「建立 Team」事件 |
| Teammate | Lead 的 continuable 直接子 agent，保留 Session id；`fresh` 或 `fork` context；名稱 lowercase-kebab、不可變、不可重用；上限 `maxMembers`（預設 16，含失敗者） |
| 權限 | 只有 Lead 能 `spawn_teammate`、`interrupt`；工具 schema 對所有成員一致，角色限制在執行時檢查 |
| 身分 | `team:identity` 以 `required: true` 進 Agent-scoped runtime context，compaction 後由 loop 重新注入，fork 後反映新角色（`2026-10-13-team-identity-runtime-context.md`） |
| 耐久位置 | Lead session log：`team/member` 快照、task 快照（以及歷史 mailbox 紀錄） |

**Provisioning 協定**：先在 Lead log append 並 flush `provisioning` 快照 → 透過 fresh/fork provider 啟動保留 id 的 child → 失敗則 append `failed`；成功則先 flush child 已接受的 inbox item，再 append `active`。Root 恢復時用 child 自己的 Session（直接 parent、continuable descriptor、已記錄的初始 user message）對帳未終結的 provisioning；與正在進行的建立衝突時，drain child 並回報 provisioning conflict，不留孤兒。

**Direct inbox**（`2026-09-26-team-direct-inbox.md`）：最初的 Lead-log outbox 已被取消。新訊息直接 Steer 到目標 inbox，回傳 `MessageId` 或丟錯；沒有重試、去重、跨重啟保留。理由：第二個 outbox 會複製 Agent inbox 的擁有權、確認狀態與排序。代價：舊 log 中未送達的 queued mail 永遠不會送達（但仍可解碼以免重播失敗）。

**Task DAG**：每次 mutation 寫完整快照，`revision` 是 compare-and-set 值；`blockedBy` 必須指向未刪除的 task 且無環；`deleted` 是保留的 tombstone；`writeScopes` 是正規化的路徑前綴，**只產生重疊警告，不是鎖**。否決「task owner / write scope 當鎖」：Bash、formatter、外部寫入都能繞過，crash 的 owner 會永久持鎖，假的互斥比明確警告更危險。同理不自動建立 worktree。

`wait_agent` 等待呼叫之後發生的下一個 roster / task / 狀態變化（10 秒到 1 小時），不重播先前事件，用來取代模型輪詢。Team profile（`agent-team-profile`）停用 `subagent`、`subagent_fork` 與重疊的全域控制工具；workflow 仍可用 fresh `spawn`。共九個工具：`spawn_teammate`、`send_message`、`list_agents`、`wait_agent`、`interrupt_agent`、`team_task_create`、`team_task_get`、`team_task_list`、`team_task_update`。

## 4. Workflow 與 Ralph

`ctx.workflowEngine` 刻意**不是** named registry：如同 bash，一個 context 只有一個 engine，載入第二個會失敗（`docs/subsystems/workflow.md`）。

```mermaid
flowchart LR
  M[模型] -->|"workflow(script, meta, args, run_in_background?)"| T[tool-workflow]
  T -->|start WorkflowStartRequest + parent| E[workflow-ptc engine]
  E -->|新的 Node PTC process，套用呼叫 session 的檔案 sandbox| VM[script VM]
  VM -->|agent / parallel / pipeline / phase / log| H[host bindings]
  H -->|startActivation delivery=caller| SA[ctx.subagents]
  T -->|run_in_background| J[ctx.jobs kind=workflow]
```

- **資料與程式分離**：`meta`、`args` 是純 JSON，engine 在執行前驗證 `meta`，絕不 evaluate script 來取得它。`parent` 必填，所有 child 都歸屬於它（cwd、lineage、depth 走 subagent seam）。
- **失敗紀律**：一般 child 失敗讓 `agent()` resolve `null`，由腳本決定；hook 誤用（錯誤參數、未知選項、cap 觸發、seam 啟動失敗、取消）丟 `WorkflowError { fatal: true }`，`parallel()`/`pipeline()` 會重新丟出，避免拼錯選項被「溶解」成一般 child 失敗。
- **`result` 永不 reject**：`stopReason` 是封閉集合 `completed | cancelled | error`；消費者必須在每條路徑 `dispose()`。
- **Caps 是合作式的**：`maxConcurrentAgents`（0 = CPU 平行度）、`maxTotalAgents`（1000）、`maxItemsPerCall`（4096）；沒有整體 elapsed deadline；VM 不是安全邊界，OS policy 才是。
- **事件只能觀察**：`workflow/*` 事件帶 `WorkflowRunInfo` 快照而非 live run，listener 拿不到 `cancel`/`dispose`，每個 listener 拿到自己的 clone。
- **Durable chat 紀錄**：top-level 呼叫在父 session 寫 `tool-workflow/run-start`、member start/end、`run-end`（disposal 達 quiescence 之後）；第一次 append 失敗後停止記錄，保證 log 為空或合法前綴，且不影響工具結果。
- **限制**：不 journal、不能跨重啟續跑、沒有巢狀 workflow、沒有 token 預算詞彙。

**Ralph**（`packages/experimental/tool-ralph/README.md`）是 workflow 的特化消費者：deployment 擁有的固定腳本，模型只提供資料；每一輪一個 fresh child，只拿到上一輪有界的 report 與共享 workspace。Provider 與輪數上限透過 `WorkflowStartRequest.subagentProvider`、`maxTotalAgents` 傳入，腳本看不到也改不了。完成是 worker 自我宣告，沒有獨立 evaluator。

## 5. Goal：同一 session 的長時目標

階層是 **Goal → Goal Round → Turn → Step**（`.agents/notes/archived/feature/2026-07-19-same-session-goal-round-driver.md`）。Goal 在同一個 session、同一個 Agent 中續跑，與 Ralph（每輪 fresh agent）刻意分屬不同 plugin。

| Package | 責任 |
|---|---|
| `goal`（`ctx.goals`） | 狀態：event-sourced、CAS、strict replay；**不排程** |
| `goal-round-driver` | 何時開下一輪；無設定 |
| `tool-goal` | 模型面讀寫；授權檢查 |
| `command-goal` | 人類 `/goal` 指令，不進模型請求 |

**耐久與 process-local 的切分**：

| | 耐久（`goal/change`） | Process-local |
|---|---|---|
| 內容 | 完整 `GoalSnapshot`（`objective`、`phase`、`blockedReason`、`maxGoalRounds`）或 clear tombstone；`revision` 每次 +1 | `activation`：`armed` / `disarmed` |
| 推進 | `roundsStarted` 只在 goal-sourced `user/message` 真的進入歷史時增加 | `agent/created`、新 cache、flush 失敗、teardown 一律 disarm |
| 意義 | 目標發生了什麼（`active`/`paused`/`blocked`/`complete`） | 這個 process 是否被授權自動開下一輪 |

這個切分的用意：replay 看到 `active` 的 goal **不會**在重啟後自動續跑；必須有新的人類授權（tool 的 `resume` 或 `/goal resume`）才 rearm。`2026-07-31-goal-owned-durable-events.md` 否決「用 round-zero 訊息當耐久紀錄」（把 domain commit 綁到 queue mutation）與「另開資料庫」（第二個 atomicity 邊界）。

**Round driver 的 race fence**：

1. Idle 且無競爭輸入時，先 `await ctx.sessions.flush()`，再重新檢查 revision 與競爭輸入；
2. 預留 `{ goalId, revision, round: roundsStarted + 1 }` 與完整 prompt（`<goal_round>…</goal_round>`），以 `GoalMessageSource` 呼叫 `Agent.followup()`；
3. `agent/pre-step` waterfall 在下游 listener **之前與之後**各驗證一次：只有完全符合預留、goal 仍是同 revision 且 armed 的 prompt 能進入 step；
4. Turn 結束依結果分類：`completed` 續跑；取消 → pause + disarm；`RATE_LIMIT`/`QUOTA` → blocked `usage-limited`；其他 error → `turn-error`；`max-tokens` → blocked；達上限 → blocked `round-limit`。**沒有任何異常會自動重試**。

`tool-goal` 的授權：`create`/`edit`/`pause`/`resume` 需要 runtime-root agent 本 turn 中有 `{ kind: 'user' }` 訊息（由 `Agent.followup()`/`steer()` 在呼叫者未給 source 時指派，因此 scheduler 等非人類 producer 必須帶自己的 source）；`complete`/`blocked` 可在自主 round 中呼叫，但 `blocked` 需連續 3 輪（可設定）同一條件。

## 6. Jobs：背景工作

`ctx.jobs` 是抽象 `JobRegistry`（直接載入會丟錯，避免空 service），`jobs-local` 是 process-local 實作，`tool-jobs` 提供 `job_output`、`job_list`、`job_kill` 與完成通知。`JobKindMap` 可 merge 擴充，目前有 `bash`、`pwsh`、`workflow` 等。

```mermaid
flowchart LR
  P[Producer（bash、workflow…）] -->|start JobSpec| R[JobRegistry]
  R -->|run JobHandle| P
  P -->|append / updateProgress / output sources| Ring[(每個 job 一個 ring)]
  Ring -->|read：有狀態的模型 cursor，不含 log channel| Model
  Ring -->|readAt：無狀態 observer 讀取| UI[job.follow]
  R -->|events settled cause=producer/kill/teardown| TJ[tool-jobs]
  TJ -->|busy：注入下一個 step / idle：wake 一個 turn| Owner[Owner Agent]
  R -->|job/registered、job/settled| Log[(owner session log)]
```

設計重點（`.agents/notes/implemented/architecture/2026-09-03-jobs-seam-consolidation.md`）：

- **Owner 以 session id 圍籬**：id 可預測，授權靠比對 owner，不靠保密。每個 owner 預設最多 10 個 running/stopping job。
- **Preflight 後才啟動**：拒絕時不留 job id 或資源；註冊之後沒有會失敗的步驟。
- **一個 ring、兩種 cursor**：模型的消費性讀取與 observer 的絕對 offset 讀取共用同一份 bytes，互不干擾；retention 有上限，落後的讀者得到 lossy 結果而非錯誤。
- **First-wins settlement**：先記錄唯一終態、釋放 waiter，再送一次 `settled` 事件；事件註明是否釋放了 live `wait`（`awaited`），讓工具不重複通知。
- **通知帳本在 `tool-jobs`**：只有工具知道哪些結果已進入模型（wait 的結果、kill 的確認），registry 只能近似，先前的重複/漏通知 bug 即源於此。
- **Self-exciting chain**：idle owner 會被喚醒開新 turn；新 turn 可能再起 job、再喚醒。`maxConsecutiveWakes` 限制連續喚醒，使用者輸入才重置；`completionDelivery: quiet` 讓 transcript 可決定。
- **耐久紀錄**（`2026-09-30-job-session-lifecycle.md`）：`job/registered`、`job/settled` 在 registry commit 時同步寫入 owner session；`producerReported` 只代表 `done` fulfil，不證明資源已釋放；缺少的 settlement 保持不完整，不捏造結束時間。

Continuable subagent **刻意不用 Jobs**：jobs 有自己的 cancel 與完成通知，會在 Agent inbox 旁形成第二個佇列與取消權威（見 2.3、2.5）。Workflow 的背景模式則是把 run 包成 `kind: 'workflow'` 的 job，結果以 `JobOutcome.result` 在 settlement 後第一次讀取時交付一次。

## 7. Schedule：提醒與投遞

`.agents/notes/implemented/architecture/2026-09-16-host-schedule-storage.md` 把權威從 session log 移到 **Host storage domain**：timer 綁在 live Agent 上就無法投遞給冷的 session，而管理介面也要在不啟動對話的情況下列出任務。

- **資料**：`schedule` domain 的 `tasks` 表，每列綁定原 `sessionId`、`ScheduleRecord`（`after`/`at`/`every`/`daily`/`weekly`/`cron`）、`active`/`inactive`、`lastDelivery`、`deliveryHistory`。時間一律存成 canonical UTC `scheduledAt`，重啟不重新解析時區；`daily`/`weekly`/`cron` 必須有明確 IANA zone。
- **投遞**：一個 Host timer；到期時以 `schedule/resolve-agent` 請 session controller 恢復原 session（必要時冷啟動），以 plugin source 的 `followup()` 同步排入 inbox，session flush 成功才算送達，再一次寫入 task row（receipt、prompt 快照、下一個目標或 `inactive`）。Receipt 確認的是 **inbox 投遞，不是模型執行**；session flush 與 task 寫入是兩次耐久寫入，中間 crash 可能重送（文件明列）。
- **Catch-up**：重啟時 recurring 任務只送最新一次逾期 occurrence，不累積；同一 session 同一次掃描到期的 recurring 任務合併成一則 batch follow-up。投遞不等 Agent idle。
- **Framing**（`2026-09-24-scheduled-message-framing.md`）：訊息第二行固定為 `This is a scheduled message from the user`；作者承認 prompt 可能由模型透過 `schedule_create` 寫入，接受殘餘的注入風險並寫下重新引入的條件。
- **範圍**：`time-context` 與 `tool-schedule` 由 preset 一起宣告；委派出的 subagent 不見工具，呼叫也以 `subagent_session` 拒絕。

## 8. Webhook：外部事件觸發新 session

`ctx.webhookRuntime` 只有 `register(rule)` 與 `dispatch(delivery)` 兩個操作（`docs/subsystems/webhook.md`）：

- Provider adapter（例如 `webhook-github`）負責驗證簽章，`202` 只代表「已驗證並在記憶體中 dispatch」。
- `dispatch()` 快照所有符合的 rule、各自排程後**立即返回**；rule 是任意受信任程式，回傳 `null` 或一個 `WebhookSessionRequest`（workspace 路徑、標題、prompt、agent preset、permission preset、可選 route）。
- 唯一內建動作是**建立一個 ordinary root Session**：解析或建立 Workspace、以該路徑為 cwd 建立 Agent、先 attach 再送出 `source.kind: "webhook"` 的初始 follow-up。Inbox 接受就是 webhook 操作的最後邊界。
- **Fire-and-forget**：沒有佇列、重試、去重、執行狀態、crash 重放或完成結果；重複投遞會產生重複 session。需要冪等的 rule 自行用 `WebhookDeliveryId` 實作。

## 9. Workspace archive admission：`workspace/session-activity` 與 `workspace/session-stop`

封存 session 時，必須處理上述各種仍在跑的工作。`ctx.workspaceRegistry` 不認識 agent、job、schedule 等詞彙，而是宣告兩個 Host 事件作為 capability seam（`docs/subsystems/workspace.md`、`.agents/notes/implemented/feature/2026-09-21-archive-stops-running-session-work.md`）：

| 事件 | 派送模式 | Provider 與回應 |
|---|---|---|
| `workspace/session-activity` | waterfall：每個 provider 把自己的 `SessionActivity` prepend 到 `next()` 的結果 | `turn`（Agent registry）、`job`（job seam）、`subagent`（subagent runtime，以耐久 lineage 找任何深度的 subagent 後代，不含 ordinary fork）、`schedule`（active Host task） |
| `workspace/session-stop` | parallel | `turn`：`agent.cancel({ kind: 'user' })` 但不保留 inbox；`job`：kill owned jobs；`subagent`：以 parent cause 逐一取消後代；`schedule`：刪除該 session 的 active 任務 |

流程：`archiveSession(id)` 先問 waterfall，非空就以 `WorkspaceActiveSessionError` 拒絕且不寫入——**拒絕本身就是 UI 的確認對話框來源**。帶 `stopActivity: true` 時，先寫入 archive，再派送 stop，且不等待各項工作 settle。寫入先於 stop 的原因：API Session Controller 的 `agent/pre-step` listener 會讀 archive set，阻擋 archived session 及其 subagent 後代的任何 step，因此 stop 所引發的喚醒（child settlement、排隊的 follow-up）都會以 `blocked` 結束，不會跑出「看不見的 turn」。`SessionActivityKindMap` 在 workspace package 中是空的，由各 provider merge 自己的 key。

## 10. 橫切不變量與取捨整理

| 不變量 / 取捨 | 出現位置 | 理由 |
|---|---|---|
| Agent inbox 是唯一的 turn 佇列 | continuable subagent、Team direct inbox、goal driver、jobs 喚醒、schedule、webhook | 兩個 FIFO 就沒有單一排序權威 |
| 「被 inbox 接受」是交付邊界；不保證模型處理 | `startActivation`、`sendMessage`、Team send、schedule receipt、webhook | 讓呼叫端拿到可關聯的 `MessageId`，而不承諾 exactly-once |
| 耐久 vs process-local 明確切分 | Activation、goal activation、job registry、capacity | 重啟後不自動恢復「授權」或「居留」；只恢復事實 |
| 父擁有的耐久 catalog，事件只記成員資格 | `subagent/catalog`、Team roster 快照 | 建立者已知事實，避免全域掃描與狀態同步 |
| 失敗是資料，不 reject | `SubagentRun.result`、`WorkflowRun.result`、`JobOutcome` | 消費者一律映射成 `isError` 工具結果 |
| 能力在啟動前驗證，不默默忽略 | `SubagentCapabilities`、workflow 參數驗證、webhook preset 預檢 | 拒絕優於「看似成功」 |
| 不建分散式協定 | 無 durable mailbox、無 cross-process lease、webhook 無去重 | 等到有具體消費者再設計 |
| 繼承前綴保持 byte-identical | fork seed、全域 `send_message`、Team identity 放 runtime context | provider 前綴快取 |

## 對照本框架

1. **子 Agent 的執行模型**：dsh 的 `subagent` 永遠是背景 activation，結果以 settlement notice 回到父 inbox，local child 可續談、可冷恢復；本框架的 `session.Sub`（9.8）在 tool call 內同步執行，結果就是 tool result，子 Store 為 `父 Store.Child(CallID)`，`ReplaySafe` 讓 crash 後子 Path 從中斷處接續。本框架在恢復上更強（dsh 承認 inbox 已接受但未寫入 log 的訊息會遺失），但沒有背景子 agent、續談與 `send_message`。若日後需要，dsh 的「一個 Session、至多一個 Activation」「inbox acceptance 即 publication」「child-first 拆除」可直接借鑑，但依第 10 章，Host/Session 生命週期屬應用層，這類常駐 Activation 應放在應用程式或 Extension 外部的 driver，不進 Kernel。
2. **Fork 與 seed**：dsh 的 fork child 複製父的平衡已完成 turn 前綴，用 `inheritedEventCount` 與 `session/end-seed` 劃界；本框架的分支是 Store 內的 Path tree（6.3），不複製，而 `Child` 命名空間是線性的、不參與分支，子 agent 從空白開始。dsh「子 agent 專屬的 bytes 放在繼承前綴之後（初始 user task），不放 system prompt」的 KV cache 紀律，與本框架 7.1「宣告變更會讓 cache 失效」的考量一致，若要做 fork 式子 agent 值得照做。
3. **權限傳遞**：兩者目標相同——子 agent 不能比父擁有更多權限。dsh 在啟動時固定範圍、需審批的操作自動拒絕，並以 `subagent:delegation` 聲明告知子模型；本框架自動把父的 Gate 與 WrapTool 套在子 Session 最外層，巢狀暫停不支援（以錯誤結果回報）。dsh 的告知文字可借鏡到本框架子 agent 收到拒絕時的措辭。
4. **長時工作與背景 job**：dsh 的 jobs 是 process-local registry，完成時注入或喚醒 owner，只留 `job/registered`/`job/settled` 紀錄；本框架以 `Suspend`/`Resume`（6.2、9.7）處理長任務：暫停是 durable Step，工作佇列與 Resume 由應用程式擁有，可跨重啟。dsh 的 `maxConsecutiveWakes`（防止「完成→喚醒→再起 job」的自激鏈）與「通知帳本由知道模型看過什麼的一方持有」是應用層 driver 實作時值得參考的細節。
5. **Goal 與自動續跑**：dsh 用專屬事件 `goal/change`、round driver 與 `agent/pre-step` 雙重 fence 實作；本框架的對應物是 `BeforeSettle` 回傳 `Continue`，搭配寫在 Path 上的 `Custom`/`CustomMessage` 計數（9.11 `TodoGuard` 模式），狀態跟著分支走、crash 安全，不需要新增 Step 或 Command 種類（第 10 章）。dsh「durable phase 與 process-local activation 分開，重播後不自動恢復續跑授權」值得借鑑：本框架若做無人值守續跑，重啟後應由應用程式重新授權，而不是從 Path 推出「應該繼續」。
6. **Schedule、Webhook、Workspace archive**：本框架明確把排程、多租戶、對外 I/O 與 Host/Session 生命週期歸給應用層（第 3 章、第 10 章），不提供對應 Extension。dsh 的經驗仍可作為應用層設計參考：提醒的權威放在 session 之外的 Host storage、投遞只承諾 inbox 接受、archive 前以「詢問各 provider 還有什麼在跑」的 waterfall 拒絕，再以 pre-step gate 封住遲到的喚醒。
7. **Team 與 workflow**：本框架沒有 Team、task DAG 或 workflow engine。`extension/codemode` 讓模型以 JavaScript 呼叫工具（第 8 章），理論上可透過一個委派工具達成類似 `parallel(agent…)` 的 fan-out（本框架未提供官方範例，未確認其並行語意）。dsh 在這兩處的取捨——write scope 只是警告不是鎖、`workflow/*` 事件只給快照不給控制權、腳本參數是資料不 evaluate——在本框架遇到同類需求時都適用。
8. **擴充形式**：dsh 為這些功能新增大量事件種類（`subagent/catalog`、`subagent/descriptor`、`goal/change`、`team/*`、`job/*`、`tool-workflow/*`）並以 declaration merging 開放 `SessionActivityKindMap`、`JobKindMap`；本框架的 Command 與 Step Kind 是封閉集合，同類需求應以 `AppendCustom`／`Custom` 表達，必要時先修改設計文件第 10 章。
