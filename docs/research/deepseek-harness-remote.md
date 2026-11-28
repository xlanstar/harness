# DeepSeek Harness：遠端 API、前端與應用外殼

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

dsh 的 agent runtime 是一棵在 Host process 裡的 Cordis 插件樹（見 [deepseek-harness-cordis.md](deepseek-harness-cordis.md)、[deepseek-harness-composition.md](deepseek-harness-composition.md)）。本文說明這棵樹**怎麼被外部操作**：瀏覽器 GUI 走的 Typert RPC 與 API Gateway、Host 端的 controller、Client 端同樣以 Cordis 組成的前端、各種應用外殼（Desktop、SDK、ACP、headless），以及信任、存取控制與 telemetry。

---

## 1. 總覽：一個 Host、多種外殼

所有外殼都透過同一個 `dsh` launcher 與 profile 啟動（`docs/architecture.md` 的 Application launch），差別只在 bundle 疊了哪個「對外介面」插件：

| 外殼 | Profile / bundle | 對外協定 | 消費者 | 來源 |
|---|---|---|---|---|
| Web GUI | `web` / `dsh-web-app` | HTTP `/api` + WebSocket `/api/remote.mux`（Typert RPC） | 瀏覽器中的 Client Cordis 樹 | `packages/bundle/web-app/README.md` |
| Desktop | 保留的 `desktop` profile | 同 Web；Electron 轉送 HTTP、Node IPC 傳 boot injection | 打包好的同一份 Web Client | `apps/desktop/README.md`、`apps/desktop-host/src/index.ts` |
| SDK | `sdk` / `dsh-sdk-app`、`sdk-minimal` | stdio 上的 JSON-RPC 2.0（NDJSON） | `dsh-sdk-client`（TS）、Python SDK | `packages/sdk/*/README.md` |
| ACP | `acp` / `dsh-acp-app` | stdio 上的標準 ACP v1 子集 | 自動化腳本、外部子 agent | `packages/acp/acp/README.md` |
| Headless | `headless` / `dsh-headless` | 無伺服器；命令列參數/stdin → stdout | shell、CI | `packages/bundle/headless/README.md` |
| LiveShare viewer（實驗） | 在 Web profile 上加 liveshare bundle | 經外部 Liveshare server 中繼到 owner Host | 他人的瀏覽器 | `docs/subsystems/liveshare.md` |

Web 這條路徑是本文重點，因為它擁有最完整的分層：

```mermaid
flowchart LR
  subgraph Host["Host process（Node）"]
    BS["業務 Service<br/>@Remote / @RemoteScope"] --> REG["ctx.typert<br/>（registry）"]
    REG --> GW["ctx.typertGateway"]
    RA["ctx.remoteAccess"] --> GW
    REM_H["api-remotes（Host）<br/>事件轉發 allowlist"] --> GW
    GW --> CONN_H["ctx.connection（Host）<br/>trust · auth · Peer"]
    CONN_H --> WS["ctx.webServer<br/>node:http(s)"]
  end
  WS <-->|"POST /api/ns/method<br/>WS /api/remote.mux"| CONN_C
  subgraph Browser["Browser（Client Cordis 樹）"]
    CONN_C["ctx.connection（Client）<br/>generation · 重試"] --> GW_C["ctx.remote<br/>(gateway/client)"]
    REM_C["api-remotes（Client）<br/>$mount 生成的 contribution"] --> GW_C
    GW_C --> MODEL["Client model<br/>ctx.sessions / ctx.workspaces"]
    MODEL --> ADP["UI adapter<br/>ui-session / ui-workspace"]
    ADP --> CONV["ui-conversation"]
    CONV --> SLOT["ui-slots → ui-renderer → React"]
  end
```

依賴方向固定為：Host state → Remote transport → Client model → UI adapter → Conversation/presentation → Slots → React；使用者動作透過 callback 反向流回（`docs/subsystems/web-client.md` 的 Layers and ownership）。API 層的排列則是 `remotes → gateway → connection → webserver`（`docs/api-gateway.md` 的 Boundaries）。

---

## 2. Host/Client 分離：兩個 TypeScript Program

Host 與瀏覽器 Client 是**兩個獨立的 TypeScript Program**，因為兩邊對 Cordis `Context` 型別做不同的 declaration merge（`.agents/notes/implemented/architecture/2026-08-02-typert-remote-method-calls.md` 的 Problem）。由此衍生出幾條規則：

- 多數 package 只屬於一個 face（root `tsconfig.host.json` 或 `tsconfig.client.json`）。只有 `api/remotes`、`api/gateway`、`api/session-controller`、`api/workspace-controller`、`client/connection` 拆成兩個 face，各自有 `tsconfig.host.json` / `tsconfig.client.json`（`docs/api-gateway.md` 的 Strict generation pipeline）。
- Host entry 不 import Client 的 `Context` merge；Client entry 不 import Host 的 Gateway service。Remote 投影只引用業務 package 的 type-only 公開符號，**不把 Host 的完整宣告帶進 Client**，這也是為了未來 TUI 能重用同一介面。
- 建置順序是硬性的：先跑 source-only 的 Host 分析（`scripts/generate-typert.ts`）產生 Remote 宣告，再編譯 Host、再編譯 Client。順序錯誤會讓乾淨的建置吃到過期產物。

`api/remotes` 有一個刻意的例外：`src/remote-events.ts` 與 `src/types.ts` 同時列在兩個 face 的 `files` 中，因為事件轉發 allowlist 是「Client 能收到什麼」的唯一控制點，Host 轉發迴圈與 Client `ctx.remote.$on` 的 key 必須讀同一份宣告（`packages/api/remotes/README.md` 的 Build boundary）。

---

## 3. Typert RPC：契約由業務 Service 宣告

### 3.1 程式模型

業務 Service 繼承 `TypertRemoteService`（或用 `bindTypertRemote(this, key)`），在方法上標 decorator：

| Decorator | 語意 | Receiver 怎麼找到 |
|---|---|---|
| `@Remote(name?)` / `@Remote({ name, mode, resources })` | 呼叫 root Host Context 上註冊的 Cordis service | 直接取 service；複雜 Host 物件參數（如 `agent: Agent`）經 `TypertLookupMap` 宣告成 wire 欄位（`agentId`），由 lookup provider 解析 |
| `@RemoteScope(key, option?)` | 方法依賴 scoped composition（例如某 agent 的 scope） | 先經 `ctx.typert.contexts` 把身分解析成 scoped Context，再從中取 service |
| `@Remote({ mode: 'stream' })` | 回傳 `Iterable` / `AsyncIterable` / `RemoteStream<Out, In>` | 同上；Client 拿到 `RemoteStreamHandle<Out, In>`（`send`/`end`/`dispose`） |

嚴格分析的限制（`docs/api-gateway.md`）：方法必須是 public 非 static、有實作、非泛型；參數必須是必填、具名的簡單識別字，不允許解構、預設值、rest、optional。可取消的方法以最後一個參數 `signal: AbortSignal` 表示，**它記錄在 descriptor 而不進入 `args`**。Stream 的 uplink 不進參數列，而是在方法內以 `this.ctx.invocation.uplink<In>()` 讀取。

`docs/defensive-patterns/remote-and-api.md` 把 `@Remote` 的紀律寫成 review 規則：標在真正執行的方法上（不標轉發 wrapper）、Client 型別一律由生成結果別名而來、wire 上只有 JSON、既有名稱只能新增不能改名、呼叫者身分只從 `this.ctx.invocation.peer.principal` 讀。

### 3.2 生成產物

產生器以 Host aggregate 為唯一 `ts.Program` 種子，為每個貢獻 package 寫到它自己的 `lib/`：

| 檔案 | 消費者 | 內容 |
|---|---|---|
| `typert.host.js` / `.d.ts` | Host Loader | Host face 的反射、嚴格 invocation descriptor、schema 註冊值 |
| `typert.remote-client.js` | `api-remotes` | 可 mount 的 `TypertRemoteContribution`（descriptor + runtime codec） |
| `typert.remote-client.d.ts` | Client 型別系統 | 對 `TypertRemoteNamespaceMap` / `TypertRemoteScopeMap` 的 declaration merge |
| `typert.remote-client.d.ts.map` | 編輯器 | 讓 `ctx.remote.goals.create` 跳回 Host 上標了 `@Remote` 的原始方法 |

業務 package 以 `./typert`（Host Loader）與 `./remote`（Host-for-Client）兩個 export 暴露產物。

### 3.3 Descriptor 是本地反射，不上線

`InvocationDescriptor`（`docs/subsystems/typert.md`）描述一個方法的 `service`、`namespace`、`method`、`mode`、`invocation`（direct 或 context）、有序 `parameters`（`source: 'json' | 'lookup'`、`wire`、`codec`）、`uplink`、`cancellation`、`result`。**Host 與 Client 各自從同一模型生成 descriptor，線上只送 endpoint 與具名 `args`**。換 carrier（HTTP → WebSocket → in-process）不需要改 descriptor 或 Client 程式介面。

### 3.4 Registries

`ctx.typert`（`packages/typert/registry/src/service.ts`）分成五個子 registry：

| Registry | 內容 | 擁有者 |
|---|---|---|
| `local` | 目前環境的生成 descriptor 與 schema | Loader 註冊業務 package 的 `./typert` |
| `remotes` | 明確選取的 Remote contribution | Client 組裝層 |
| `lookups` | Host 物件 ↔ wire 身分；`register()` 給穩定宣告與預設 resolver，`configure()` 給 Host 組合覆寫（effect 範圍） | 擁有該物件型別的業務 package；`agent`/`session` 由 session-controller |
| `contexts` | scoped Context provider | 同上 |
| `resources` | 存取控制用的 resource kind 預設欄位或 resolver | 擁有該身分型別的 package |

所有註冊都是 Cordis effect，plugin unload 時自動撤回。Lookup 的 wire 宣告在 resolver 卸載後仍保留，讓 SRC 模式仍把該參數當 lookup 並回報 unavailable，而不是把 wire 值當普通物件接受。

### 3.5 SRC fallback

以 `tsx` 從原始碼啟動 Host 時不跑編譯器 plugin。標準 decorator 仍在 prototype 上寫入版本化標記，Gateway 據此建一個**較弱的暫時 descriptor**：從函式原始碼解析簡單參數名，名稱等於已註冊 lookup 的 `parameter` 時走 lookup，其他參數只檢查 JSON-safe。不變量：**曾觀察過嚴格 definition 的 endpoint 被撤回後，不會退化成 SRC 推斷**，避免熱卸載時悄悄削弱驗證；Client 也拒絕 mount 沒有嚴格 codec 的 SRC descriptor。

### 3.6 失敗詞彙

失敗只有一個類別 `RemoteError`，code 形如 `<domain>/<reason>`，以 declaration merge 加入 `RemoteErrorDetailsMap`（`docs/cookbook/adding-a-remote-api.md` 第 2 步）。Client 的每個 unary 呼叫都 resolve 成 `RemoteResult<T>`（`{ ok: true, value } | { ok: false, error }`），**carrier 問題也折疊進 error 分支、不 reject**；只有組裝錯誤（arity 錯、方法未 mount）才 reject。Gateway 自己的錯誤是 `gateway/*`，未分類的例外折成 `gateway/internal`。

### 3.7 取捨

`2026-08-02-typert-remote-method-calls.md` 的 Alternatives considered：

| 被否決的做法 | 理由 |
|---|---|
| 沿用集中式 API Proxy package | 業務方法、Host route、Client 介面要在多處重複宣告，且方法呼叫、互動、事件串流被綁在同一生命週期 |
| 執行期以 decorator 做嚴格反射 | JS decorator 拿不回被擦除的 TS 型別、符號身分與完整 Zod codec |
| 手寫 Client 介面 | 無法保證只含 Remote 方法，且會與 Host 簽章、lookup id、schema 漂移 |
| 只生成 DTS 不生成 JS | runtime 無法列舉 endpoint 與 codec，除非用 Proxy 或另一份手寫 registry |
| `/remote` import 時隱式註冊全域狀態 | ESM 求值時目標 Context 可能不存在，多 Context / HMR / dispose 時擁有權不明；因此 import 只回傳 contribution，由組裝層明確 `$mount()` |
| 為 Remote 開新 route（如 `/api2`） | 會重複或拆分 Connection 對 rpcId、序列化、信任、錯誤的擁有權 |

---

## 4. 執行期呼叫路徑

### 4.1 Unary

```mermaid
sequenceDiagram
  participant C as Client 業務插件
  participant R as ctx.remote.ns
  participant CC as Connection(Client)
  participant CH as Connection(Host)
  participant G as typertGateway
  participant A as remoteAccess
  participant S as 業務 Service
  C->>R: method(a, b, signal?)
  R->>CC: rpc.call('/api', 'ns/method', {args}, signal)
  CC->>CH: POST /api/ns/method
  CH->>CH: Host/Origin 檢查(403) → cookie 驗證(401) → admit Peer
  CH->>CH: connection/request waterfall
  CH->>G: invoke({namespace, method, args, peer, signal})
  G->>G: descriptor + live service；args 欄位完全相符；codec 驗證
  alt principal ≠ owner
    G->>A: decide({principal, action, resources, args})
  end
  G->>G: lookup / Context 解析（可能 cold resume）
  G->>S: method(objs..., signal)
  S-->>G: result（binary 欄位投影成附件）
  G-->>C: RemoteResult<T>（JSON 或 multipart）
```

Gateway 的檢查順序有安全意義（`packages/api/gateway/README.md`）：disposed Peer 先拒絕（`gateway/peer-disposed`）→ endpoint 與參數欄位 → codec 驗證 → **非 owner 呼叫在任何 lookup 前做存取決策** → lookup/Context 解析 → 呼叫。因此被拒的呼叫不會解析 lookup、也不會喚醒任何 Agent。每次呼叫都從目前的 registry 重新解析 descriptor 與 live service，不快取業務物件。

### 4.2 Stream 與 mux

- Client plugin 啟用時就開 `/api/remote.mux` WebSocket 並保持連線；所有可獨立取消的邏輯 stream 共用這一條。In-process carrier（shell 自有組合、測試）透過 `connection.rpc.open` 提供相同語意而不開 socket。
- Host 以 `websocketHeartbeatIntervalMs`（預設 2 秒）送 Ping；兩個間隔內沒有任何活動即終止 socket。預設 `permessage-deflate`，Host 只壓縮 JSON 文字達 1,024 字元的 frame。
- Uplink 逐項以生成的 `In` codec 驗證（因為來自瀏覽器）；downlink 是 Host 自己產生的值，不再驗證。每個 stream 的 uplink inbox 上限 `streamInboxBytes`（預設 262144）；溢出以 `gateway/uplink-overflow` 結束**該 stream** 而不關 socket。Gateway 不發 credit，需要流量控制的 domain（例如 terminal）自己用 `invocation.uplinkWindow` 加 ack。
- 有 `ctx.appReady` 時，WebSocket upgrade route 只在應用程式啟動成功後才註冊，讓重啟中的 Host 不會在 controller 初始化前接受 stream。

### 4.3 Connection generation 與重連

Connection 把「實體連線」與「邏輯資料恢復」分開（`packages/client/connection/README.md`、`docs/subsystems/web-client.md` 的 Reconnection）：

1. 只有 `interactions: 'answer'` 的 Client（頁面）註冊內部 `$events` 邏輯 stream 為唯一的 generation source。
2. Host 在 `api-remotes` 的 source factory 中**同步掛好所有增量 listener**，再送出 `{ type: 'ready', clientId, host: { home } }`。Client 收到 ready 才發布 generation 並呼叫 `onConnected`——因此 baseline 讀取不可能搶在增量觀察之前。
3. `$events` 結束、出錯、opening 不是 ready、或 event item 格式錯誤，都使 generation 失效；以 50%–100% jitter、上限 500ms → 1s → 2s → 4s → 8s → 10s 重試，每次重試讓 Gateway mux 重建一次實體 socket。握手 3 秒警告、15 秒中止。
4. 各 domain 自己定義恢復語意：durable journal 以每個 generation 的 opening snapshot 取代視窗並以 `page()` 修補缺口；control/workspace stream 斷線時保留最後值，再以新 baseline 原子取代；一般轉發通知**不重播**。

`docs/subsystems/web-client.md` 明說：沒有單體的 Client `Runtime`、沒有通用的 `resync()`。

---

## 5. Remotes：BFF 與事件轉發

`@deepseek-ai/dsh-api-remotes` 是兩面的 BFF（`packages/api/remotes/README.md`）：

- **Client 面**：以 runtime value import 選定的業務 `/remote` 產物並逐一 `ctx.remote.$mount()`，同時 re-export 它們的 declaration merge 與 wire 型別詞彙（`RemoteResult`、`RemoteErrorCode`…）。哪些 Host 能力對 Client 可見，是**組合擁有者在建置期的明確選擇**；Client 不在執行期探索 Host 的 service。
- **Host 面**：持有 `API_REMOTE_FORWARDED_EVENTS`（`packages/api/remotes/src/remote-events.ts`），把 Host Cordis 事件不改名地轉給 Client。每個條目選 `emit`（單向通知）或 `waterfall`（Agent-scoped，可由 Client 回答）。

| 模式 | 例子 | Client 端行為 | 重連 |
|---|---|---|---|
| `emit` | `api-session/status`、`llm/models-updated`、`schedule/changed`、`plugin-manager/install-state` | listener 依註冊順序執行、彼此隔離失敗 | 不重播；需要可靠恢復的狀態必須另有 query/cursor/baseline |
| `waterfall` | `approval/request`、`user-questions/request` | 在解析出的 Session Context 上回傳結果、呼叫 `next()` 或 reject；結果經 HTTP unary 回到 Host | 仍 pending 的會帶原 event id 重播 |

Payload-free 的失效通知（`schedule/changed`、`permission-presets/catalog-changed`）只叫 Client 重新讀取完整快照，本身不攜帶狀態。`emit` 條目可宣告 `resources` reader（例如 `api-session/added` 讀 `summary.sessionId`），讓 Gateway 對非 owner 逐 frame 做存取決策；集合變動不走事件，而走 follow stream。

---

## 6. Controllers：成對的 Host/Client 面

每個 controller package 擁有成對的 Host 與 Client 面：Host 決定 durable 狀態與 mutation 結果；Client 維護不依賴 React、身分穩定的本地投影，並處理 stream 與 unary 回應的競態。`docs/subsystems/web-client.md` 強調**這不是第二個業務真相來源**。

| Controller | Remote namespace | Host 職責 | Client 面 / 重點 |
|---|---|---|---|
| `api/session-controller` | `session`、`skills`、`fileReferences` | 列表、搜尋、建立/fork、prompt、佇列、取消、分頁、follow/control stream；`agent`/`session` lookup（重用 live Agent、自動 cold resume、去重並行 resume、拒絕 subagent 擁有的身分） | `ClientSessions → SessionManager → Session`；`SessionEventStream`（journal）、`SessionControlStream`（snapshot） |
| `api/workspace-controller` | `workspace`、`directoryPicker` | Workspace 增刪改、排序、封存；完整 workspace follow feed | `ClientWorkspaceModel`；每個 generation 先 baseline，再 `upsert`/`remove`/`order`/`archived`/`pinned` |
| `api/settings-controller` | `settings`、`credentials` | 回傳**已遮蔽**的設定與憑證中繼資料；寫入不回傳 secret | provider 缺席時 namespace 仍註冊、回可行動的錯誤 |
| `api/job-controller` | `job` | `job.list`（整組 frame）、`job.follow`（從絕對 byte offset）、`job.kill` | `ctx.jobs`；人類 kill 不碰模型的讀取游標與完成通知 |
| `api/terminal-controller` | `terminal` | PTY（`ctx.subprocess.spawnTerminal`）、duplex `attach` stream 帶 output 與有序 `write`/`resize` | 輸出不進 transcript；最新 attachment 擁有輸入；以 ack 與 `inputWindow` 做流量控制；`retain` stream 表示視窗持有，閒置才回收 |
| `api/account-controller` | `account` | 登入狀態、`watch` 快照 stream；不回傳 token 或 PKCE secret | 取消需指名 attempt id，舊畫面不能取消新登入 |
| `api/workspace-files` | `workspaceFiles` | 唯讀預覽：分頁讀文字、byte window、metadata、檔案/目錄 follow | 無 mutation |

每個 endpoint 明確宣告**啟用政策**：例如 session list 只讀 header 與 projection cache，絕不開冷 session 的 body；search、history page、follow 可以讀持久層而不啟用 Agent；prompt、queue、model 選擇可能 resume 一個普通 Session（`packages/api/session-controller/README.md`）。

### 6.1 Session follow：`agent/assistant-stream` 唯一的遠端消費者

`agent/assistant-stream` 是 process-local 的 start / chunk / end frame；loop 在送出 committed end 前，會先把完整的 compact stream 嵌入一則 `assistant/message` 或 `assistant/attempt`（`docs/architecture.md` 的 Turn flow）。`docs/event-producer-consumer.md` 列出的消費者只有 `headless`（本地印 reasoning）與 `session-controller`；後者的 Web Session-follow adapter 是唯一的遠端消費者，telemetry 也刻意不收它。

```
Host                                                Client（SessionEventStream）
follow() 開啟 ─────────────────────────────────▶  opening snapshot：
  header + tail page + cursor + projection baseline  以此原子取代整個視窗
  + 進行中 attempt：startedAfterSeq, nextIndex,       compact stream 展開成
    compact stream（並記錄 follower 本地到達序號）    transient `assistant/live-chunk`
之後：durable event（依 seq）＋ cursorless 的         durable 依 seq append；
  assistant frame（序號 ≤ 切點者被抑制）              live chunk 排在 durable cursor 之間
durable assistant/message 到達 ──────────────────▶  暫存，直到對應的 end 釋放
step/end ─────────────────────────────────────────▶  成功訊息的 transient 列此時才退場
```

關鍵不變量：

- **follow 先於 page**：先開 follow 再讀初始頁，以 `page()` 只補舊歷史與缺口。Journal 驗證 inclusive 的邏輯 seq 範圍，去除完整重複、拒絕缺口、倒序與部分重疊。
- **durable 與 live 不重複**：Host 在 baseline 時記下切點，抑制切點之前緩衝的 frame；Client 只在 durable 結算的 seq 落在 `startedAfterSeq` 之後且 Turn/Step 相符時才暫存它。revision、index 或結算缺口一律重開 follow。
- **重連與分頁重現同一狀態**：沒有 durable 的 token 列；Chat、Trajectory 同時解讀 live chunk 與 durable 結算中的 compact stream。
- 只有實體 carrier 遺失才自動恢復；業務、持久層或無法解決的連續性錯誤都會終止 stream。

---

## 7. 信任、認證與存取控制

### 7.1 Carrier 層：瀏覽器信任與 token 認證

`dsh-client-connection` 在任何 dispatch 前驗證**整個** Host API，沒有依方法區分的 loopback 特權（`.agents/notes/implemented/architecture/2026-08-24-browser-token-authentication.md`）：

| 層 | 規則 | 失敗 |
|---|---|---|
| Host/Origin | `Host` 必須是 loopback、等於 bind IP，或符合 `trustedHosts`；帶 `Origin` 時須同 authority；拒絕 `sec-fetch-site: cross-site`。防 DNS rebinding 與跨站請求，**不建立身分** | 403 |
| 認證 | 每個 process 產生隨機 launch token；只有 `GET /?token=…` 能換成簽章 cookie 並 redirect 到乾淨的 `./`。Cookie 綁 hostname+port，`HttpOnly`、`SameSite=Strict`，只在 listener 本身是 TLS 時加 `Secure`；預設 30 天 | 401 |
| 簽章金鑰 | `ctx.credentials` 的 `client-connection/browser-session` grant 記錄；啟用時載入記憶體，驗證是同步的；刪除記錄並重啟即撤銷所有 cookie | — |
| 非頁面 API 呼叫者 | `GET /connect?token=…&interactions=…` 建立 owner principal 的 Peer 並發 API cookie；一個 API socket 擁有清理責任，重複連線回 409 | 400/409 |

靜態非 index 資源保持公開。被否決的做法：以 TCP peer address 判定特權（本機轉送程式無法代表瀏覽器使用者）、維護依方法的特權清單（新 endpoint 容易漏列）。`webserver` 拒絕 wildcard bind（`0.0.0.0`），非 loopback 的明文 HTTP 會在啟動時警告。

### 7.2 Peer 與 Principal

`.agents/notes/implemented/architecture/2026-10-12-peer-principal-and-remote-access.md` 把身分拆成兩層：

| 層 | 概念 | 基數 | 負責 |
|---|---|---|---|
| 授權 | `Principal`（`{ kind: 'owner' }`、`share-viewer{shareId, actor}`…，以 `PrincipalMap` merge 擴充） | 一個 principal 有 N 個 peer | 方法層決策、存取快照、記錄 `source.principal` |
| 連線 | `PeerScope`（`id`、`ctx`、`principal`、`signal`、`interactions`） | 每條連線一個 | 訂閱、stream、連線生命週期的註冊（`peer.ctx`） |

安全不變量（同一 note 的 Security invariants）：principal **只由 in-process Host 程式在建立 Peer 時指定**，不能來自 args、envelope、header、query 或 cookie；沒有隱式預設 Peer（缺 Peer 是編譯錯誤）；disposed Peer 不能 dispatch；非 owner 不能回答 waterfall。非 owner 的 `session/prompt` 會把 principal 記進 durable 的 `user-rpc` message source，讓之後的檢查知道每個 turn 是誰發起的。

### 7.3 `remote-access`：方法層 RBAC

`@deepseek-ai/dsh-api-remote-access`（`packages/api/remote-access/README.md`）是 Gateway 的必要依賴（Gateway 沒有它就不啟動）：

- **Role** `{ name, resource, actions }`：某 resource kind 上的一組 action（endpoint `ns/method` 或 `event:<name>`）。**Binding** `{ role, resource, condition? }`。**Policy**：每個非 owner principal kind 一個，同步回答 `bindings(principal)` 與選用的 `explain()`。
- 呼叫只有在**每一個**被觸及的 resource 上都有 binding 允許時才放行。Resource 不繼承：`global` 授權不蘊含任何 Session。未宣告 resource 的呼叫只觸及 `global`。
- Resource 解析順序：方法上的 `resources` reader → 宣告了 `resource` 的 lookup / Context → `typert.resources` 的預設欄位或 resolver。漏列的 resource 不會被檢查，這是 review 規則要抓的。
- 列表方法在方法內以 `this.ctx.remoteAccess.allows(resource)` 逐項過濾。
- Client 面：index 渲染時注入 `__DSH_REMOTE_ACCESS__` baseline，之後 follow `remoteAccess/follow` 快照 stream；`useRemoteAccess`、`useSessionAccess`、`whenAccess` 讓 UI 同步隱藏 Host 會拒絕的入口，Hook 永不發請求，Host 仍檢查每個呼叫。

被否決的做法包括：業務自寫 `decide()` 再合併（決策與快照只能靠人工保持一致）、非同步決策（列表過濾與快照需要同步答案）、前端按需查權限（請求量隨入口數成長，也追不上規則變更）、在 lookup **之後**才檢查（lookup 可能已經喚醒 Agent）。

### 7.4 LiveShare：第一個非 owner principal

實驗性的 liveshare bundle（`docs/subsystems/liveshare.md`）讓 owner 把單一 Session 分享給外部 viewer。外部 Liveshare server 負責驗證 viewer 與中繼；owner Host 把每個 viewer 請求以**該 viewer 自己的 Peer**（`share-viewer` principal）dispatch，交由這個 bundle 註冊的 policy 決定。Viewer 永遠拿不到 owner 的工具：

- 兩種 tier：`view`（唯讀 sandbox、讀取與搜尋類工具）與 `write`（加上有界的 `edit`/`write`）；fork 是獨立開關，fork 出的子 Session 有 ceiling，`bash` 等一律拒絕。
- Source Session 被分享時安裝 confined 工具替代；`agent/pre-step` 在記憶體中記下「這個 turn 是否由 viewer 發起」，只有 viewer 發起的 turn 被限制，owner 的 turn 保留原工具。這個判斷**不寫入日誌**，重啟後由下一個 admitted step 重算。
- Session Controller 在 `prompt` 交付前與 `cancel` 的同一步再讀一次 `allows()`，Gateway 放行後才被撤權的 viewer 什麼也交付不了。

---

## 8. Web 外殼：web-server、Client Modules 與 boot

### 8.1 `ctx.webServer`：刻意很薄的 carrier

`dsh-host-webserver`（`docs/subsystems/web-server.md`）只是一個 `node:http(s)` 伺服器加上具名 route registry，**不是 agent loop 的一部分，也不是 capability seam**；它本身不做認證或 Origin 政策，連 `/api` bridge、plugin bundle、HMR 都由其他插件註冊。

- 比對順序固定：exact 表 → 最長 prefix → fallback；註冊順序沒有語意。重複的 `(kind, path)` 直接 throw，因為 route 是組合層契約。Fallback 席位只有一個 owner（Web 組合中是 `frontend-static` 的 SPA dist server）。
- Route 可以是 handler（擁有整個 response 生命週期，例如 SSE）或 resource（`Request → Response`）；只有 resource 能被 `readResource(request, peer)` 以 in-process 方式讀取，回傳 owner 私有資料或有副作用的 route 必須是 handler。
- Index 渲染：`webserver/index-inject`（emit）讓訂閱者為**此頁代表的 Peer** 推入結構化 `IndexInjection` 列，再套用 `tapIndex` 的原始 HTML 轉換。

### 8.2 Client Modules：瀏覽器端的插件表

`dsh-client-modules`（`docs/subsystems/client-modules.md`）掃描 Host Loader 的 entry，凡 `package.json` 宣告 `dsh.client` 並 export `./client` bundle 的 package 都加入表中，組成注入到 `window.__DSH_BOOT__` 的 `WebBootGraph`：

- `entries`（依 module graph 順序，含 `inject` 邊與 `immediately` 預取標記）與 `batches`（bootstrap / application 兩個排程階段）。
- Bundle 以 combo script `GET /plugins/??a/client.js,b/client.js&rev=…` 提供，每個 URL ≤ 3 KiB；未知或過期的 revision 回 404，避免 SPA fallback 把 HTML 當 JS 回傳。
- 掃描是逐 package 增量的，沒有全量重掃；啟用時壞掉的 package 讓 fiber 大聲失敗，穩態時只警告、不連累其他 package。
- `release` 不同時，頁面等待重新載入，不套用新 graph。

### 8.3 Boot

`dsh-client-web`（`packages/client/web/README.md`）建立 lazy CommonJS 模組表、預取 `immediately` entry、掛上 vendored 的 Cordis Loader，並建立 graph 中所有 entry。**Cordis 的 service injection 決定啟用順序；module graph 只決定同步 import 能否 materialize**。整個 roster 穩定後，`ui-renderer` hydrate 無框架的 boot DOM，呼叫唯一的 `renderSlot('root')`。代價：第一個應用畫面要等所有 Client entry 就緒，沒有逐區塊 readiness 或 Suspense（`packages/client/ui-renderer/README.md` 的 Known Limitations）。

---

## 9. Client 端也是 Cordis 插件樹

瀏覽器 Client 與 Host 用同一套 Cordis 模型：feature 是插件，跨 package 行為走 injected service，跨 package UI 走 Slot。Feature 插件之間只能 `import type`，不能 runtime import 彼此的值（`docs/subsystems/web-client.md` 的 Package boundaries）。

### 9.1 Slots 與 ui-renderer

- `SlotMap` 是編譯期 registry（declaration merge）；runtime 宣告是擁有該渲染位置的元件上的 `children` 條目。宣告 child 才授權父 entry 呼叫 `renderSlot`，宣告者 dispose 時其 child slot 遞迴收合。插入別人的 slot 用 `ctx.slots.inject(key, cb)`，每次宣告生命週期各跑一次（`docs/subsystems/slots.md`）。
- 兩個獨立軸：cardinality（`single`、`list`、`keyed`、`chain`）與 scope（`root`、`session-maybe`、`session`）。
- **元件永遠拿不到 `ctx`**。輸入只來自 owner props、標準 scope hooks（`useSession`、`useConversation`…）、宣告的 store、registration 的 `inject` factory（在 `apply` 閉包中把 service 投影成 callback 或 observable）。
- `ui-renderer` 是**唯一**以 `useSyncExternalStore` 綁定 observable、擁有 React context 的地方；model 物件本身不帶 React hook。

### 9.2 Conversation：Node Definition 與 renderer

`ui-conversation`（`docs/subsystems/conversation.md`）位於 Session 事件視窗與畫面之間。每個 Session 一個 `ConversationNodeAssembler`：

| 概念 | 擁有者 | 作用 |
|---|---|---|
| Event Definition（`ConversationNodeDefinition`） | 業務 package | `match(event)` 只抽出 `(kind, id)` 與角色；`start`/`update` fold 決定性 State；`buildViewNode` 產生 target 專屬的 node |
| Context | 引擎 | 某 `(kind, id)` 的有序 Match 與目前 State；只有 update 時保持 pending 直到 start 被載入 |
| Location | 引擎 | 由 durable 邊界事件推出的 Session/Turn/Step 座標；Definition 可發布 Turn/Step data |
| View Definition | target package（`ui-chat`、`ui-trajectory`） | 每個 Session 一個增量 builder，擁有最終 snapshot 型別 |
| Group Definition | 業務 package | 從 node 推導 root 引用與 group snapshot |

規則：每個貢獻同一 node 的事件都必須帶穩定 id，**不能把更新歸給「最近一個未完成的」Context**；delta 依 log `seq` 重播必須是決定性的。新增 Chat node＝註冊一個 Definition 加上 `conversation.chat.node` keyed slot 的 renderer；renderer 只讀 `node.data` 與受限的 Location hook，不掃描事件視窗。驗證義務要求 replace、prepend、append 三條路徑得到相同結果，append 路徑對每個事件只做 `D` 次 match 與常數時間的 Context 查找。

### 9.3 Client Resources

`ctx.resources`（`docs/subsystems/client-resources.md`）以 `dsh-resource://<type>/…` 位址把任意內容變成 live 資料：擁有某 protocol 的 package 註冊一個 provider（回傳 `RemoteResult` frame 的 stream），元件以 `useResource(address)` 讀取，不 import 擁有者的 runtime。第一個持有者開 stream，最後一個釋放時中止。

---

## 10. 其他外殼

### 10.1 Desktop：包住同一個 Web 應用

Electron 以 RunAsNode 啟動私有 Desktop Host；Host 呼叫共用的 `runProfile`，profile 為 `desktop`，參數 `--no-open --host 127.0.0.1 --port 0`（`apps/desktop-host/src/index.ts`）。視窗立即載入 `dsh-app://app/` 上打包好的 Web 資源，等 boot injection 到達才在同一份文件中啟動 Client 插件；Electron 把應用 HTTP 請求轉送到已認證的 Web Host，WebSocket 只在自有視窗附上憑證。Node IPC 只傳 readiness、boot injection、致命錯誤與 shutdown。

取捨（`.agents/notes/implemented/architecture/2026-09-10-desktop-web-wrapper.md`）：較早的設計用 framed byte pipe 做 portless 傳輸，避免監聽 port 與 Base64 膨脹；後來**放棄 portless 保證**，改由既有 Web 實作負責服務與認證，因為另一套後端組合與 carrier 讓每個 Web route、reload 行為、認證變更都需要 Desktop 版本或明確省略。Electron 只保留視窗、選單、原生目錄選擇、啟動失敗的原生復原與更新。

### 10.2 SDK：stdio JSON-RPC

`dsh-sdk-protocol` 定義 NDJSON 上的 JSON-RPC 2.0；`dsh-sdk-jsonrpc-server` 是掛在 Loader 樹中的 `jsonrpc` 插件（`packages/sdk/server/README.md`）：

| 方向 | 方法 |
|---|---|
| client → server | `initialize`、`session/prompt`、`session/resume`、`session/wait`、`session/working-directory/get`、`session/working-directory/set`、`shutdown` |
| server → client（request，opt-in） | `approval/request`、`user-question/ask` |
| server → client（notification） | `session.event`（所有 session、不過濾）、`session.status`、`subagent.started`、`subagent.finished`、`user-question.cancelled` |

- `initialize` 是 runtime 就緒邊界：等整棵插件樹穩定（例如初始 MCP 工具探索完成）才回覆。
- `session/prompt` 只回傳 durable enqueue receipt（`{ messageId }`），**不把 assistant 訊息或 `turn/end` 綁定到某個 prompt**；結果由 `session.event` 串流。
- stdout 只能有協定 frame，組合中不得有 stdout logger。
- Approval bridge 依 `agents.isOwnedBy()` 的 runtime 擁有關係，而非持久化的 `parentSession`；無效回應、transport 遺失一律 fail-closed。

TS 的 `dsh-sdk-client` 與 Python SDK 都以子 process 啟動同版本的 `dsh`（Python 透過平台 runtime wheel，不需系統 Node），預設 `--profile sdk`，最小範例選 `sdk-minimal`；Python 版必須明確給 Harness home，不偷讀 `~/.dsh`（`docs/user/guide/python-sdk.md`）。自訂組合只能用 profile 加有序 patch，不能直接傳一棵完整的 Cordis 樹。

### 10.3 ACP：只給自動化的標準協定

`dsh-acp`（`packages/acp/acp/README.md`）刻意只暴露標準 ACP v1 加上 `session/list`、`session/resume`、`session/close`；不提供 DSH 專屬的呈現資料、plan、terminal、elicitation、fork。`authenticate` 直接成功——ACP client 被視為可信任的 controller（可指定 stdio MCP 命令與環境）。三個設計承諾：只送 committed 的語意更新（不送原始 provider delta 或重試）、`initialize` 只宣稱真正掛載的能力、**quiescence before settlement**：prompt 與 close 等到 admission、Agent 活動、更新送出、子孫、持久化都到達終態才結算。

### 10.4 Headless：沒有伺服器的直接 driver

`dsh-headless` 不開 port，直接在核心 API 上驅動一個 Agent：等整個應用載入、驗證權限 preset 與核准政策後才讀 stdin、送出任務、等子工作並確認 parent 仍閒置且 Session seq 未變，再 flush 並把自己擁有的事件區間（`firstSeq` 起）fold 成最終文字與結束原因。最後一個 `turn/end` 為完成才 exit 0（`packages/bundle/headless/README.md`）。它在本地訂閱 `agent/assistant-stream`，把 reasoning delta 印到 stderr。

---

## 11. Telemetry

三條管道彼此獨立，**都不進入模型請求**：

| 元件 | 角色 | 關鍵設計 |
|---|---|---|
| `session-telemetry`（`ctx.sessionTelemetry`，抽象 seam） | 把 durable Session 日誌 1:1 鏡像成 `SessionTelemetryRecord`（`ledger` channel），另有 `ops` channel 的 `agent-error`、`shutdown` | `emit()` 必須是非阻塞 enqueue（在 `session/event` 熱路徑上同步呼叫）；不收 `agent/assistant-stream`；盡力而為，接收端以 `(session.id, session.format_version, event.seq)` 去重；`sharing` 揭露 `full`/`feedback-only`/`disabled` |
| `session-telemetry/record` waterfall | 遮蔽規則 | Seam 本身**不附任何規則**；listener 疊加改寫 `next()` 的結果；listener throw 時該筆 fail-closed 被扣留；只改匯出的副本，不改日誌 |
| `session-telemetry-otel` | 回饋 backend | on-demand capture，需要使用者新的明確回饋才釋出完整前綴；每請求 4,000,000 bytes 上限 |
| `otel`（`ctx.otel`） | 共用 transport 工廠 | `createEventReporter` / `createSessionLogReporter` 各自獨立，不共用 queue 或 request；掛載本身不建立任何連線或身分 |
| `product-telemetry-otel` | 產品分析 | 只送消費者明確選定的事件與欄位，不自動收集 Session 資料；只有 Desktop 的分析消費者使用，一般 Web 不收集；`ctx.productAnalytics` 以 `@Remote report()` 接收 Client 事件 |

---

## 12. 關鍵不變量與取捨（摘要）

1. **契約屬於業務 Service**：沒有中央 API 表；Client 只看得到被組合層明確 mount 的 `@Remote` 方法。
2. **分層擁有權**：Connection 擁有 transport、rpcId、信任、generation；Gateway 擁有 Remote 資料協定、dispatch、stream；業務擁有語意。Session 事件串流、分頁、projection 等資料協定**不得偽裝成 Remote 方法**（`docs/api-gateway.md` 的 Boundaries）。
3. **身分由 Host 指定、決策在 lookup 之前**：principal 永不來自 wire；被拒的呼叫不喚醒 Agent。
4. **增量先於 baseline**：listener 掛好才送 ready，follow 先於 page，baseline 只能原子取代、不與舊值混合。
5. **durable 與 live 分離**：live frame 是 process-local 的，只有 session follow 遠端轉送；重連與分頁都從 durable 日誌加 active attempt baseline 重現同一畫面。
6. **一條應用程式路徑**：Desktop、SDK、ACP、headless 都是同一 runtime 的 profile；為此 Desktop 放棄了 portless 傳輸。
7. **元件不碰 `ctx`**：React 整合集中在 `ui-renderer`；資料進元件只走 slot 輸入。

---

## 對照本框架

- **對外 I/O 的歸屬**：dsh 把 HTTP、WebSocket、RPC 契約生成、認證都做成 repo 內的一級子系統；本框架在第 10 章明列「UI、多租戶、對外 I/O 屬於應用層」、「Host / Session 生命週期」不做，`examples/<app>` 各自在單一 `main.go` 組合。這是產品與函式庫的定位差異，不應把 Typert 式的 codegen RPC 搬進 Kernel 或 `extension/`；應用若需要型別化 RPC，用 Go 生態的既有方案即可。
- **live 與 durable 的分工一致**：dsh 的 `agent/assistant-stream` 是 process-local、durable 結算內嵌完整 compact stream；本框架的 Observer 事件可能遺失，`extension/live` 合併 delta、狀態只在記憶體，重連的 client「先從 Store 讀對話，再接即時事件」（6.4、9.6）。dsh 額外處理了兩者交界的競態：先掛 listener 再送 ready、baseline 記切點並抑制切點前的 frame、durable 結算暫存到對應 end。本框架 9.6 沒有規定這個交界，`extension/live` 的使用者可借鑑「以 Step ID 作為 live 開始的切點」的做法，在應用層避免重複或漏接（設計建議，非現有 API）。
- **人類互動的耐久性不同**：dsh 把 `approval/request`、`user-questions/request` 做成轉發給 owner Client 的 live waterfall，pending 項目在重連後重播；本框架以 `Suspend` 寫入 Path，應用程式再 `Resume`（9.3、9.7），重啟後仍可從 Store 找到待答項目。本框架的做法在 crash recovery 上較強，dsh 的做法即時性較好；不建議為此新增 hook 點。
- **授權位置**：dsh 在 Gateway 集中決策（`remote-access` RBAC，principal 在 Peer 建立時固定、決策先於 lookup）；本框架原則是「授權應在真正執行副作用的服務上做」、「Command 的授權由應用程式在呼叫 `Do` 前檢查」（第 10 章）。dsh 的兩條規則與本框架相容、值得應用層採用：身分不得來自 wire 資料；以及把發起者記進 durable 的 user message source，讓後續檢查知道誰發起每個 turn。若要在本框架做，應放進既有 Step 的資料而非新增 Step Kind。
- **Client 恢復語意依 domain 而定**：dsh 明確拒絕通用 `resync()`，各 model 以 baseline、cursor 或 query 各自定義恢復方式；這與本框架「每次 `Open` 從 Path 重建」（原則 3、7）同一精神——可恢復的狀態必須能由 durable 資料推出，live 通道只負責增量。
- **多外殼共用一個 runtime**：dsh 的 Desktop、SDK、ACP、headless 都是同一棵插件樹的 profile，SDK 的 `session/prompt` 只回 enqueue receipt，結果靠事件串流。本框架沒有 runtime process，同一組 `[]Extension` 由不同應用程式直接嵌入，自然沒有 profile/patch 這層；dsh 的 ACP「quiescence before settlement」（等子孫、事件送出、持久化都完成才回覆）可作為本框架應用層包裝外部協定時的完成判準。
- **Telemetry**：dsh 的 session-telemetry 以 1:1 鏡像 durable 日誌、接收端以 `(session, format_version, seq)` 去重，遮蔽規則以 waterfall 疊加且 throw 時 fail-closed；本框架的 `otelsession` 以 span 記錄模型與工具呼叫、`RecordContent` 預設關閉，需要耐久的對外事件由 Store 在同一交易寫入 outbox（6.4、9.6）。兩者都把遙測與 Path/日誌分開、不影響恢復；dsh「seam 本身不附任何遮蔽規則，匯出多乾淨取決於部署掛了哪些規則」的明說值得在本框架的文件中同樣寫清楚。
