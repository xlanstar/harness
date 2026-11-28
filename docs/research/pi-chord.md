# Pi：Chord 類型化 host runtime

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

`@earendil-works/chord`（package 版本 1.4.0）是 Pi monorepo 裡的「類型化 host runtime」：把應用程式拆成住在多個 process（server、per-session worker、瀏覽器分頁）裡的 **object**，以 typed contract 跨 process 呼叫、以 JSON delta 複製 state，並且在不重啟 process 的情況下 **hot reload** plugin 程式碼。它不是 agent loop，而是承載 agent（pi-durable harness）的應用層 runtime，服務 Pi Mobile（p2）與其後繼 p3。

本文分兩代描述：

| 世代 | 位置 | 狀態 | 規格 |
|---|---|---|---|
| v1（「frozen kernel」） | `packages/chord/src/*.ts`，export `@earendil-works/chord` | 已發佈，p2 在用 | `docs/spec.md`、`docs/guide.md`、`docs/tutorial.md` |
| v2 | `packages/chord/src/next/`，export `@earendil-works/chord/next`（experimental） | 依 slice 建造中：1–6b、8 已 commit；7a/7b（reload）、9（telemetry）未完成 | `docs/next/design.md`（唯一現行規則）、`decisions.md`（決策紀錄）、`slices.md`、`slice-*.md` |

`docs/next/explainer/`（2026-10-20 的導讀書）以敘事方式教 v2，但部分用語落後於 `design.md`（仍寫 `input`／`placement`／`lifetime: "host"`，`21-epilogue.md` 自己列了「sources disagree」清單）。本文以 `design.md`（2026-10-29）為準，explainer 只取動機與比較。

---

## 1. 動機：多 process 中的 objects 與 hot reload

**問題**（`explainer/src/00-front.md` 序章）：Mario 在手機上透過 Radius relay 連回家裡筆電的 session S1，agent 已跑了二十分鐘、正在 `bash` 跑測試；同事 Ann 在自己的瀏覽器唯讀旁觀。Mario 改了 notes plugin 的一行排序並按下 **Reload**。期望：兩個畫面的 notes 都換成新排序、測試繼續跑、agent 的 turn 不中斷、Ann 不看到錯誤、沒有資料遺失、沒有 process 重啟。

**兩個直覺解法都失敗**：

- **重啟 process**：pi-durable 能接續 turn，但測試程序、終端機、所有連線都沒了。
- **前端式 module hot swap**：舊程式碼仍活在 closure、timer、listener、socket 裡；舊 sort function 在某個被存起來的 callback 裡繼續跑，舊 file watcher 沒被關，兩版 plugin 無序地寫同一份資料。

**解法**：嚴格要求「每一份 state、每一個 OS handle、每一段執行中的工作，都**恰好有一個 owner——object**；object 只**宣告**它需要什麼」。因為 Chord 知道 object 擁有的每個 timer、watcher、transaction、reference，它就能在保留資料的情況下換掉 object 的程式碼，只重啟碰到 OS 的部分，並替 plugin 作者處理分頁↔server↔worker 之間的路由。

`design.md` §1 的十條原則可濃縮為：

| 原則 | 意義 |
|---|---|
| Reload without restarts | plugin 新程式在執行中接手；只有 base code（Chord、app runtime）變更才重啟 host；reload 永遠是顯式動作，不是存檔觸發 |
| Ownership | 每件事屬於最小的那個 owner object；別人只能透過它的 method／state／registry |
| Factories declare, Chord activates | factory 同步、只宣告；activation 由 Chord 執行 |
| Natives only in objects | OS 層的值只能由 object 開關 |
| Errors look like disconnects | 沒有 request-id 框架；失敗的 call 與斷線同等處理，reference 自己重新 hold |
| Tagged unions, always | 所有 state、result 以 `kind` 區分 |
| Portable kernel | host = 邏輯身分 + incarnation；值是 JSON + bytes；Node 優先，保留 Cloudflare Durable Objects 的可能 |
| Context last | `self.tx(fn, ctx)`、`handle.change(key, fn, ctx)` |
| Aligned with Durable | 與 pi-durable 解同一問題時用同一套規則（§13） |

---

## 2. 整體形狀：hosts、links、roles

```
client client client      瀏覽器分頁、TUI：不可定址，只能 serve local type
   └──────┼──────┘          WebSocket
        server            恰好一個，可定址：Server()
   ┌──────┼──────┐          IPC（fork, serialization: "advanced"）
worker worker worker      可定址：Session({ id })，由 app 依需求啟動
```

| 角色 | 可定址 | principal 來源 | 生命週期 |
|---|---|---|---|
| client | 否 | link 的認證結果 | 自己連進來 |
| server | 是，唯一 | 自己宣告 | 一直在跑 |
| worker | 是，多個 | parent 蓋章 | app 在 `route.resolve` 中依需求 fork |

- **Host kind 與 address**（`design.md` §3）：`hostKind("session", { id: str() })` 宣告一類可定址 host；`Session({ id: "S1" })` 是一個 address（`{ kind, params, key }`）。app 程式碼中沒有 host 名稱字串。每個 `remote` contract 必須有 `hostAddress: (params) => Address`，**由 caller 計算** address 放進 `hold`，relay 只依 address 路由、不需理解 contract；**provider 再算一次**，不屬於自己就以 `invalid/host_address` 拒絕。
- **Chord 不做的事**：啟動 process、start message、認證、keep-alive 決策都是 app code。kernel 沒有 `listen`；每個 entry point（loopback WS、Radius relay、DO edge、memory）自行認證後呼叫 `accept`。Chord 只提供 `host.activity`（`{ references, calls, jobs, lingering }`）讓 supervisor 判斷 idle。
- **Route**：`server.route(Session, { authorize, resolve })`；`authorize(principal, address)` 在任何東西啟動前執行，`resolve` 每個 address 同時只跑一次，失敗或 link 斷掉時以 per-address backoff（1 s → 60 s）重新 resolve，所以只是觀看的分頁不需要使用者按任何東西就能恢復。
- **Incarnation**：每次 host 啟動由 Chord 產生 uuidv7，在 `hello` 交換；對方看到同一身分的新 incarnation，reference 就重新 hold。
- **Worker 先 connect 再 load（W6）**：`resolve` 回傳 link 時 worker 尚未 load 完；若 `resolve` 等 worker load，而 worker 的 facet 又持有 server type，就會死鎖。

---

## 3. Object 模型：type、identity、reference、生命週期

### 3.1 兩種 object type

| | `remote` | `local` |
|---|---|---|
| 可達範圍 | 任何 host，跨 link | 只有自己的 host |
| identity | (type, params, principal key) | (type, params) |
| principal／variant | 有；factory 依 principal 選 variant | 無；handler 以 host principal 執行 |
| factory | `(params, principal, self) => { variant, members }` | `(params, self) => members` |
| members | JSON state + method（JSON + bytes） | plain-data state 與 method；不允許 `opaque` 或 callback |

- **params** 是扁平、全部必填的 scalar record（`str()`、`int()`、`bool()`、`oneOf()`），沒有 default、optional、巢狀；identity key 是依宣告順序 escape 後以 `|` 串接。v1 的 input 允許 default 並以「省略等於預設值的欄位」做 canonical JSON，改 default 就得換 type 名稱——v2 直接取消 default 消除這個陷阱。
- **生命週期由 kind + params 推出**（無 `lifetime` 選項）：params 為空的 `local` type = host lifetime（host 啟動時建立、不因 reference 數結束，可持久化資料、可 contribute registry）；其他都是「有人 reference 才活」，`linger` 可讓它在最後一個 reference 釋放後多留一會。
- **Method 回傳資料、不回傳 object**：object 以 address 交出，接收方自己 `ctx.get`。**method 參數不能是 callback**：行為走 registry、多步驟工作走 job、輸入走 flow。

### 3.2 生命週期與 activation

```mermaid
stateDiagram-v2
  [*] --> activating: 第一個 get
  activating --> live: factory→載入 documents→bind references 並等 hydrated→依序 open natives→檢查 members→derive→啟動 routines
  activating --> failed: transient（backoff）/ broken（等 trigger）
  failed --> activating: backoff 到期、ref.retry()、reload、retryOn
  live --> failed: owner 執行期失敗（migrate 失敗等）→ broken
  live --> ending: 最後 reference 釋放 + linger / revoke / close
  ending --> ended: 拒絕新 call → drain（closeTimeout）→ 反序關 natives → 釋放 references
```

- **Factory 是同步、純宣告**：`self.state`、`self.get`、`self.open`、`self.derive`、`self.on`/`onLive`、`self.job`、`self.contribute` 都只登記並回傳 handle；handle 在該 attempt 的整個壽命內有效。這是 reload 能「重跑 factory 但不重做副作用」的前提。
- **Gate**：activation 完成前的 call 在 gate 後排隊。
- **Seal fence**：每個 attempt 有 seal token；seal 之後透過舊 handle 發起的新工作在使用時被拒、進入 commit step 的 commit 被以 `released` 拒絕。讓「舊 attempt 的殘餘工作」不能寫進新 attempt 的狀態。
- **失敗分兩類**（Chord 依失敗位置判定）：`transient`（open 丟錯、reference 不可達）自動以 per-identity backoff 重試；`broken`（factory、derive、hydration、migrate 丟錯）只靠 trigger 重試。依賴失敗一律讓 dependent 成為 `transient`，並把依賴的 state 裝成自動 retry trigger（R18）——依賴一 live，dependent 立即重試，factory 作者完全不用寫。
- **Cycle**：同 host 沿 activating object 的等待邊偵測；跨 host 在 `hold` header 帶 activation chain（instance id，最多 32 個）。已知限制：兩邊同時開始時偵測不到，只能靠 `readyTimeout` + backoff。

### 3.3 Reference

| 位置 | API | 何時釋放 |
|---|---|---|
| factory | `self.get(Type, params)` | object 結束 |
| method handler | `await ctx.get(Type, params)` | handler settle |
| object 之外 | `host.get(...)`（live + hydrated 才 resolve）／`host.hold(...)`（立即回傳、永不 reject，給 UI） | `release()` |

reference 永遠不是 object 本身，而是 late-bound 的 claim；它跨斷線、重啟、reload 存活：

| 情況 | Call | 值 |
|---|---|---|
| link 斷線 | park 到重連 | 可讀（`loading`） |
| object 載入／重啟中 | park 到 live（上限 `readyTimeout`） | 可讀 |
| rollout 中 provider 版本不同 | park，有 deadline | 可讀 |
| object `failed` | 立即以 cause reject | `failed` 含 cause 與 `retryAt` |

已送出的 call 若 link 斷掉則以 `unavailable` 失敗、**不重送**（是否已執行未知）——這是「errors look like disconnects」：消費端像處理斷線一樣處理失敗，不建 request-id 框架。`ref.state` 是 `loading | live | failed | ended` 的 tagged watchable。

---

## 4. Principals、variants 與 revocation

- **Link 蓋章**：caller 自己的資料永遠不決定它是誰。`accept(link, { principal })` 指定此 link 上所有請求的 principal；`hold` 中的 `principal`／`incarnation` 欄位**只在 parent link 上被採信**（relay 會覆寫 client 送來的值）。往上是邊界：worker 往 server 的 hold 一律以 worker 身分執行，代表使用者時把使用者當資料傳。
- **Principal key**：`principalKey(p)` 決定 object identity，應包含連線來源與 grant revision，讓被撤銷的 grant 的 object 與新 grant 的 object 不同。principal 是 app 定義的 JSON 型別 `P`，Chord 不持久化 principal。
- **Variant 即授權視圖**：remote factory 依 principal 回傳 `{ variant: "editor" | "reader", members }`；同名 member 在各 variant 的種類與 method 簽名必須相同，state schema 可不同（用於遮蔽）。但「variant 不是完整的授權」：method 內仍要檢查。
- **Shared store + per-principal views**（§6 的核心 pattern）：

```
NoteStore {S1}          local：資料只存一份、以 host 身分行動、受信任
   ▲ self.get                ▲
Notes {S1} as owner     Notes {S1} as guest
 variant "editor"        variant "reader"：derive 出過濾後的視圖（同 variant 共用一次計算）
```

- **Revocation（v2）**：app 提供型別化函式 `revokedBy(p) => Revocation[]`（例如 `{ grant }`、`{ device }`、`{ session }`），`host.revoke(r)` 結束所有符合的 object、關閉 child link，並在 route link 上把 `revoke` 傳給 worker（每個 worker 跑自己的 `revokedBy`）。holder 收到 `gone` + `forbidden/revoked`。**沒有 re-stamping**：權限從 write 降為 read 就是撤銷舊 grant，client 重新認證。shared store 裡代某 principal 執行的工作，由 store 把 grant 存成資料、以 routine 對照 live grants 來收斂（接受中間的時間窗，R10）。v1 則是 `invalidatePrincipal(match)` 的欄位比對 + re-stamp，v2 明列為 rejected。

---

## 5. State：documents、store、watchables、derives

### 5.1 Documents 與 transaction

- `defineState(name, { schema, version, initial, migrate?, keyed?, persist?, checkpointWhen? })`；singleton 在 activation 時載入、`handle.value` 同步可讀；keyed 依需求載入，沒有 live key list（要 live 顯示的集合就是一個 singleton）。
- **只能在 `self.tx` 中以 `tx.draft` 寫**，規則照搬 Durable：drafts 在 transaction settle 時失效（R12），不能從 draft 帶出資料，要讀就在 commit 後讀 `handle.value`；transaction 內不做存在檢查（R13）；callback 內只能 `await tx.*`，不能呼叫其他 object、模型、網路（否則 hang）。
- **一個 object 一條 line**（per-object 序列化），沒有跨 owner 的 transaction。跨 owner 的不變量由**依賴方**以冪等 routine 從另一方的 state 收斂（例如 ports 的 forward store 監看 catalog，session archived 就關掉 forward），而不是「通知對方」這種會遺失的 call。
- **版本以 schema fingerprint 守門**：每筆 document record 存寫入時的 fingerprint；同 version 不同 fingerprint 就讓 object `broken`（「schema 改了沒 bump」），O(1)、常駐開啟。值本身在正式環境不對 schema 驗證，只有 `migrate` 結果與第一次 `initial()` 各驗一次（R8）。
- **持久化只允許在 params 為空的 `local` object（P3）**。理由：remote object 的 identity 含 principal key，持久資料會散落在不同存取路徑、重連後成為孤兒；params 改變也會孤立資料；共用 storage key 會讓兩個 object 兩條 line 寫同一 document。所以每個實體的資料是該 store 裡的 keyed document 或 table row。

### 5.2 Store（`docs/next/store/book.md`、`src/next/store/`）

每個 session 一個交易式 store（SQLite：Node、DO、未來 sqlite-wasm；測試用 `:memory:`，不手寫 memory backend）。內容：object 擁有的真實 table（扁平欄位、小型 query DSL、`put`/`update`/`delete`/`updateWhere`/`deleteWhere`）、documents engine（Durable 與 Chord 共用）、單一 commit queue（每個 commit 一個 seq）、可選的 outbox（同一 SQL transaction 寫入，供未來 Radius sync）、export/import。store 由 app 開關，host 不關它。錯誤語意照 Durable `Storage`：`COMMIT` 前失敗只 reject 該 commit；結果不明時 store 停止並回報 `storage_failed`，**Chord 永不結束 process**，由 app 決定。

### 5.3 Watchables 與 replicated state

v1 有 `replicatedState`／cell 家族；v2 刪除它，所有可觀察的東西統一成兩種：

| 介面 | 內容 | 可上 wire |
|---|---|---|
| `Watchable<T extends JsonValue>` | document、derive、reference member、`constant(v)`、Durable 的 view | 是（唯一可當 contract state member 的） |
| `NativeWatchable<T>` | `self.writable(initial)`、registry 的 composed value、`ref.state` | 否 |

watch listener 收到 tagged `WatchCall`：`{ kind: "value", value, ops, retired }` 或 `{ kind: "failed", error }`。**可恢復的失敗是一次 call，watch 不結束**；watch 只在 `stopped`／`aborted`／`ended`／`listener_error`／`failed`（終局）時結束。忙碌的 listener 會把期間的 commits 合併為一次 call：ops 經 `PendingOps` 依葉路徑摺疊，超過 10,000 個就換成整體替換 `[["r", value]]`——**慢的消費者拿到較粗的更新，但永遠不是過時的**。`Watch`／`WatchHandle` 原本是 Durable 的，搬進 Chord 後 Durable 反過來 import（`README.md`「Watches」）。

**發佈（W1）**：commit step 寫入、以 pointer swap adopt、標記 dirty；step 一結束同步 flush：依依賴順序重算被觀看的 derive、每條 link 每個 origin 編一則 `state` message、排入 watch callback。因此**一個 commit 對所有消費者都是原子的**，遠端也不會看到撕裂的 commit。flush 中重入 `self.tx`/`get`/`release` 會丟 `invalid/reentrant`。

### 5.4 Derives

`self.derive(sources, fn)`：同步純函式，結果以 Delta 的 `diffRevisions` 轉成 ops。成本陷阱：每次產生新物件的 derive 讓每個 commit 變成 O(值大小)。解法是 `mapShared(f)`，以元素 identity 快取，未變元素回傳同一物件，diff 只需 `===`。throwing derive 只讓自己那個 member 失敗並自我修復。

---

## 6. 長壽行為的宣告形式：natives、routines、jobs、flows

原則：**任何長壽的東西都有宣告形式，除此之外不得持有 timer 或 callback**。

| 形式 | 用途 | Reload 時 | 來源 |
|---|---|---|---|
| native `self.open(open, close)` | socket、watcher、process、sandbox | object 重啟：drain → close（reason `reload`）→ 重跑 factory → reopen | §13 |
| routine `self.on(source, fn)` | 對某值做冪等收斂（先收目前值，再收每次變更） | 舊 routine 的 ctx abort，等舊 call 結束後新 routine 才開始（per-object handover） | §14 |
| routine `self.onLive(fn)` | object live 後跑一次的迴圈（`sleep(ms, ctx)`） | 同上 | §14 |
| job `self.job(Job, { run, finish })` | call 啟動、比 call 長壽的工作 | 舊 run 跑完舊程式，`finish` 用新程式 | §15 |
| flow | 執行中工作需要人的輸入 | 是 owner 的 state + method，自然存活 | §20 |

**Natives**：值在 attempt 期間不變（v1 的 `self.resource` 有 `version`/`deps`/`exclusive`/`replace`，v2 全刪）；要換就重啟 object。依宣告順序開、反序關；`close(value, reason, ctx)` 拿到 `reload | close | end`，可以選擇「背景 drain」（如 code mode sandbox：封住不收新 script，等執行中的跑完或 30 s 上限）或「經由 registry 交換」。為何不在 reload 間依名稱保留 native：native 沒有 line、transaction、schema，新舊程式會無檢查地交錯使用。

**Routines**：都是 reconciler——從目前值收斂、不寫「進行中」旗標、長工作就開 job。call 不重疊，丟錯就以 backoff 重呼並帶最新值。Chord 不替 routine 保存任何跨 reload 的狀態；要存活就寫進 document。

**Jobs（Durable 的三明治）**：

```
start(args, ctx, { key }) ─► 1. intent：一個 transaction 寫 run record（dedupe key、concurrency 檢查）
                               2. run(args, ctx)：任何副作用，ctx.state.change 回報進度（每次是一個 commit）
                               3. finish(outcome, tx)：現行程式碼的 transaction；同 commit 刪 run record、retire state document
```

`finish` 丟錯就 backoff 重試，連續 5 次為 `blocked { finish_failed }`；`abort(id)` 只是請求，由 `run` 決定結果。`persist: { resume: "rerun" | "abandon" }` 必填無預設，crash 後重跑或以 `aborted/restart` 結束；restart limit 5 次（對齊 Durable task）。job 以 count（非 reference）讓 object 存活。拒絕「job 即 object」：會多出第三種生命週期、兩個 principal 要兩個 object、`finish` 跨 owner。

**Flows**（`explainer/src/12-flows.md`）：直覺做法是長時間 hold 的 `step()` call，但斷線會讓 caller 分不清是否漏了一步。改為 owner 把 flow 當 **state**（`running { step } | done | failed | cancelled`）並提供 `answer({ id, step, value })`；過期或重複的答案被拒。CLI、測試、agent tool 用通用的 `steps()` helper 讀同一份 state，不另開協定。**Questions service** 是同一思路的 shared store（`ask`／`answer`、`first`/`quorum`/`all` policy、依 `key` 重新附著），用於工具審批與 agent 問在場所有人。

---

## 7. Facet 與 Registries

- **Facet** = 一個 plugin 對某種 host 的宣告：`host.serve(...)`、`self.contribute(...)`；**不得**開 native、持 document、跑 routine 或 job（C16）——plugin 的一切執行期行為都透過 object，因此 facet 在 `load` 之後不會失敗。`defineFacet` 由 base code 綁定 app 的 `P`。
- **Registry**（§17）= owner 的擴充點：每個 contributor（facet 或 host-lifetime object）對每個 registry 至多一個 contribution；table 是不可變、**依 plugin 名稱排序**的 `(contributor, value)` 清單——刻意「確定但無意義」，有意義的順序由 owner 的 `compose(table, { report })` 決定。`compose` 是純函式、在 table 變動時重算、永遠交出內建 fallback 的值、以 `report` 回報衝突；丟錯則保留上一個好的組合。
- **為何不是 staging 時的衝突檢查**：contribution 可能是動態的（native 開了才知道、或執行中變化，例如 MCP 的工具清單以 `self.writable` contribute），staging 不可能檢查完整。
- 版本：contribution 帶它編譯時的 registry version，舊的由定義者的 `accepts` 轉換，對不上的被排除並回報，其 plugin 照常運作。use site 必須 catch 每個 entry 的錯誤並繼續（contribution 是不受信任的程式碼）。
- **Optional dependency 就是 registry**：radius 不 reference ports；ports 把 forward contribute 到 `radius.forwards`，沒裝 ports 時 table 為空。

---

## 8. Agent 整合：pi-durable 在 Chord 裡（`explainer/src/14-agent.md`、`design.md` §24）

```
worker host (Session { id })
 ├─ core facet（base code，不參與 plugin reload）
 │   ├─ SessionInfo（local、空 params、constant start data）
 │   └─ Harness（local、空 params → host lifetime）
 │        self.open → DurableHarness.open(StoreStorage(store), {
 │            models:   () => HarnessModels registry 現值,      ← models plugin contribute
 │            env:      (t) => HarnessEnvironments 現值(t),     ← envs plugin contribute
 │            registry: registryReader(HarnessExtensions) })    ← 各 plugin 的 Durable Extension（tools/hooks/sections）
 └─ plugin facets：notes、code mode …
```

- **Harness 是普通 object**：host lifetime（沒人 hold 也要跑，因為 Durable task 會繼續）、住在 core facet（plugin reload 不會重啟它）。Durable 以 scheduling 暫停狀態開啟；`load` 結束（start barrier：所有 facet 與 host-lifetime object 都 live 或 failed，registry 已含所有 contribution）後 base code 呼叫 `harness.resume()`。
- **缺什麼就在使用處顯示**：缺工具→該 call 得到模型看得到的錯誤結果；缺模型→generation 回報 "model unavailable" 並等待；缺 task 定義→`missing_task` blocked。
- **Reload 與執行中的 turn**：registry 每次使用時才讀；Durable 每個 task phase pin 一份 registry snapshot，所以執行中的 tool call 用舊程式跑完，下個 phase 用新的；models reload 後下一次請求用新 runtime，串流中的跑完舊的。
- **Tool 呼叫 Chord**：Durable 的 tool 拿到 `ToolExecutionApi` 與 Durable `Context`，不是 Chord `ctx`（Q6）。core 把 host 放進 harness 的 base context（`ChordHostKey`），helper `chord(fn, context)` = `host.root(fn, context)` 開一個 call scope（host principal、attribution 當資料、`fn` settle 時釋放 reference）。不包裝 tool、沒有 app 專屬 `defineTool`。
- **需要人的 tool**：client 不可定址，tool 不能呼叫使用者分頁；改走 Questions service。審批 hook 以 `api.memo("approval")` 記錄決定，crash 後 Durable 重跑 execute 時不再詢問；link 抖動不等於拒絕，要重試。
- **資料分工**：transcript 綁定的資料（entries、會隨對話 fork／rewind 的 document）在 Durable；app 狀態（session 清單、notes、草稿、grants、設定）在 Chord documents。v2 中兩者共用同一個 store（Durable 的 `StoreStorage` 在 `packages/durable/src/storage/store/`，import `@earendil-works/chord/next`），以 owner 名稱各自 claim namespace。
- **Durable view 當 Chord 來源**：Durable 在 `adopt` 內同步呼叫 `observeConversation`／`observeTaskGraph`／`observeDoc`，Chord 的 `self.follow(attach)` 把它接成 watchable，讓 derive 與 Durable view 在同一 commit 一起送出。

---

## 9. Reload 與 rollout（§21；v2 尚在 slice 7b）

**單一 host 的四步**：

```
1. load     匯入新 bundle；import／syntax error → reject
2. staging  facet setup 與每個 live object 的新 factory 以 recording self 執行（只宣告、不啟動）；任何 throw → reject
3. commit   host 原子地切到新程式碼
4. after    逐 object：pure object 原地換、native object 重啟
```

- **Rollback 以 host 為單位、全有或全無**：host 永遠完整處於 revision R 或 R−1。執行期狀態（registry 衝突、open 失敗、migration）不構成 rollback 理由，之後的錯誤只留在單一 object。沒有 factory trial、沒有 migrate dry run、staging 不檢查 consumer contract：不相容的 consumer 在 bind 時拿到 `contract_mismatch`。
- **Pure object**（沒有 `self.open`）原地交換：新 method 與 derive 接手，documents、references、jobs 保留，routine 經 handover 重啟；**執行中的 call 以舊程式碼和舊 handle 跑完**（transaction 照常 commit）。例外 R15：reload 提升了某 document 的 version，舊程式碼碰到它就丟錯、資料不動、該 call 失敗一次。
- **Native object** 重啟：新 call park、執行中的 drain（`closeTimeout`）、natives 以 `reload` 關閉、factory 重跑、natives 重開；documents 保留。成本在實務上很低（harness 是 core、PTY 在獨立 terminal host、model runtime 毫秒級重建），只有擁有 SSH 連線或 relay socket 的 plugin 會痛。
- **跨 host rollout**：revision = (server incarnation, sequence)，指名完整程式碼集合與 digest；順序 server → workers → clients；host 回報 `installed`／`installed_failed`／`rejected`。不匹配時：provider 領先或安裝中→`updating`（值可讀、call park）；provider rejected→立即失敗；同 revision→`contract_mismatch` 終局。**沒有跨 host transaction、沒有投票**。
- **Loader D**：每個 surface 一個 base bundle + 每個 facet 一個 script，舊世代由 GC 回收（v1 用 cache-busting `import()`，舊 module 永遠不釋放，`spec.md` 列為 `TODO(loader)`）。dev loop：watcher 只標記 dirty，從不自動套用。

---

## 10. Contracts 與版本（§5、§27、`src/next/contracts/README.md`）

| 介面 | 版本機制 | 變更時 |
|---|---|---|
| object type | `version` + contract fingerprint | **任何**變更都 bump；`evolve` + `checkAccepts` 提供舊版映射，否則 `contract_mismatch` |
| registry | `version` | contribution 的 `accepts` adapter |
| document | `version` + schema fingerprint | 純函式 `migrate`，存取時執行 |
| job | `version` | `accepts` 把舊 args/result 往前映射；沒有就 `blocked { version }` |
| native | 無 | reload 時 object 重啟 |
| link protocol | protocol version | 互相拒絕，host 一起更新 |

- **嚴格相容（R6）**：hold 只帶 consumer 的 version 與 fingerprint，不帶 description；version 相同且 fingerprint 相同、或 provider accepts 該版且 fingerprint 等於 provider 由自己的歷史算出的值，才 bind。v1 是「description 覆蓋檢查 + 加法變更免 bump」，v2 改為每次變更都 bump，以換取 wire 上不傳 description、判斷 O(1)。
- **歷史寫在程式碼**：`remote()`／`local()` 是 base，`evolve(prev, e => e.args(...).addState(...))` 逐版延續，每版在宣告時 materialize 並計算 fingerprint——舊 plugin 自帶的 v1 副本算出相同 fingerprint，不需 build step 或產生檔。
- **映射屬於 provider**（不在 contract 裡）：`checkAccepts` 在型別與 runtime 層都要求每個改變或刪除的 member 都有映射（state `(current) => old`、`args: old => current`、`result: current => old`、被刪 method 的 `{ call }` 或 `"refuse"`）。
- **驗證成本**：method arguments 在 provider 端以 compiled closed schema 驗證（「受信任的程式碼不等於型別檢查過的程式碼」：plugin bundle 不跑型別檢查）；results 與 state 不驗證；同 host 不複製值（immutable by convention）。

---

## 11. Wire 協定（§3 Links、§22）

**Link 只負責傳遞**：有序、雙向的 `Uint8Array` 通道（`memoryLinkPair`、`ipcLink`、`webSocketLink`，皆以結構型別描述，不依賴 Node 或 `ws`）。一條 link 物件同時有 consumer 端與「per origin 的 provider 端」。

| 類別 | Message kinds |
|---|---|
| 握手／心跳 | `hello`（protocol、incarnation、call window N）、`ping`/`pong` |
| reference | `hold`（type、version、fingerprint、params、address、principal?、incarnation?、chain?）、`release`、`retry`、`closed`（relay：下游 origin 結束） |
| state | `bound`（snapshot，一批）、`state`（每 commit 一則，各 hold 的 ops）、`ack`、`failed`、`loading`、`gone` |
| RPC | `call`（method 以 index 表示）、`abort`、`result`、`error` |
| 權限 | `revoke`（只在 parent link 上採信） |

- **Codec 可插拔**：預設 `binaryCodec`（kind byte、varint、length-prefixed string；串流一個 token 約 23 B，2,000 token 的回覆 46 KiB 對比 196 KiB），`textCodec` 供除錯。v1 是 JSON frame（`src/wire.ts`，`PROTOCOL_VERSION = 4`）；v2 目前 `PROTOCOL_VERSION = 1`，p3 上線前不 bump。
- **Parts 不透明**：params、args、value、snapshot、ops 是在 origin 編碼一次的 `Part`，只在擁有者處 parse；**relay 只改寫 envelope**（換 origin），不 parse、不重編碼。bytes 以 raw segment `{"$bytes": i}` 傳遞，從不 base64。
- **Flow control 以 ack 時鐘、per (link, origin)**：每個 origin 最多 K = 2 則未 ack 的 `bound`/`state`；滿了就把 ops 留在各 member 的 pending queue 摺疊，有空位時一次送出最新狀態。量測：只靠 `bufferedAmount` 上限時 state 落後 9.4 s，改用 ack 後 0.0 s。call window N = 256 per origin，超出的在 caller 端 FIFO 排隊，從不以「太多」拒絕。v1 是 256 KiB byte window + `pendingCap` reset；v2 明確拒絕 byte window、credit message、consumer 發起的 reset。
- **Relay per origin**：server 為每個下游 origin 編號，上游 provider 以 (link, origin, id) 分開記帳，一個慢分頁只會拖住自己的 origin；量測 60 s 停滯後追上耗時 0.38 s（改版前 24 s、三份完整 snapshot）。
- **其他**：unknown id 一律忽略（正常競態，例如 `result` 與 `abort` 交錯）；protocol error 關閉 link；heartbeat 15 s ping / 30 s close；每個 part 的大小上限（client WS 預設 wire 16 MiB、解壓後 64 MiB）；大於門檻的 JSON part 在 origin 壓縮一次，child link 拒收壓縮 part（防止 65 KB 膨脹成 64 MiB）。

---

## 12. v1 → v2：差異與演進

| 面向 | v1（`docs/spec.md`） | v2（`docs/next/design.md`） | 為何改 |
|---|---|---|---|
| reload 一致性 | root 帶 `codeVersion`，host 保留 current/previous（two-version rule），舊版 call 遇到退役版本得 `superseded`；跨 host prepare/vote/commit | per host 全有或全無；執行中的 call 以舊 handle 跑完；跨 host 只有 revision 與 `updating` park，無投票 | 程式碼版本在 call tree 中傳遞、2PC 的 commit 不持久化等已知缺陷（`spec.md` §12）；v2 rejected 清單含 "reload votes"、"version fences without transactions" |
| state | `self.state(name, schema, initial)` cell、`change`/`replace` | `defineState` documents + `self.tx` + store + 持久化 | 需要 transaction、持久化、版本與 migrate |
| OS 資源 | `self.resource({ version, deps, exclusive, open, close })`，可在 reload 間保留 | `self.open(open, close)`，值不變，reload 時 object 重啟 | 保留 resource 的規則（exclusive gate、candidate-owned）太複雜且新舊交錯無檢查 |
| 背景工作 | `self.task(fn)` | routines（`on`／`onLive`）+ jobs | 區分「常駐收斂」與「call 啟動、需要結果的工作」 |
| 生命週期 | `lifetime: "referenced" \| "host"` 選項 | 由 kind + params 推出 | rejected: "a `lifetime` option" |
| 放置 | `hostNamed(name)`／`hostFamily(prefix, key)`，host 名稱字串 | `hostKind` + `hostAddress(params)` 型別化 | app code 不再有字串與 prefix 解析 |
| local contract | 允許 `opaque` native、callback | 只允許 plain data，native 經 registry | 不可序列化的東西無法跨 reload／跨 host 推理 |
| 相容性 | description 覆蓋 + 加法變更免 bump | 每次變更 bump + fingerprint + provider 映射 | wire 不帶 description，檢查 O(1) |
| 觀察 | `replicatedState`、cell `subscribe`/`events` | `Watchable`／`NativeWatchable` 單一 watch API（與 Durable 共用） | 一套 lifecycle、失敗是 call 而非結束 |
| 撤銷 | `invalidatePrincipal(match)` + re-stamp | `revokedBy` 型別化，無 re-stamp | 欄位比對易錯；權限變更即撤銷 |
| wire | JSON frame、byte window | binary codec、opaque parts、ack per origin | 量測：體積與 relay 下的延遲 |
| loader | cache-busting `import()`（洩漏） | loader D，GC 回收舊世代 | v1 的 `TODO(loader)` |

**建造方式的演進**（`slices.md`）：第一次 v2 由下而上分 11 層（L1–L11）建，結果下層猜測上層需求、長出沒人看得懂的泛用機制，L2 被整層刪除。改為 **vertical slice**：每個 slice 是某功能穿過所有層的最薄路徑，讓每個 API 從第一行就有真實 caller。每個 slice：一頁 spec → owner 核准 → 新的 subagent 建造 → 兩個 reviewer（Astra、Fable）審 → owner 審 diff → commit；延後的工作必須寫進 `slices.md` 的「Carry-over」，下個 slice 的 spec 必須全數涵蓋。每個 slice 還要加可執行範例（`test/next/examples/NN-topic.ts`）、熱路徑 benchmark，以及以 in-memory telemetry 斷言的 cost guard（例如「10 個 viewer 時對 500 KB document 附加一則 note：無 walk、無 copy、每個 hold part 在 origin 編碼一次、relay 零次」）。

---

## 13. 與 pi-durable 的關係

根目錄 `AGENTS.md` 的「Chord v2 Code Style」開頭即說：「The model is pi-durable's source.」——一個概念一個檔、tagged union、context 最後、cache 用 `WeakMap` 並附 GC 測試、不寫防禦性程式碼對付自己的模組。而 `design.md` §1 第 10 條把這擴大為語意層：

| 從 Durable 借來 | Chord v2 中的形式 |
|---|---|
| commit 序列：等 line → callback → prepare → storage batch → pointer swap adopt | §9 commit sequence，`store.commit(writes, adopt, ctx)` |
| `tx.doc` 規則（R12 draft 失效、R13 無存在檢查、callback 只 await `tx.*`） | `tx.draft`、`tx.retire` |
| `checkpointWhen`（base + deltas） | 持久化 document 必填 |
| watch handles、`PendingOps` | 直接搬進 Chord，Durable 反向 import |
| task 的 replay-safe／abandon、restart limit 5 | job `persist.resume: "rerun" \| "abandon"` |
| Storage 錯誤語意 | store 的 `storage_failed` 規則 |
| 依賴共用 | Durable import Chord 的 `context`、`delta`、`json`、`output`、`sqlite`，v2 也 import 同一份，`Context`/`Draft`/`JsonValue` 是同一型別 |

分工上，Durable 是「單一 session 的耐久 agent 執行引擎」，Chord 是「多 process、多 principal、可 reload 的應用 runtime」；Durable 透過 registries 取得模型、環境與 extension，Chord 透過 `chord(fn, context)` 與 `self.follow` 跟 Durable 互通，只有 plain data 跨界。

---

## 14. 與其他方案比較（`explainer/src/20a-compared.md`）

explainer 拿 **Cordis**（Koishi 的 plugin kernel）與建在其上的 **DeepSeek Harness（dsh）** 對比，兩者都解「plugin 在 agent 執行中來去」：

| | Cordis / dsh | Chord v2 |
|---|---|---|
| 單位 | 單一 context tree 中的 plugin 實例（fiber） | 每個 (type, params, principal) 一個 object，有 placement |
| 副作用 | 以 `ctx.effect` 等記在 fiber，unload 時 disposer **並行**執行，好壞取決於作者 | 透過 `self` 宣告，Chord 啟動與反序撤銷 |
| 依賴 | 字串 service 名稱；provider reload 會重啟所有 dependent | typed contract；reference 跨重啟 park 與恢復；optional dep = registry |
| 順序 | listener 依註冊順序，plugin reload 後跑到最後 | registry 依 plugin 名稱排序，順序由 `compose` 決定 |
| reload 保留什麼 | 舊實例整個 unwind，記憶體 state 與進行中工作消失 | pure object 原地換程式碼，documents 與 jobs 保留 |
| 跨 process／principal | 單 process + RPC 到自己的 client；無 principal 概念 | host tree、relay、principal、revocation |

結論（explainer 原意）：「factories declare, Chord activates」與 Cordis 的可逆 effect 是同一條規則的兩種形式；差別在 **reload 保留什麼**（Chord 刻意把 state 移出 closure，代價是 transaction、store、到處的版本）與 **觸及範圍**（跨 process 是模型的一部分）。注意這是「運作中的系統 vs. 設計」的比較，explainer 自己也聲明。

---

## 15. 設計取捨一覽

| 取捨 | 選擇 | 代價 |
|---|---|---|
| 正確性 vs 機制量 | 所有長壽事物都要宣告形式 | 學習曲線：documents、natives、routines、jobs、flows、registries 六種概念 |
| 失敗模型 | 失敗像斷線、無 request id、不重送 | 消費端要容忍「不知道有沒有執行」 |
| 驗證位置 | 只在 provider 驗 arguments，results/state 不驗 | 依賴「immutable by convention」與 schema fingerprint |
| 順序 | 依 plugin 名稱、由 owner compose | owner 必須寫 compose |
| 持久化位置 | 只在 params 為空的 local object | 每個實體資料要用 key 存在 store 裡 |
| reload 粒度 | per host 全有或全無，per object 執行期失敗 | 不能只 rollback 單一 plugin |
| 未決 | flow 住哪、project plugin、DO profile、rollout timeout（§26） | — |

---

## 對照本框架

- **範圍完全不同**：Chord 是承載 agent 的分散式 object runtime；本框架 Kernel（`agent` + `session`）只跑 Agent Loop，第 10 章明列「不做 Host / Session 生命週期：狀態都在 Store，`Open` 很便宜，長壽資源由應用程式持有」，跨 process、principal、revocation、hot reload 全屬應用層。本框架參考的是 pi 的 `AgentLoopConfig`／`AgentSession`／`ExtensionAPI`／session-format／compaction，**沒有從 Chord 借任何東西**；兩者可視為不同層次的答案。
- **共同的「宣告而不執行」**：Chord 的同步 factory 只宣告、Chord 執行 activation；本框架 `Extension.Install` 只註冊、不做 I/O，Kernel 決定何時呼叫 hook。兩者都靠「runtime 知道所有掛勾」來保證可重建——Chord 用於 reload，本框架用於從 Path 重建（每次 `Open` 重新組裝）。
- **順序哲學相反**：本框架「組合順序就是註冊順序」；Chord 刻意依 plugin 名稱排序、由 owner 的 `compose` 決定有意義的順序，因為 hot reload 會改變註冊順序（Cordis 的教訓）。本框架的 `[]Extension` 由組合根靜態給定、沒有 reload，所以註冊順序穩定，這個選擇在本框架的前提下成立。
- **耐久工作的同一個三明治**：Chord job 的 intent → run → finish 與 `persist.resume: "rerun" | "abandon"`，對應本框架「先記錄再前進」的 `ToolStarted` 與 `ToolSpec.Replay`；兩者都源自 pi-durable 的 replay-safe／abandon 語意。本框架在 Step 層級實作，Chord 在 object 層級實作。
- **人類輸入都不用同步 callback**：Chord 以 flow／Questions service（state + `answer` method，斷線後重新 hold）取代長時間 hold 的 call；本框架以可恢復的 `Suspend`／`Resume` Gate 取代 pi 的 `ctx.ui.confirm`。共同結論：跨 process 的等待必須是可重讀的狀態，而不是一個會隨連線消失的 promise。
- **錯誤是資料、tagged union**：Chord「errors look like disconnects」+ 全面 `kind` tagged union，與本框架「錯誤是資料、Model 與 Tool 不得 panic」同調。
- **值得借鑑**：(1) document 的 **schema fingerprint**（同 version 不同 fingerprint 即失敗）可用於本框架 `Custom` Step 的 `Data`，偵測 Extension 改了格式卻沒升版；(2) Chord 的 **cost guard**——以 telemetry 計數斷言熱路徑「零複製、零 walk、每 part 編碼一次」，以及每個 cache 一個 GC 測試，可補強本框架 `CheckRecovery` 之外的效能不變量；(3) **vertical slice + Carry-over 清單** 的開發流程，對應本框架「新 Loop／Store 行為需要 `CheckRecovery` scenario」的紀律，可再加上「延後事項必須落在文件」的規則。
- 與 DeepSeek Harness 對照：dsh 的 Cordis 走「unwind 整個 plugin 再重載」（見 [deepseek-harness-cordis.md](deepseek-harness-cordis.md)），Chord 走「state 移出 closure、pure object 原地換」；本框架兩者都不做，以「每次 `Open` 從 Path 重建」繞開 hot reload 問題。
