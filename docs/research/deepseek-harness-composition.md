# DeepSeek Harness：組合與啟動

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

dsh 的每個執行中實例都是一棵 Cordis 插件樹（Cordis 本身見 [deepseek-harness-cordis.md](deepseek-harness-cordis.md)）。本文說明這棵樹**由誰、依什麼順序、從哪些來源組合出來**，如何啟動、如何在執行中重組，以及 Desktop、SDK 等宿主怎麼套用同一條路徑。最後說明 `packages/` 的分組與依賴規則。

---

## 1. 總覽：只有一條啟動路徑

```mermaid
flowchart TD
  subgraph 入口
    CLI["dsh &lt;profile&gt; / dsh --profile"]
    TS["TS SDK: dsh-sdk-client<br/>spawn dsh --profile sdk"]
    PY["Python SDK runtime wheel<br/>dsh --profile sdk"]
    DT["Electron Desktop Host<br/>@deepseek-ai/dsh/profile-boot"]
  end
  CLI & TS & PY & DT --> RP["runProfile（apps/cli/src/profile-boot.ts）"]
  RP --> CP["composeProfile：載入 profile、<br/>runtime resolution、--patch overlays"]
  CP --> BOOT["app-boot boot()：prepare 階段提供 host slots，<br/>再掛載 root Include"]
  BOOT --> TREE["Loader 樹 = 空的 root<br/>⊕ bundle patches ⊕ profile patch ⊕ home patch ⊕ --patch ⊕ telemetry switch"]
  TREE --> AUDIT["啟動稽核：required entries、inactive 診斷"]
  AUDIT --> READY["ctx.appReady.commit()"]
```

**「只有 `dsh` profile 能啟動受支援的 Node 應用」**是 `AGENTS.md` 中的硬規則：套件自帶的 bin、demo，以及 SDK 公開的任意 argv 逃生口一律禁止，由 `scripts/verify-application-entrypoints.ts` 把每個 bin 與執行入口歸類並檢查（`docs/architecture.md`「Application launch」）。

為什麼要統一（`.agents/notes/implemented/architecture/2026-08-22-single-dsh-application-launcher.md`）：如果某個 app bin 帶著自己完整的 `cordis.yml`，就會在 profile 啟動之外多出第二套生命週期。裝進 profile 的插件到不了它，行為會和 `dsh-base` 漸行漸遠，SDK 使用者也得學一套任意的 argv，而不是產品本身的組合模型。

---

## 2. 分層模型：profile、bundle、patch

### 2.1 三個名詞

| 名詞 | 是什麼 | 宣告方式 | 位置 |
|---|---|---|---|
| **profile** | 具名的組合：依序列出要疊加的 bundle、裝在樹外的插件，以及使用者自己的 patch | `package.json` 的 `dsh.profile.bundles`（有順序） | `$DSH_HOME/profiles/<name>/`（含 `package.json`、`cordis.patch.yml`） |
| **bundle** | 一個 npm 套件，內容是 Cordis config row 以及這些 row 要掛載的程式碼的發行形式 | `package.json` 的 `dsh.bundle.patch`（單一檔案或有序清單） | installation 或 profile 的 `node_modules` |
| **patch** | 對 entry 清單的操作：`insert` 新的 row，或以 `id` 為目標覆寫欄位 | YAML 清單 | bundle 內、profile 內、`$DSH_HOME`、`--patch` |

profile 與 bundle 分屬兩個不同的 key（`dsh.profile`、`dsh.bundle`），一看 `package.json` 就知道它扮演哪個角色（`.agents/notes/implemented/architecture/2026-08-05-profile-plugin-bundles.md`）。

### 2.2 疊加順序

```
空的 root entry 清單（launcher 每次都重寫成空的）
  ① 每個 bundle 的 patch，依 dsh.profile.bundles 的順序
  ② profile 自己的 cordis.patch.yml
  ③ $DSH_HOME/cordis.patch.yml（本機偏好，套用到所有 profile，所以優先於 ②）
  ④ --patch overlay，依 argv 順序
  ⑤ telemetry switch
```

（`apps/cli/src/profile-boot.ts` 的 `composeProfile` 註解、`apps/cli/README.md`、`packages/boot/app-boot/README.md`。）

### 2.3 Patch 的語意（`vendor/include/src/index.ts` 的 `applyEntryPatches`）

| 操作 | 行為 |
|---|---|
| `- insert: [...]` | 附加到最上層；若同時帶 `id`，則附加到該 group 的 `config` 內 |
| `- id: x` 加上其他欄位 | 找到 `id` 相符的 row，**整個欄位直接覆蓋**（`config` 不做深層合併） |
| `- id: x` 加上 `name: ...` | `name` 是斷言：模組名稱不符就略過這筆 patch 並警告 |
| 找不到目標 | 警告後繼續；空的或只有註解的使用者 patch 檔會讓啟動失敗，要停用請寫 `[]` |
| 索引 | 新 insert 的 row 立刻加入索引，**後面的 patch（同一層或較後的層）可以再修改它** |

「覆蓋整個 config」是刻意的（`packages/bundle/base/README.md`）：只要某個 row 的值會因模式而不同，它就**不放在 base**，而由各個模式的 bundle 寫出完整設定，讓任何一個 row 最多只經過「一個 bundle 層加上使用者層」。代價是使用者覆寫時，要把想保留的欄位重寫一遍。

`applyEntryPatches` 是從 include 抽出來的純函式，**啟動和 `dsh --dump-config` 共用同一份實作**。理由是「設定工具絕不能自己重寫一份 patch 演算法，否則一定會漂移」（`vendor/README.md` 第 11 條）。`--dump-config` 輸出可直接載入的 YAML，`!!js` 原樣保留，並用註解標出每個 row 的來源檔與改動過它的層；`--dump-config-schema` 則輸出整棵樹的 JSON Schema。

`docs/architecture.md` 另外提到 **preset patch**：在 agent preset 宣告的 `config.plugins` 裡套用同樣的操作，層的優先順序也相同。實作位置（未確認）。

### 2.4 解析與准入

- **兩個錨點**：`dsh.profile.bundles` 的名稱先從 dsh installation 解析，再從 profile 目錄解析，所以內建 bundle 一定和正在執行的 `dsh` 來自同一個 installation，pnpm 不會管理它們。
- **Runtime resolution**：在掛載任何 row 之前，launcher 依「installation 優先、再依 bundle 順序做廣度優先」計算出一份**不可變**的解析表，並裝到 Node 的 ESM 與 CJS resolver 上，不建立任何 link。之後的每次重組都會發布新的一代（`.agents/notes/implemented/architecture/2026-09-09-profile-resolution-generations.md`）。
- **版本准入**：匯入插件前，用 `engines.dsh`（沒有時改看 DSH peer range）比對 runtime 版本。不相容的 row 在 launcher 自己的組合副本裡被改成 `disabled: true`，不動使用者的檔案；不相容的 bundle 整層略過，列在 `skippedBundles`。例外只能是「精確版本對精確版本」，記在 profile 的 `compatibility.json`。文件明說這**不是沙箱**。
- **平台**：bundle 可以宣告 `dsh.bundle.platforms`；不支援的 host 會略過整層，但保留使用者的選擇。

---

## 3. 內建 profile 與 bundle

### 3.1 Profile templates（`packages/util/official-bundles/src/bundles.ts`）

| profile | bundles | HMR 預設 | 用途 |
|---|---|---|---|
| `web` | `dsh-base`、`dsh-web-app` | 開（只重載設定，`root: []`） | 瀏覽器 GUI |
| `headless` | `dsh-base`、`dsh-headless` | 關 | 一次性任務：印出結果後結束 |
| `sdk` | `dsh-base`、`dsh-sdk-app` | 關 | JSON-RPC over stdio |
| `acp` | `dsh-base`、`dsh-acp-app` | 關 | 只供自動化用的 ACP 伺服器 |
| `sdk-minimal` | `dsh-sdk-minimal` | 不含 HMR row | 明確列出的最小 SDK 樹 |

模板只在第一次使用時建立；之後的 profile 是使用者的資料。`--from-default-profile <template>` 會用某個模板「重置」一個自訂 profile：只複製 installation 擁有的預設值，**不記錄繼承關係**。不採用「動態繼承」，是因為那需要為 bundle 成員、依賴與使用者 patch 設計合併與升級規則。

### 3.2 `dsh-base`：共用核心

`packages/bundle/base/cordis.patch.yml` 是**一個** `insert`，鋪在空的 root 上：模型 adapter、tools、session 與持久化、sandbox 與 approval policy、settings、credentials、telemetry、plugin-manager、HMR……。檔案開頭寫明「row 的順序沒有載入語意，啟動由 service 是否可用決定」。幾個代表性的設計：

- `plugin-manager` 與 `hmr` 的 row 寫 `disabled: !!js "!ctx.get('profileContext')"`：沒有 launcher 提供的 profile context 時自動停用，所以同一份 base 也能給沒有 profile 的宿主使用。
- shell 依平台切換：`bash-sandbox`／`tool-bash` 在 win32 停用，`pwsh-*` 則相反。
- 各模式 bundle 的寫法，例如 `headless`：先 insert `headless-startup`（解析命令列並提供 `ctx.headlessStartup`），再讓 runner row `inject: [headlessStartup]`，config 用 `!!js ctx.headlessStartup.task` 取值，同時停用 `hmr`、`credentials` 等互動式元件（`packages/bundle/headless/cordis.patch.yml`）。

### 3.3 Host plane 與 agent plane（web-app）

`packages/bundle/web-app/cordis.patch.yml` 的後半段**停用** base 中所有「一個 agent 會貢獻的東西」（`tool-bash`、`tool-fs`、`tool-skill`、`tool-subagent`……），改由每個 session 掛載的 agent preset 提供（§6）。兩個值得注意的決策：

- **停用而不刪除**：base 是共用的，如果某個 surface 的 overlay 直接拿掉 row，哪天有人調整組合順序，這個 row 就會無聲地回來。
- **判斷留在 host 的準則**（`.agents/notes/implemented/architecture/2026-08-10-host-plane-ownership-after-presets.md`）：有 host row inject 的 service，或 realm 外的 row 也要讀的 service（`jobs` registry、`skill` registry、`goals`、`subagents`、token meter），必須留在 host plane。例如 token meter 的 projection 註冊在整個 process 共用的表裡，如果放進 preset，「某個 session 是否顯示用量」就會取決於別的 session 是否掛過 preset。

### 3.4 選用與按需安裝的 bundle

`OPTIONAL_BUNDLES` 隨 installation 出貨，但沒有任何模板選用，由使用者在 Plugin Manager 開啟（多數是 experimental）；`ON_DEMAND_BUNDLES`（例如 `dsh-subagent-claude-code`）透過一般的 installer 下載安裝。`scripts/verify-default-product-isolation.ts` 保證 experimental 套件不會出現在預設安裝、執行期 import 與 shipped 組合中，唯一的例外是列在 `OPTIONAL_BUNDLES` 裡的 bundle。

### 3.5 `sdk-minimal`：刻意的例外

`sdk-minimal` **不套用 `dsh-base`**，由單一 bundle 插入完整而明確的樹：單一 DeepSeek adapter、SDK JSON-RPC、agent 核心、本機 subprocess 與 fs、依平台選擇的持久 shell、JSONL session，固定 `danger-full-access`（`packages/bundle/sdk-minimal/README.md`）。

理由（`.agents/notes/archived/architecture/2026-08-24-standalone-sdk-minimal-profile.md`）：如果把它寫成「sdk 加上一層停用 overlay」，`dsh-base` 的每個 service 其實都還掛著，排除效果得靠散落各處的 filter 與停用 row；之後 base 只要多加一個 row，就可能改變執行期行為。反過來，讓呼叫者自己提供完整的 Cordis 樹，又會繞過 profile 初始化、插件管理與 patch 層。最後的結論是：**允許 repo 擁有、有版本的獨立 bundle**，但仍然拒絕「呼叫者提供完整的樹」與「另一個執行檔」。

---

## 4. 啟動序列

```mermaid
sequenceDiagram
  participant L as dsh launcher
  participant B as app-boot boot()
  participant H as host ctx (prepare)
  participant T as Loader 樹
  L->>L: 解析 launcher 自己的 flag，其餘參數交給 app
  L->>L: composeProfile → runtime resolution、overlays
  L->>L: installProxyFromEnvironment、SIGTERM/SIGINT、installFailLoud
  L->>B: boot(rootConfig, readProfilePatches, prepare)
  B->>H: provide profileContext、launch environment snapshot
  B->>H: plugin(PluginPackages, {resolution})
  B->>H: provideCmdline → ctx.cmdlineArgs / appExit / appReady
  B->>T: 掛載 root Include（cordis:include / cordis:group 是 builtin）
  T-->>B: entry 並行啟動，依 inject 結算
  B->>B: 稽核：required entry 失敗 → StartupError、dispose、exit 1
  B-->>L: ctx
  L->>L: fiber ACTIVE 且 loader 存在 → appReady.commit()
```

（`apps/cli/src/profile-boot.ts`、`packages/boot/app-boot/README.md`。）

### 4.1 Launcher 只提供「事實」，不擁有命令列

- launcher 在 `prepare` 階段（任何 config entry 掛載之前）只提供幾個 host slot：`ctx.profileContext`（**只放資料**：位置、啟動時的 bundle、overlay、telemetry opt-out）、launch environment snapshot、`ctx.pluginPackages`，以及 `dsh-cmdline` 的 `ctx.cmdlineArgs`、`ctx.appExit`、`ctx.appReady`。
- 第一個 launcher 不認得的參數之後，全部交給 app。由 app 自己的 startup 插件用 commander 解析，再**以 service 發布**解析結果；其他 row 用 `inject` 加上 `!!js ctx.webStartup.port ?? 3080` 取用。flag 優先，YAML 中的值只是 fallback，而且只在啟動時解析一次，之後 reload 不會把 flag 蓋掉（`packages/boot/cmdline/README.md`）。
- 曾經考慮過在 bundle manifest 加一個「啟動前執行的 context module」，最後否決，改用純插件加上 app 擁有的 startup service，讓組合可以完整 dump、manifest 只放資料（profile-plugin-bundles note）。

### 4.2 失敗政策：盡力啟動加上 required 白名單

- 一般 entry 失敗只**警告並繼續**，成功的兄弟 entry 照常執行。
- **required 清單**（`agent-loop`、`tool-executor-native`、`tool-executor-ptc`、`webserver`、`web-runtime`、`modules`、`connection`、`headless-runner`、`acp`、`sdk-jsonrpc-server`）中，只要有一個已啟用的 entry 無法啟動，就 dispose 整個 app 並以 exit 1 結束。不在 profile 中或已停用的 required id 不受影響。
- 拿不到 inject 的 entry：optional 的就繼續等，required 的則讓啟動失敗。
- **非同步的 unhandled rejection 與同步 callback 丟出的例外一律是致命錯誤**：`installFailLoud` 印出單一診斷，在有時限的情況下等待 release hook，然後 exit 1；控制權不會回到出錯的操作，「因為只有丟出例外的地方才知道哪些狀態還完好」。
- 完整的對照表（optional、required 與後續的 HMR）見 `packages/boot/app-boot/README.md`「Startup and reload failures」。

---

## 5. 執行中重組：HMR、Plugin Manager、Config Editor

| 元件 | 角色 | ctx key |
|---|---|---|
| `dsh-hmr` | 監看 profile manifest 與兩個使用者 patch 檔，把所有重組排成一條佇列（`runExclusive`） | `ctx.hmr` |
| `app-boot` | `recomposeProfile()`：重組 patch、發布新一代 runtime resolution、相容性預檢、套用、啟動，然後判斷是否都已啟動 | — |
| `dsh-plugin-manager` | 開關 row 或 bundle、安裝與移除 bundle（透過 pnpm） | `ctx.pluginManager` |
| `dsh-config-editor` | 寫入完整的 raw config，走一般的 Loader 路徑 | `ctx.configEditor` |

- **HMR 由 YAML 控制**，launcher 不安裝 watcher：base 開啟只重載設定的 `dsh-hmr`（`root: []`）；headless、sdk、acp 停用；`sdk-minimal` 根本沒有這個 row（`docs/architecture.md`）。早期「profile manifest 的 `patchReload` 欄位」設計（launcher note 中的表格）已被這個做法取代；目前程式碼中已找不到 `patchReload`。
- **重組的順序**：先移除新一代不再列出的 row，並**在它們的套件仍有對應時**等待 dispose 完成；接著發布 resolution、預檢、套用，再啟動 `running` 中的 entry 與先前匯入失敗的 entry，最後判斷是否都已啟動。在套用之前失敗，會把移除的 row 放回原位。成功時發出 `app-boot/config-reload`（emit，不帶 diff，listener 要自己重讀 entry）。
- **不提供交易**：設定錯誤的 live patch 會被拒絕，執行中的設定保持不變；但已經開始啟動的插件失敗時不會 rollback，要等下一次正確的編輯才會恢復（見 Cordis 篇 §9.3）。
- 套件安裝在 HMR 佇列之外執行；`dsh plugin` CLI 和 Plugin Manager 共用 profile 的寫入鎖。

---

## 6. Agent preset：每個 Session 的組合

```mermaid
flowchart LR
  REG["agent-preset-registry<br/>ctx.agentPresets"] -->|每個宣告| REV["revision = registry 擁有的 scope<br/>+ 記憶體內的 Loader 樹"]
  DECL["dsh-agent-preset row<br/>config: { id, plugins: [...] }"] --> REG
  REV --> A1["Agent A 的 scope<br/>parent → revision scope"]
  REV --> A2["Agent B（子 agent 沿用父 agent 的確切 revision）"]
  HOST["Host plane：agent loop、tools／skill registry …"] -. 共用 .- A1
```

- **宣告即設定**（`.agents/notes/implemented/architecture/2026-09-18-declarative-agent-presets.md`）：preset 就是一般的 `@deepseek-ai/dsh-agent-preset` row，`config.plugins` 是子 entry 清單。registry 不掃描目錄，也不接受 preset 路徑。內建的 `standard`、`minimal`、`ptc`、`cordis` 放在 `packages/bundle/web-app/presets/*.patch.yml`。新增或覆寫 preset 就是一個 bundle patch。
- **立即啟動**：每個宣告會**立即**建立 scope 與 Loader 樹，所以錯誤在被選用之前就會暴露。失敗的 preset 留在名單上、拒絕新的綁定，但不阻止 app 啟動，讓使用者可以在 Web 上修好。
- **保留 revision**：更新宣告時，舊 revision 退役，但已綁定的 agent、子 agent 與暫時的讀取者仍持有參考；最後一個參考釋放時才 dispose 舊樹。否則在編輯的同時，執行中 agent 的工具會被撤掉。
- **service 隔離**：preset 中提供 service 的插件，必須和 consumer 共用一個 `cordis:group` 的 `isolate` realm，外漏到 root realm 就拒絕掛載（見 Cordis 篇 §7）。
- **耐久性**：session log 記下 preset ID；重啟後用**目前的**定義解析這個 ID，找不到就拒絕。舊的可執行 revision 只存在於 process 內，不序列化。
- 文件明說 preset **不是安全沙箱**：YAML 和插件都能執行 Host 的程式碼。

---

## 7. 動態擴充：從 Prompt 到持久插件

| 途徑 | 機制 | 持久性 | 來源 |
|---|---|---|---|
| Plugin Manager | Web 的「Plugins」頁與 `plugin_manager` 工具。開關 row 時只在 profile patch 記下**與 bundle 不同的部分**；開關 bundle 時修改 `dsh.profile.bundles`；install 或 update 走 pnpm，失敗會還原 manifest 與 lockfile | profile | `packages/boot/plugin-manager/README.md` |
| Plugin Market | 讀取使用者設定的 index，加上安裝狀態、`engines.dsh` 相容性，以及實際安裝要用的參數；安裝仍由 `pluginManager.installBundle` 執行。預設不設任何 index，以 optional bundle 的形式出貨 | — | `packages/boot/plugin-market/README.md` |
| Creator 模式 | agent 寫出一個**只有設定的 bundle**（patch 中 insert 例如 `dsh-mcp-client`），再呼叫 `plugin_manager install_bundle`；開啟 HMR 時，同一個 session 就能用到新工具 | profile | `docs/user/develop/practice/dynamic-cordis.md` |
| `tool-cordis` | 兩個**唯讀**工具，讓 agent 在寫程式之前先查詢 runtime API（目錄由 `gen-cordis-catalog` 生成） | — | `packages/extensions/README.md` |
| `cordis-host-runner` | 給程式或瀏覽器面板使用的動態定義：host 半部在 `node:vm` realm 中執行，browser 半部要經使用者核准。**只存在於 process 內，重啟即消失**；沒有任何模型工具能建立定義 | session、process | `packages/extensions/cordis-host-runner/README.md` |

安全姿態一致：`plugin_manager` 的每個動作都需要 `danger-full-access` 或單次核准，因為安裝的 Host 程式碼在 process 內執行、不在 workspace sandbox 裡；vm realm 只隔離 global，「把動態套件當成 bash 權限看待」。

---

## 8. 其他宿主

| 宿主 | 啟動方式 | 與 CLI 的關係 | 來源 |
|---|---|---|---|
| **Desktop（Electron）** | Electron 以 RunAsNode 啟動私有的 Desktop Host，Host 呼叫共用的 `@deepseek-ai/dsh/profile-boot`，帶入 application-owned profile 與自己的 install anchor；視窗立即載入打包好的 Web 資源，等 Host 送來 boot injection 後才啟動 client 插件 | 擁有保留名稱的 `$DSH_HOME/profiles/desktop`，CLI 不能啟動它；Desktop 隨附的 `dsh` 指令可以在 app 關閉時管理它的插件；signed 的 `desktop-runtime.json` 綁定版本與檔案清單，核心套件從不被複製到 profile | `apps/desktop/README.md`、`docs/architecture.md` |
| **TypeScript SDK** | `dsh-sdk-client` 依賴同版本的 `@deepseek-ai/dsh`，用目前的 Node 執行它的 CLI module，預設 `--profile sdk`；可傳入 `profile`、有序的 `patches`、`dshHome` | 自訂組合只能透過 profile 與 patch，不能提供完整的樹 | `packages/sdk/README.md`、launcher note |
| **Python SDK** | runtime wheel 打包一般的 `dsh` CLI，client 預設 `dsh --profile sdk`，**必須明確指定 Harness home**（不會偷讀 `~/.dsh`）；最小範例選用 `sdk-minimal` | 同上；持久插件用 `dsh plugin` 安裝 | `python/README.md` |
| 巢狀 runtime | `subagent-dsh-sdk` 必須給絕對路徑的 home，讓子 runtime 找不到使用者的 profile 與憑證 | — | launcher note |

---

## 9. `packages/` 分組與依賴規則

### 9.1 分組

每個套件 `@deepseek-ai/dsh-<name>` 都**只屬於一個**群組 `packages/<group>/<pkg>/`，群組的 README 是該群組的權威套件地圖（`packages/README.md`）。與本文相關的群組：`core/`（API 主幹：session、system-prompt、tools、agent、agent-loop、scope）、`boot/`（app-boot、cmdline、hmr、plugin-manager、plugin-market、config-editor）、`bundle/`（profile 的 patch 層）、`preset/`、`extensions/`、`experimental/`（評估中，與是否隨 optional bundle 出貨無關）、`util/`（零依賴工具與官方 bundle 清單）。

### 9.2 依賴規則

| 規則 | 說明 | 如何保證 |
|---|---|---|
| **Capability seam 三角色** | Service Definition、Service Provider、Consumer（通常是模型可用的工具）；一個 seam 一定完整包含這三種角色，只有在角色會各自演進時才拆成不同套件 | 慣例、`docs/capability-seams.md` |
| **擴充插件只依賴 Service Definition，不依賴具體 provider** | 例如 UI、hook、tool 插件只依賴 `dsh-agent`，不依賴可替換的 `dsh-agent-loop`；只有組合用的 bundle 可以依賴主幹插件 | 慣例與 review。實際觀察：以 runtime dependency 依賴 `dsh-agent-loop` 的只有 `dsh-base` 與 `dsh-sdk-minimal` 兩個 bundle（`agent-loop-testkit` 以 peer 依賴），其餘數十個套件都只列在 devDependency（用於 REAL-composition 測試）。是否有專門的 gate：未確認 |
| **peer = 共用實例** | `peerDependencies` 表示需要共用同一個實例；`docs/module-graph.md` 只畫 peer 邊，由 `gen-module-graph.ts` 生成，CI 只檢查是否最新 | `verify-module-graph` |
| Cordis 一律是 peer | 每個 harness 套件都必須把 `@deepseek-ai/cordis` 列為 peerDependency，且與 dev range 一致 | `scripts/check-workspace-constraints.ts` |
| workspace 協定 | DSH 之間用 `workspace:*`，vendor 與 native 用 `workspace:~` | 同上 |
| Host／Client 兩面 | 兩邊都 merge `Context`，因此拆成兩個 aggregate program；套件只能註冊在其中一邊，七個套件拆成 host 與 client 兩份 leaf config | `docs/development.md`、constraints gate |
| Client 套件內部分層 | `contract/` ← 各 domain ← `apply.ts`/`index.ts`；domain 之間不得互相 import | `scripts/verify-client-domain-graph.ts` |
| YAML 中的裸插件名稱 | raw 或 Web `cordis.yml` 中的裸插件，必須出現在其 resolver manifest 的 `dependencies` | `verify-cordis-config` |
| 啟動入口與 experimental 隔離 | 見 §1、§3.4 | `verify-application-entrypoints`、`verify-default-product-isolation` |
| 共用狀態要有擁有者 | 不得使用 module 層級的 cache、singleton、`Symbol.for`／`globalThis`；狀態掛在 service 上 | `packages/AGENTS.md`、Cordis 審查 skill |

---

## 10. 關鍵不變量與取捨

| 不變量／取捨 | 理由 |
|---|---|
| 所有組合都是「空的 root 加上有序的 patch 層」 | 單一機制涵蓋 bundle、使用者、invocation 與 preset，而且可以 dump |
| bundle manifest 只放資料，沒有啟動前的程式碼 | 組合可以完整 dump；啟動時的值改由 startup service 提供 |
| patch 整個覆蓋，不深層合併 | 規則簡單、可預測；代價是覆寫時必須重寫要保留的欄位 |
| 只有一個 launcher | 插件、patch、環境與 shutdown 只有一個擁有者 |
| 盡力啟動加上 required 白名單 | 選用能力壞掉時仍可在 Web 修復；關鍵的 endpoint 與 loop 則必須成功 |
| 不提供交易式 reload | 讓 vendored Loader 貼近上游；接受部分套用的狀態 |
| preset revision 由 registry 擁有並以參考計數保留 | 編輯 preset 時不撤掉執行中 agent 的工具 |
| host plane 與 agent plane 的界線以「誰需要讀到它」判斷 | 避免 process 層級的 projection 隨某個 preset 有沒有掛載而改變 |

---

## 對照本框架

1. **組合根放在哪裡**：dsh 的組合根是「YAML patch 層加上 npm 套件」，在執行期解析；本框架的組合根是應用程式中的 Go 程式碼（`[]Extension`），每個 `examples/<app>` 都是單一 `main.go`。design.md 第 10 章明確不做「YAML 設定檔、Preset」與「Manifest 與權限宣告」。dsh 為了讓 YAML 組合可以 dump、patch 與准入，需要 `applyEntryPatches` 共用實作、runtime resolution、`engines.dsh` 等一整套機制；本框架則由型別系統與編譯器直接承擔，這個方向應該維持。
2. **單一啟動路徑**：dsh 用 gate 強制「只有 `dsh` profile 能啟動應用」，避免出現第二套生命週期。本框架沒有 launcher，生命週期本來就屬於應用程式（第 10 章不做 Host／Session 生命週期）。兩者想避免的問題相同（組合漂移），只是本框架靠「沒有共用 runtime」從結構上避開。
3. **每個 Session 不同的能力集合**：dsh 用 agent preset（registry 擁有的 revision、參考計數、`isolate` realm、host 與 agent plane 的界線判斷）在同一個 process 裡實現；本框架只要對不同 Session 傳不同的 extension 給 `Open`，設定變更則以 `SetTools`／`SetSection` 寫入 Path（`Config` Step）並跟著分支走。dsh 的 session log 只記 preset ID，重啟後用**目前**的定義重新解析；本框架的 `Loadout` 記錄模型**實際看到**的宣告，恢復時更精確。
4. **失敗政策**：dsh 是「盡力啟動加上 required 白名單」，Loader 不提供交易。本框架在 `Open` 時就讓組合錯誤（例如工具名稱重複、`Install` 回傳錯誤）直接失敗，沒有「部分啟動」的狀態。不過 dsh 把「哪些失敗會停止啟動、哪些只警告、哪些在 reload 時保留舊狀態」整理成一張表，值得應用程式層借鏡。
5. **分層規則**：兩邊都用自動檢查守住依賴方向。dsh 用生成的 module graph、workspace constraints、Host 與 Client 兩面分離、experimental 隔離 gate；本框架用 `layering_test.go`（包括 `TestAIModule`）。dsh「擴充插件只依賴 Service Definition，不依賴具體 provider」對應本框架的放置規則（實作放在定義介面那一層底下、只能往下依賴），但 dsh 這條主要靠慣例，本框架則有測試強制。
6. **熱重載與動態擴充**：dsh 支援設定 HMR、Plugin Manager／Market，並讓 agent 自己寫 bundle 再安裝；本框架第 10 章不做外部程序或 WASM Extension，也不做熱重載（`Open` 很便宜，重新開啟即可）。dsh 自己也有 proposed note 想把 HMR 縮減為只重載設定，可以佐證本框架不做模組熱替換的選擇。
7. **值得借鏡**：(a)「launcher 只在 `prepare` 階段提供只有資料的 host slot」，相當於本框架由應用程式透過建構子把環境注入 Extension，可以作為範例程式的寫作準則；(b) 類似 `--dump-config` 的「印出實際生效的組合」除錯能力，可以考慮讓 `examples` 提供列出 Extension、工具與 section 的診斷輸出（目前沒有，屬建議）。
