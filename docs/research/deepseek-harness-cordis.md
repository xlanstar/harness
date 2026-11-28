# DeepSeek Harness：Cordis 插件模型

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

DeepSeek Harness（下稱 dsh）宣稱採用 **everything-is-a-plugin** 架構：模型 adapter、工具註冊表、session log，甚至 agent loop 本身都是插件，因此都可以從設定替換（`docs/architecture.md`）。撐起這個說法的是 Cordis。本文整理 Cordis 的元件分工、生命週期、事件語意、隔離機制、設定載入，以及 dsh 在它之上加的慣例與檢查。

---

## 1. 定位：vendored 的框架層

| 項目 | 內容 | 來源 |
|---|---|---|
| 上游 | `cordiverse/cordis` 4.0.0-rc.7，以及 loader、include、group、timer、hmr、logger-console 與 `cosmokit`、`schemastery` | `vendor/README.md` |
| 引入方式 | **以原始碼 vendor**，改名為 `@deepseek-ai/*`，以 `workspace:~` 引用 | `vendor/README.md`、`.agents/notes/archived/process/2026-06-11-vendor-cordis-as-source.md` |
| 為何 vendor | 上游還在 RC，而 agent loop 的正確性依賴 fiber 生命週期、effect 釋放與 waterfall dispatch 的確切行為；vendor 後可以在 repo 內修正框架 bug | 同上 note |
| 代價 | 手動同步；`vendor/README.md` 必須逐條記下所有本地修改（目前有 24 條），pre-commit 會擋下「改了 vendor 原始碼卻沒更新 manifest」的提交 | 同上 |

本地修改中，跟架構最相關的幾條：fiber 重入釋放的強化（§5、§10）、lazy config 解析（§9）、`disabled: !!js` 求值（§9）、volatile config（§5）、把 include 的 patch 演算法抽成純函式 `applyEntryPatches`，讓 `--dump-config` 不必重寫一份（見組合篇）。

**論文的說法**：README 指出 Cordis 的設計源自 *A Programming Paradigm for Spatiotemporal Composability*。repo 內沒有論文內容，以下對應是本文從 repo 文件歸納的詮釋，**不代表論文原意（未確認）**：

- **空間**：context 樹，加上 `isolate`、`intercept`、scope，決定「誰看得到哪個 service、哪個註冊」。
- **時間**：fiber 生命週期與 effect，決定「註冊存在多久、何時撤回」。

```
┌──────────────────────────────────────────────────────────────┐
│ dsh 插件（packages/**）：ctx.tools、ctx.llm、ctx.agents …       │
│   慣例：registrations are effects、@mode、ctx key 命名          │
├──────────────────────────────────────────────────────────────┤
│ dsh-hmr、dsh-app-boot（packages/boot/*）：重組、熱替換、啟動稽核 │
├──────────────────────────────────────────────────────────────┤
│ Loader / Include / Group（vendor/loader、include、group）       │
│   YAML entry 樹、!!js、patch、isolate realm                     │
├──────────────────────────────────────────────────────────────┤
│ Cordis core（vendor/cordis/src）                               │
│   Context · Reflect · Registry · Fiber · Events · Service       │
└──────────────────────────────────────────────────────────────┘
```

---

## 2. 核心元件與責任

| 元件 | 責任 | `ctx` 入口 | 原始碼 |
|---|---|---|---|
| `Context` | 依賴容器。它是 proxy：讀屬性時經過 service 解析器；`extend` / `isolate` / `intercept` 產生子 context，不改動父 context | `ctx.root`、`ctx.extend()` | `vendor/cordis/src/context.ts` |
| `ReflectService` | service 儲存區：`get`、`set`、`provide`、`accessor`、`mixin` | `ctx.reflect`，以 mixin 掛到 ctx 上 | `reflect.ts` |
| `RegistryService` | 載入插件、解析 `inject`；每個插件 callback 對應一個 `Plugin.Runtime`，底下可以有多個 fiber | `ctx.plugin`、`ctx.inject`、`ctx.registry` | `registry.ts` |
| `Fiber` | 「一次插件套用」的執行實體：狀態、已驗證的 config、effect 清單、子 fiber | `ctx.fiber`、`ctx.effect` | `fiber.ts` |
| `EventsService` | 型別化事件與五種 dispatch mode | `ctx.on/emit/parallel/serial/bail/waterfall` | `events.ts` |
| `Service` | 基底類別。子類別在建構時 `super(ctx, name)` 就註冊成 `ctx.<name>`，並隨 fiber 一起移除 | — | `service.ts` |
| Loader / Include / Group | 把 YAML entry 樹變成 fiber 樹；處理 `!!js`、patch、`isolate` | `ctx.loader` | `vendor/loader`、`include`、`group` |

值得注意的是**框架自己也建立在事件之上**：`internal/get`、`internal/set`、`internal/config`、`internal/update` 都是 waterfall（`docs/cordis-api/inherited.md`）。讀取 service、解析 config、套用 update 這些核心行為都可以被插件包住。app-boot 就是透過 `internal/update` 觀察 restart 的失敗（`packages/boot/app-boot/README.md`）。

---

## 3. 插件與 Service

### 3.1 三種插件形狀

| 形狀 | 寫法 | 用途 |
|---|---|---|
| 函式插件 | module 具名 export `name` / `inject` / `Config` / `apply` | 最常見 |
| 物件插件 | `{ name, apply(ctx, config) }` | 從程式碼掛載時使用 |
| 類別插件 | `Service` 子類別，用 `static inject` | 要對外提供 `ctx.<key>` 時 |

`packages/AGENTS.md` 規定：service 套件以 **default export** 匯出 service 類別；函式插件**只用具名 export、不得有 default**。原因是 Loader 的 `unwrapExports` 會優先取 `.default`。一旦多了 `export default apply`，namespace 上的 `inject` 就被丟掉，插件會在沒有任何注入的 fiber 裡執行。這件事在 ACP 上線時直接導致崩潰（`docs/postmortem/0001-acp-default-export-drops-inject.md`）。

### 3.2 `inject` 是持續的依賴，不只是啟動時檢查一次

- `inject` 列出的 service 全部就緒前，fiber 停在 `PENDING`，`apply` 不會執行。因此**載入順序由依賴決定，與 YAML 中的位置無關**；entry 之間是並行啟動的（`docs/cordis-tutorial/01-first-plugin.md`、`03-services.md`）。
- 執行中如果依賴的 service 消失（provider 卸載或被熱替換），所有依賴它的插件會**一起卸載**，等 service 回來後再重新載入。這樣 consumer 就不會握著一個已失效的 service 參考。
- 可有可無的依賴不寫進 `inject`，改在使用處 `ctx.get(name)`。repo 規定 `ctx.<name>` 只能用在已宣告的注入：property proxy 對拓樸很敏感，沒有 inject 卻讀屬性會丟出 `cannot get property "x" without inject`（`vendor/cordis/src/reflect.ts`、`packages/AGENTS.md`、postmortem 0001 的第二個根因）。
- `inject` 也可以寫成物件，每個 service 名稱對應一份 intercept config（§7.3）。

### 3.3 Service 的兩半

```ts
declare module '@deepseek-ai/cordis' {
  interface Context { greeter: GreeterService }       // 編譯期：讓 ctx.greeter 有型別
  interface Events  { 'stats/report'(n: string, c: number): void }
}
export class GreeterService extends Service {
  constructor(ctx: Context) { super(ctx, 'greeter') } // 執行期：註冊（本身就是 effect）
}
```

型別靠 declaration merging，執行期靠 `super(ctx, name)` 或 `ctx.provide()` 註冊，兩者各自獨立（`docs/cordis-tutorial/03-services.md`）。`ctx.provide()` 回傳 disposer；同一個 isolation scope 內重複 provide 會直接丟錯。

---

## 4. 可逆註冊：Effect

這是 Cordis 在「時間」維度上的核心承諾：**每一筆註冊都有對應的撤回**。

| 規則 | 說明 | 來源 |
|---|---|---|
| `ctx.effect(execute)` | `execute` 立即執行；產生的 disposer 會在呼叫回傳的 disposer 時，或 fiber 卸載時（以先發生者為準）**反序**執行。重複 dispose 不會有作用 | `docs/cordis-api/fiber.md` |
| Effect 的形狀 | 單一 disposer、Promise，或（async）iterable；generator 每 `yield` 一個 disposer 就收進同一個 effect | 同上 |
| 內建 API 本身就是 effect | `ctx.on`、`ctx.plugin`、`ctx.provide`、`ctx.mixin`、`ctx.accessor` | `02-lifecycle-and-effects.md` |
| harness 的 registry 也一樣 | `register()` 必須回傳 disposer（直接回傳，或透過文件化的 registration handle），並綁在呼叫者的 fiber 上 | `AGENTS.md`（Conventions） |
| 已失效的 fiber | 在已 dispose 的 fiber 上建立 effect 會丟出 `CordisError('INACTIVE_EFFECT')`；本地修改另外禁止在 `UNLOADING` 中新增 effect，以免清理期間的註冊逃出卸載快照 | `fiber.md`、`vendor/README.md` 第 6 條 |
| 測試要求 | registry 的每種貢獻都要有 HMR-safety 測試：dispose fiber 後觀察到移除 | `packages/AGENTS.md` |

repo 另有一份 Cordis 審查 skill（`.agents/skills/cordis-styling-nitpicking/SKILL.md`），列出三種 P0：

1. **Singleton**：用模組載入、static 欄位、`Symbol.for`、`globalThis` 持有可變狀態。狀態應該掛在 service 上。
2. **未撤回的副作用**：timer、watcher、子行程、連線等在 dispose 後仍然存在。
3. **清理依賴比 consumer 先被釋放**：見 §10。

---

## 5. Fiber 生命週期與 config

```mermaid
stateDiagram-v2
  [*] --> PENDING: ctx.plugin()
  PENDING --> LOADING: inject 全部就緒
  LOADING --> ACTIVE: apply 完成
  LOADING --> FAILED: apply 或 config 驗證拋錯
  ACTIVE --> UNLOADING: 卸載／依賴消失／update
  UNLOADING --> DISPOSED: fiber.dispose()（uid 清空）
  UNLOADING --> PENDING: 依賴消失，fiber 仍在，等待重新載入
```

（狀態由 `vendor/cordis/src/fiber.ts` 的 `_getState()` 推導：`uid` 為 null 時是 `DISPOSED`，有錯誤時是 `FAILED`，runner 還在執行時是 `ACTIVE`，其餘情況都是 `PENDING`。所以依賴消失後卸載、但沒被 dispose 的 fiber，會回到 `PENDING`。）

- `PENDING` 是**合法狀態**，不是錯誤，因為 provider 可能稍後才掛上。反過來說，沒人提供 service 的插件會**無聲地**一直等下去，教學第 6 章專門教怎麼走訪 `ctx.registry` 找出 PENDING 的 fiber。產品啟動時則由 app-boot 的 required-entry 稽核把它變成錯誤（見組合篇）。
- `fiber.update(config)` 先跑 `internal/update` waterfall（HMR 與 update hook 可以否決或取代 restart），預設行為是 dispose 後重新載入。
- **Lazy config**（本地移植 cordis#41）：fiber 保留原始 config，等宣告的 injection 都 active 之後，才經 `internal/config` 解析。provider 被替換時，會重新求值原始的 `!!js` 運算式。
- **Volatile 欄位**：schema 標上 `.volatile()` 的欄位，值改變時**不重新掛載插件**，只更新穩定參考（`.get()`），並對該 fiber 發出 `loader/volatile-update`。這是為了「每次操作都會讀一次」的設定（例如 plugin-market 的 `indexes`），避免牽一髮動全身的重啟（`docs/cordis-tutorial/05-config.md`）。

---

## 6. 事件與 dispatch modes

### 6.1 五種模式（依 `vendor/cordis/src/events.ts` 的實作）

| 模式 | 呼叫 | 實際行為 | 典型用途 |
|---|---|---|---|
| `emit` | `ctx.emit()` | 同步呼叫每個 listener，**不 await** 回傳的 Promise，也不收集回傳值 | 通知、觀察（`agent/status`、`hmr/reload`） |
| `parallel` | `await ctx.parallel()` | 所有 listener 並行，`allSettled` 後，若有失敗就丟 `AggregateError` | 需要全部完成的廣播（`plugin-manager/operation`） |
| `serial` | `await ctx.serial()` | 依序 await；第一個回傳 bail 值（非 `null`/`false`/`undefined`）的 listener 會停止後續 | 有序檢查點（`agent/created`、`agent/turn-stopping`） |
| `bail` | `ctx.bail()` | `serial` 的同步版本 | 同步的第一答案 |
| `waterfall` | `ctx.waterfall(..., next)` | around-middleware：最後一個參數是最內層的 `next` | 攔截與決策（`agent/pre-step`、`tools/*`、`llm/stream`） |

dispatch mode 是**事件公開合約的一部分**（`docs/cordis-primer.md`）。listener 依註冊順序排列；`prepend: true` 則插到最前面，只能用在「必須比一般註冊先跑」的情況。

### 6.2 Waterfall 的 around-middleware 語意

```ts
waterfall(...args) {
  const cbs = this.dispatch('waterfall', args)
  const inner = args.pop()                 // 內建行為
  const next = () => (cbs.shift() ?? inner)(...args)
  args.push(next)
  return next()                            // 回傳最外層 listener 的值
}
```

```mermaid
flowchart LR
  C[dispatch site] --> L1[listener 1<br/>最先註冊＝最外層]
  L1 -- next() --> L2[listener 2]
  L2 -- next() --> D[內建行為 inner]
  D -. 回傳值 .-> L2 -. 可改寫 .-> L1 -. 結果 .-> C
  L2 -. 不呼叫 next()＝short-circuit .-> L1
```

重點：

- `next()` **不帶參數**，所有 listener 共用同一份 `args`。協作式 listener 的慣例是「修改共享的 request 或 decision 物件，再呼叫 `next()`」；也可以直接換掉結果，下游只會看到替換後的值。
- **只觀察或註記的 listener 必須呼叫 `next()`**，否則等於否決，連內建行為都不會執行。這條寫進了 `AGENTS.md`（「Waterfall listeners MUST call `next()`」）。只有「擁有這個決策」的 policy listener 才可以刻意不呼叫。
- 對照 dsh 的 turn flow：`agent/pre-step`（接受、改寫或拒絕這一步的輸入）、`agent/request`、`llm/stream`、`tools/pre-execute`、`tools/execute`、`tools/post-execute` 都是 waterfall；`agent/turn-stopping` 是 serial，沒有 `next()`（`docs/architecture.md`）。

### 6.3 事件過濾

`dispatch` 會讀 `thisArg[Context.filter]` 來決定哪些 listener 收得到事件；`{ global: true }` 的 listener 不受過濾。dsh 的 scope 機制就是用這個 hook 做出「per-agent 事件」（§7.4）。除 `internal/*` 之外，每次 dispatch 都會先發出 `internal/dispatch`，供觀察工具使用。

---

## 7. 空間維度：isolate、realm、intercept、scope

### 7.1 `isolate`：service 實例的命名空間

`ctx.isolate(name, label?)` 在子 context 的 isolation map 中，把 `name` 對應到新的 symbol（預設是新的唯一 symbol）。之後這個子 context 底下對 `name` 的讀寫，都走這個 label。**相同 label 的 isolate 會共用同一個 scope**（`docs/cordis-api/context.md`）。

### 7.2 Loader 的 realm

Loader 把 entry 上的 `isolate: { shell: true | '<label>' }` 轉成 realm（`vendor/loader/src/config/isolate.ts`）：

| Realm | symbol 後綴 | 意義 |
|---|---|---|
| `LocalRealm` | `#<entry id>` | `true`：只屬於這個 entry（group） |
| `GlobalRealm` | `@<label>` | 字串 label：同 label 的 entry 共用 |

慣用寫法是 `cordis:group` 加上 `isolate`，讓 provider 和它的 consumer **一起**放進同一個 realm。例如兩個 group 各自掛一個 `dsh-bash-local`、設不同的 timeout，彼此不受影響（`docs/user/develop/framework/service.md`）。dsh 的 agent preset 也依賴這個機制：preset 裡提供 service 的插件，必須和它的 consumer 共用一個 `cordis:group` realm；如果 service 外漏到 root realm，preset 會掛載失敗（`Preset services require isolate realms`，`packages/preset/agent-preset-registry/src/mount.ts`）。

### 7.3 `intercept`：沿 context 樹往下傳的 service config

`ctx.intercept(name, config)` 讓這個子 context 底下啟動的插件，看到額外合併的 service config（祖先的設定先套用）。插件可以用 `Plugin.intercept` 宣告自己會讀哪些 intercept；`inject` 的物件形式也能帶 intercept config。

### 7.4 dsh 的 scope：可見性與擁有權是同一個 context

`packages/core/scope` 是 dsh 自己寫的 library（不是 Cordis service），解決「一個 agent 一組註冊」的問題（`docs/subsystems/scope.md`、`packages/core/scope/README.md`）：

- `createScope(ctx, key)`：`key` 是不透明的物件識別，loop 直接用 `Agent` 物件。透過 `scope.ctx` 做的註冊**同時**決定兩件事：只在這個 scope 可見，並且隨這個 scope 一起 dispose。這是刻意的設計：一筆貢獻不可能在 A scope 可見、卻隨 B scope 被拆掉。
- Parent chain 是單一關係、兩個方向：**註冊的可見性往下繼承**（子 scope 看得到祖先的貢獻，最近的優先），**事件的接收往上延伸**（掛在祖先上的 listener 收得到子孫的事件）。parent 只能綁定一次，並拒絕形成環。
- `scopeTarget(base, key)` 產生事件的路由載體，透過 `Context.filter` 過濾；型別 `Scoped<T>` 讓「拿裸的 subject 去 dispatch」直接編譯失敗。
- `ScopedLayers`：一個立即建立的 global layer，加上需要時才建立的 per-scope layer；讀取不會建立 layer，layer 完全清空才回收。`ctx.tools` 等 registry 都建在它上面。

**分工**：scope 管「貢獻與事件的可見性」，`isolate` 管「service 實例」。前者在同一個 service 裡分層，後者讓不同 realm 拿到不同的實例。兩者都**不是安全邊界**：拿到 `scope.ctx` 就拿到了鑄造它的插件的所有注入。

---

## 8. Registry 的兩層意義

| 層 | 是什麼 | 用途 |
|---|---|---|
| Cordis `ctx.registry` | `Plugin.Runtime` 的表：callback → `fibers`。同一個插件被 `ctx.plugin()` 多次，就有多個 fiber | 診斷（找出 PENDING 的 fiber）、HMR 依 runtime 找出要替換的 fiber |
| harness registry | `ctx.tools`、`ctx.llm`、`ctx.commands`、`ctx.jobs`… 這類「具名註冊集合」service | 擴充點：`register()` 回傳 disposer，貢獻的生命週期跟著呼叫者的 fiber 或 scope |

`docs/cookbook/adding-a-package.md` 對 `Registry` 這個字的定義很嚴格：擁有一組動態的具名註冊，包括查找、重複或優先順序規則、生命週期與釋放。如果主要合約其實是 dispatch、執行或 policy，就不該叫 Registry。

---

## 9. Loader 設定與 `!!js`

### 9.1 Entry 欄位

```yaml
- id: headless-runner                # 穩定識別；沒寫的話每次讀檔都會產生新 id（修改設定檔後會被視為移除＋新增）
  name: '@deepseek-ai/dsh-headless'  # module specifier
  inject: [headlessStartup]          # 在 entry 層補宣告依賴
  disabled: !!js process.platform === 'win32'
  config:
    task: !!js ctx.headlessStartup.task
- id: planning
  name: cordis:group                 # 內建 group；也有 cordis:include
  group: true
  isolate: { planMode: true }
  config: [ ... ]                    # 子 entry 清單
```

（範例取自 `packages/bundle/headless/cordis.patch.yml`、`packages/bundle/web-app/presets/standard.patch.yml`。）

### 9.2 `!!js` 的求值規則

| 位置 | 何時、對哪個 context 求值 | 為什麼 |
|---|---|---|
| `config` | 宣告的 injection 都 active **之後**，以**該插件的 context** 求值，所以能寫 `ctx.<service>` | 讓「啟動時解析的命令列值」可以覆寫 YAML 預設值，而不必改寫設定（`packages/boot/cmdline/README.md`） |
| `disabled` | **每次決定是否掛載時**，以 **loader context** 求值；原始節點保留，寫回時仍是 `!!js` | 讓 row 自己依平台或環境決定開關（`.agents/notes/archived/architecture/2026-08-11-loader-entry-disabled-interpolation.md`） |
| 其他欄位（`id`、`name`、`inject`、`group`…） | 不求值，當字面資料 | 讓組合保持可 dump、可靜態檢查；`verify-cordis-config` 拒絕在這些欄位使用運算式 |

`disabled` 這個例外有它的歷史：以前寫 `disabled: !!js ...` 會留下一個為 truthy 的運算式物件，導致該 row 在所有平台都被停用（postmortem 0002）。後來改成直接求值，Windows 的 shell 換裝也因此從 launcher 注入的平台層，搬回 base bundle 自己的 row 上（「條件應該寫在它所控制的 row 上」）。需要依環境選擇插件時，官方建議用 overlay（`docs/cordis-primer.md`）。

### 9.3 Loader 不提供交易

`.agents/notes/implemented/simplification/2026-09-09-nontransactional-loader.md` 刻意撤回了「交易式 config reload」：Loader 會**立即**套用 entry 的變更，group 並行啟動兄弟 entry；失敗不會還原舊的插件或 config，可能留下部分套用的樹。取捨的理由是：rollback 需要 Loader 擁有候選匯入、生命週期結算、還原與序列化，會讓 vendored 程式碼和上游差太多。結果是「是否所有插件都已啟動」改由**呼叫端稽核**（app-boot 的 required ids、preset 的掛載稽核、Web 在印出 URL 前的稽核）；一次錯誤的編輯，要靠後續正確的編輯來恢復。

---

## 10. HMR 與 teardown 順序

### 10.1 HMR 就是「卸載＋載入」

effect 保證卸載乾淨，`inject` 保證依賴就緒後才載入，所以熱替換只需要「卸載舊的 fiber、匯入新的程式碼、重新載入」（`docs/cordis-tutorial/06-composition-and-hmr.md`）。dsh 用 `@deepseek-ai/dsh-hmr` 取代上游的 cordis-plugin-hmr（`packages/boot/hmr/README.md`）：

- 模組替換、Include 重新整理與 profile config 變更共用**一條佇列**（`runExclusive`），不允許巢狀交易；套件安裝在佇列之外執行。
- 依 ES module 連結與 CJS `children` 找出受影響的插件；被改動的模組與它的 importer 會被逐出 cache，對應的 Loader entry 停止後再交給 app-boot 的 `recomposeProfile()` 重新啟動。HMR 自己不匯入新程式碼，改由 Loader 啟動 entry 時匯入，所以 disabled 的 row 永遠不會執行新程式碼。
- 替換失敗時，先移除部分啟動的替代品，再還原舊模組與舊的插件實作。
- 有一份 proposed note 建議把 HMR 縮減為「只重載設定」（`.agents/notes/proposed/simplification/2026-09-19-config-only-hmr.md`），理由是模組替換和 Node loader 內部實作耦合太深。shipped profile 目前都沒有開啟 source-module 熱替換（base 只用 `root: []`）。

### 10.2 Teardown 順序：已知的弱點

| 事實 | 來源 |
|---|---|
| disposer **開始**的順序是註冊的反序，但多個 **async** disposer 會**並行**執行 | 教學第 2 章 |
| `Fiber._unload` 並行啟動兄弟 disposer；`ReflectService.provide` 的撤回只在**自己的** disposer 裡等待依賴它的 fiber | `.agents/skills/cordis-styling-nitpicking/SKILL.md` |
| 因此 provider 的資源關閉器可能在 consumer 還在清理（寫最後一筆 session 事件、commit）時就先跑完 | `.agents/notes/proposed/architecture/2026-10-09-cordis-cleanup-dependency-lifetimes.md`（列出 JSONL persistence、storage/schedule 等 P0 案例） |

**目前的變通做法**：在**一個** `ctx.effect(function* () { ... })` 裡依序 `yield` 每一個 disposer（`yield` 的必須是原始 disposer 本身），最後才 `yield ctx.provide(name, svc)`。反序釋放時就會先撤回 service、等 consumer 結束，再釋放資源。只在插件最上層 `yield` 並不保證順序。教學也提醒：「順序重要時，把相關工作放在同一個 effect 裡」（`docs/cordis-primer.md`）。換句話說，**Cordis 只保證「一定會撤回」，不保證「撤回的順序對」**；順序要由插件作者自己組成一個 effect 來表達。

---

## 11. 慣例、`@mode` 與生成目錄

### 11.1 `ctx` key 與命名

- Service 名稱共用**一個扁平的命名空間**，harness 佔用 `tools`、`llm`、`agents` 這類短名，自訂 service 應加上能區分的前綴（教學第 3 章）。
- **單數 key** 用於單一的 engine、runtime、policy、controller、store 或目前的設定；**複數 key** 用於 registry 或擁有多個具名成員的 service（例如 `ctx.tools`、`ctx.agentPresets`）。類別的角色和 key 的單複數必須一致；`Controller`、`Store`、`Registry`、`Runtime`、`Provider`… 每個角色字都有「何時用、何時不用」的表格（`docs/cookbook/adding-a-package.md`）。
- 同一個 key 不可以在 Host 與 Client 宣告成不相容的型別。因為兩邊都會 merge `Context`，repo 拆成 `tsconfig.host.json` 與 `tsconfig.client.json` 兩個 aggregate program，任何全 repo 的 `ts.Program` 都不能同時涵蓋兩邊（`docs/development.md`）。
- 事件命名採 `namespace/action`，例如 `agent/pre-step`、`tools/result`、`plugin-manager/changed`。

### 11.2 `@mode` 標註與生成的目錄

| 機制 | 內容 | 來源 |
|---|---|---|
| `@mode` 必填 | 每個 harness 事件的 JSDoc 都要有 `@mode emit\|bail\|waterfall\|parallel\|serial`，以及每個 payload 的 `@param` | `AGENTS.md` |
| 結構檢查 | 缺 `@mode` 時生成器直接報錯；簽名最後一個參數是 `next` 卻沒標 waterfall，或標了 waterfall 卻沒有 `next`，也報錯。emit、parallel、serial 從簽名看不出差別，只能信任標註 | `packages/typert/generator/src/cordis-catalog.ts`、`.agents/notes/archived/process/2026-06-20-generated-cordis-catalog.md` |
| 每個子系統頁的生成區段 | `scripts/gen-cordis-catalog.ts` 把每個 `ctx.<key>` service 與事件生成到對應的 `docs/subsystems/*.md`（`<!-- BEGIN GENERATED cordis-surface -->`），對照表 fail-closed（找到的 key 不在表上、或表上的 key 已不存在，都報錯）；`doc-sync` 會驗證內容是否最新 | `scripts/gen-cordis-catalog.ts` |
| 繼承層 | vendor 的 `ctx` 成員與 `internal/*`、`loader/*` 事件，從生成器內手動整理的表輸出到 `docs/cordis-api/inherited.md`；Context、Fiber 等 API 頁由 `cordis-core-api.ts` 從 vendor JSDoc 生成 | `docs/cordis-api/*` |
| producer／consumer 矩陣 | `docs/event-producer-consumer.md` 列出每個事件宣告的 mode、實際的 dispatch 方法、dispatcher 與 listener 套件 | `scripts/gen-doc-graphs.ts` |
| 給模型的執行期目錄 | 同一份投影也輸出 `packages/extensions/tool-cordis/src/api-catalog.ts`，供 agent 用唯讀工具查詢 runtime API | `gen-cordis-catalog.ts` |

選擇「生成」而不是「人工維護表格再驗證名稱」，理由是：所有事件與 service 名稱都是字串字面值、對應到靜態宣告，AST 就是完整的真相，所以生成的文件不會漂移，也自然抓得到沒寫文件的新事件。primer 說目錄可以「對照 dispatch site 檢查宣告」；目前確認到的是矩陣同時列出宣告的 mode 與實際的 dispatch 方法，至於 mode 不一致時是否會讓 gate 失敗（未確認）。

---

## 12. 設計取捨一覽

| 取捨 | dsh 的選擇 | 理由／代價 |
|---|---|---|
| 擴充機制 | 開放的 service 與事件集合，任何插件都能新增 | 不需要特權核心；代價是 runtime DI 與順序問題（PENDING 不會報錯、teardown 競爭） |
| 依賴 | 執行期 `inject`，並持續追蹤 | 依設定換 provider 時，consumer 會乾淨地重新啟動 |
| 生命週期 | 每筆註冊都是 effect | HMR、停用與 preset 切換都能乾淨撤回；順序要自己組成同一個 effect |
| 設定 | YAML 加上受限的 `!!js` | 可 dump、可 patch；只允許 `config` 與 `disabled` 使用運算式，以保住靜態性 |
| 失敗處理 | Loader 不提供交易；由呼叫端稽核 | 讓 vendored 程式碼貼近上游；接受部分套用的狀態 |
| 文件 | 從原始碼生成，`@mode` 強制標註 | 合約集中在 JSDoc 一處 |

---

## 對照本框架

1. **擴充模型**：dsh 的插件是 Cordis fiber，靠 `inject` 做執行期 DI，service 和事件都是開放集合。本框架是 `Extension.Install(b *Builder)` 加上建構子注入，hook 點固定為 9 個，`Command` 是封閉集合；design.md 第 10 章明確不做「Service Graph、DI 容器」，也不做「可自訂的 hook 類型與優先級」。dsh 的 `prepend` 正是本框架刻意排除的優先級規則。
2. **waterfall 與 middleware 同構**：Cordis waterfall「先註冊的在最外層、不呼叫 `next()` 就短路」，和本框架的 `WrapModel`／`WrapTool`（middleware 先註冊的在最外層）語意一致。差別在 dsh 要靠 `AGENTS.md` 規範與 `@mode`／`next` 的結構檢查來防止 listener 漏呼叫 `next()`；本框架的 middleware 型別 `func(next) Func` 讓「是否委派」在型別上一目了然，不需要額外的 gate。
3. **生命週期與 teardown**：dsh 有長壽的 runtime、可逆的 effect 與 HMR，因此需要處理「清理依賴比 consumer 先被釋放」這類 P0，靠同一個 effect 裡的 `yield` 順序來規避。本框架的 Session 是每次 `Open` 都從 Path 重建的值物件，第 10 章不做 Host／Session 生命週期，長壽資源由應用程式持有，所以沒有這一類問題。這是刻意的取捨，值得維持。
4. **per-agent 隔離**：dsh 用 scope（可見性和擁有權是同一個 context）加上 `isolate` realm，在同一個 process、同一套 registry 裡分出每個 agent 的能力集合。本框架讓每個 Session 各自以不同的 `[]Extension` 呼叫 `Open`，子 Agent 用 `session.Sub`／`Store.Child`，隔離是建構方式自然帶來的，不需要 scope 樹。dsh「同一個 context 同時決定可見性與擁有權」的原則，可以作為本框架 Extension 內部持有子資源時的參考。
5. **可觀察的合約目錄**：dsh 把事件 mode、service 方法和 producer／consumer 矩陣從原始碼生成並納入 CI 檢查。本框架的 hook 點與 Command 數量少，靠 design.md 第 4、9 章人工維護即可；不過「`ruleOf` 表與文件必須同步」這類對應，可以借鏡 dsh 改成由測試或生成來保證，而不只靠註解提醒。
6. **設定即組合**：dsh 用 YAML 加 `!!js` 描述插件樹，並嚴格限制運算式只能出現在 `config`／`disabled`，保住可 dump、可 patch 的性質。本框架第 10 章「YAML 設定檔、Preset：應用程式的 `[]Extension` 就是設定」：組合留在 Go 程式碼，由型別系統檢查，不採用。
7. **vendor 框架層**：dsh 因為依賴上游 RC 版的內部語意而 vendor 整個 Cordis，並維護一份逐條的修改清單。本框架的 Kernel 本身就在 repo 內、沒有外部框架依賴，`ai` 也不依賴外部套件。這印證了「Kernel 小、不依賴外部框架」的價值：dsh 為了框架語意付出的同步成本，本框架不需要承擔。
