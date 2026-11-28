# DeepSeek Harness：Capability Seams 與安全邊界

> 研究對象：deepseek-ai/deepseek-harness @ f3803c9。本文件只描述 DeepSeek Harness，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[deepseek-harness-overview.md](deepseek-harness-overview.md)

本文整理 dsh 怎麼把「可替換的能力」切成 seam，以及檔案、程序、沙箱、審批、憑證這些安全相關能力怎麼分工。重點放在責任劃分、跨 seam 的不變量和設計取捨，不逐條列 API。主要來源是 `docs/capability-seams.md`、`docs/architecture.md` 的 Capability seams 一節、`docs/subsystems/` 下各子系統文件、`SAFETY.md`、`docs/defensive-patterns/general.md`、`docs/postmortem/0002`／`0004`，以及 `.agents/notes/` 下的決策紀錄。

先講前提：`SAFETY.md` 明確說 dsh 是實驗性的 developer preview，沒有經過安全稽核。沙箱、審批與權限控制「可以降低風險，但不保證隔離」，也保護不了專案本來就能存取的資源。下面講的「邊界」都要在這個前提下理解。

---

## 1. Seam 的定義：三個角色

來源：`.agents/notes/implemented/architecture/2026-06-13-capability-seams.md`、`docs/glossary.md#capability-seam`、`docs/architecture.md`。

| 角色 | 職責 | 規則 | 範例（shell） |
|---|---|---|---|
| **Service Definition** | 擁有 `ctx.<key>` 與詞彙型別的 Cordis `Service` | 只能是 abstract class（如 `ShellExecutor`）或具體的 registry service（如 `WebRuntime`），**不能是 TypeScript `interface`** | `dsh-shell` |
| **Service Provider** | 提供或註冊實作 | sandboxed／remote 實作是同一個 Definition 底下的 sibling package | `dsh-bash-local`、`dsh-bash-sandbox`、`dsh-pwsh-local` |
| **Consumer** | 模型與其他 plugin 實際呼叫的介面，通常是 model-facing tool | 只 `inject` service key，**不 import provider 專屬型別** | `dsh-tool-bash`、`dsh-tool-pwsh`、hooks bridge |

為什麼分三角色：契約、實作、消費 API 的變動速度與原因不同。綁在同一個 package，換一個 executor 就會連帶改動模型看到的 tool schema，即使模型面的契約根本沒變。拆開以後，provider 可以換掉，tool schema 不受影響。

幾條補充規則：

- **seam 指完整的三角色組合**，任何單一角色都不算 seam。一個 package 可以兼任多個角色。例如 `dsh-llm` 把 Definition 和 Consumer 合在一起，因為 Consumer 是 loop 本身；`dsh-user-approval` 把 Definition 和實作放在同一個 package（見 §7）。
- **不預先拆分**：只有一個可想見的 provider 和一個 consumer 時，先維持單一 package，等第二個出現再拆。
- **和「權限 capability」是不同的軸**：決策紀錄特別提醒不要把 seam 和 `@cordisjs/plugin-capability`（具名權限、繼承、`ctx.capability.test`）混為一談。後者是安全機制，不是替換實作的機制。
- Cordis 的 service + `inject` 解決的是執行期「誰提供、誰需要」；三角色規則決定的是 **package 邊界**，兩者是不同層次的問題。

`docs/capability-seams.md` 是由 `scripts/gen-doc-graphs.ts` 產生的能力圖，把每個 `ctx` key 標成四種 Role：`core`（60 個）、`seam`（36 個）、`service`（10 個）、`bundle`（1 個）。只有 `seam` 是可替換的能力；`core` 是骨幹服務或單一實作的服務（例如 `ctx.sandboxPolicy`、`ctx.ssh`、`ctx.shellEnv`、`ctx.permissionPresets`）。

---

## 2. 能力圖：執行世界與安全相關的這一區

以下只節錄 `docs/capability-seams.md` 中與本文相關的節點與邊：

```mermaid
flowchart LR
  ssh["ctx.ssh (core)"] --> fsssh[fs-ssh] & subssh[subprocess-ssh] & sbssh[sandbox-ssh]
  fsssh & fslocal[fs-local] & fssb[fs-sandbox] --> fs["ctx.fs (seam)"]
  subssh & sublocal[subprocess-local] --> sub["ctx.subprocess (seam)"]
  sbssh & sblocal[sandbox-local] --> sb["ctx.sandbox (seam)"]
  fs --> toolfs[tool-fs]
  fs -. event gate .-> obs[fs-observation-policy]
  sub --> bashlocal[bash-local] & bashsb[bash-sandbox] & termbash[terminal-bash] & lspstdio[lsp-stdio] & subagentx["subagent-acp/codex/claude-code"]
  sb --> bashsb & termbash
  pol["ctx.sandboxPolicy (core)"] --> bashsb & fssb & termbash
  bashlocal & bashsb --> shell["ctx.shell (seam)"]
  shell --> toolbash[tool-bash] & toolpwsh[tool-pwsh]
  termbash --> terms["ctx.terminals (seam)"] --> toolterm[tool-terminal]
  lspstdio --> lsp["ctx.lsp (seam)"] --> toollsp[tool-lsp]
  appr["ctx.approval (seam)"] --> tools[tools] & toolbash & acp[acp]
```

| `ctx` key | Role | Definition | Providers | 直接 consumer | 註 |
|---|---|---|---|---|---|
| `ctx.fs` | seam | `dsh-fs` | `fs-local`、`fs-sandbox`、`fs-ssh` | `tool-fs` | `fs-observation-policy` 經 `fs/*` event gate 加入 |
| `ctx.subprocess` | seam | `dsh-subprocess` | `subprocess-local`、`subprocess-ssh` | bash 執行器、PTY backend、LSP host、外部 subagent | 擁有程序座標、生命週期、kill escalation |
| `ctx.shell` | seam | `dsh-shell` | `bash-local`、`bash-sandbox`、`pwsh-local` | `tool-bash`、`tool-pwsh`、hooks | |
| `ctx.terminals` | seam | `dsh-terminal` | `terminal-bash` | `tool-terminal` | registry 擁有 exact-Agent 身分 |
| `ctx.sandbox` | seam | `dsh-sandbox` | `sandbox-local`、`sandbox-ssh` | `bash-sandbox`、`terminal-bash` | consumer 交出要 spawn 的 argv |
| `ctx.sandboxPolicy` | core | `dsh-sandbox-policy` | — | `bash-sandbox`、`fs-sandbox`、`terminal-bash` | mode 與 workspace root 的唯一家 |
| `ctx.approval` | seam | `dsh-user-approval` | （同 package） | `tools`、`tool-bash`、`acp` | 一次性決定，缺席時 fail closed |
| `ctx.permissionPresets` | core | `dsh-permission-presets` | — | — | 把兩個旋鈕綁成 preset |
| `ctx.userQuestions` | seam | `dsh-user-questions` | UI front end | `tool-ask-user` | |
| `ctx.credentials` | seam | `dsh-credentials` | `credentials-local` | settings controller、LLM adapter | 設定中只存參照 |
| `ctx.web` | seam | `dsh-web` | exa、perplexity、deepseek、`web-fetch-http` | `tool-web` | |
| `ctx.lsp` | seam | `dsh-lsp` | `lsp-stdio` | `tool-lsp` | 只有四種操作 |
| `ctx.browserUse`／`ctx.computerUse` | seam | `dsh-browser-use`／`dsh-computer-use` | 各 experimental provider | provider 自己 | 只做名稱註冊，獨佔 |

分層如下：

```
 model-facing tools   tool-fs  tool-bash/pwsh  tool-terminal  tool-lsp  tool-web
                         │          │               │            │
 capability seams     ctx.fs    ctx.shell       ctx.terminals  ctx.lsp   ctx.web
                         │          │  ╲ ctx.sandbox ╱  │            │
 execution world      ctx.fs ◄──── 同一個世界 ────► ctx.subprocess
 (provider pair)      local disk / SSH helper        local process / SSH helper
 policy (旁路)        ctx.sandboxPolicy · ctx.approval · fs-observation-policy · ctx.credentials
```

---

## 3. 執行世界：`ctx.fs` + `ctx.subprocess` 必須是同一對

來源：`.agents/notes/implemented/architecture/2026-07-28-portable-execution-world-consumers.md`、`docs/subsystems/ssh.md`、`.agents/notes/implemented/architecture/2026-09-11-posix-ssh-runtime.md`。

**不變量**：一起掛載的 filesystem provider 與 subprocess provider 必須描述同一個路徑命名空間、同一組可執行檔、程序與 terminal session。更上層的能力（Bash、PTY、LSP、PTC）只消費這兩個介面，不指名 provider。

跨能力需要的路徑事實由 filesystem provider 提供，`targetKey` 仍然保持不透明：

- `processPath(target)`：給同一世界的 subprocess 使用的 canonical 絕對路徑
- `fileUrl(target)`：provider 平台的 `file:` URI，由 backend 負責編碼，因為 host 平台可能和執行平台不同
- `contains(parent, child)`：不解析 key 就能判斷包含關係
- `processPathFromHostPath(hostPath)`：只在執行世界與 harness host 共用檔案時才有值；SSH 一律沒有

**一次換 provider，Bash／PTY／LSP 一起搬家**：`docs/architecture.md` 說這就是「一次 provider swap 改變整個產品」的原因。`dsh-bash-local` 經 `ctx.subprocess.spawn()` 執行；`dsh-lsp-stdio` 經 `ctx.fs` 讀原始碼、經 `ctx.subprocess` 啟動 language server；`dsh-terminal-bash` 經 `ctx.subprocess.spawnTerminal()`。把 `fs-local`／`subprocess-local`／`sandbox-local` 換成 `fs-ssh`／`subprocess-ssh`／`sandbox-ssh`，這些 consumer 都不用改。

被否決的替代方案與理由：

| 方案 | 否決理由 |
|---|---|
| 每個遠端 provider 各做一套 PTY、LSP package | 只是淺層 adapter，會把 provider 機制在 seam 之上重複一次 |
| 每個工具各自一個沙箱 | 檔案與程序不共用身分和狀態，coding 用途就不成立 |
| 把 terminal 當成普通的 piped subprocess | pipe 做不到 controlling terminal、foreground process group，也無法證明 session 已清乾淨 |
| 把 PTY readiness 與 session 政策搬進 subprocess | 那是 terminal consumer 的語意，不是 OS 程序機制 |
| 整個 harness 搬到遠端執行 | 這是另一種部署模型，會把模型憑證、Session 儲存、plugin 狀態一起帶走 |
| 只用 shell 指令實作遠端 fs | 會失去結構化身分、錯誤碼、streaming、version guard 與原子寫入 |

**SSH 的責任切分**：host 保留 Cordis、agent loop、Session log、模型傳輸、權限與 callback；remote helper 擁有可變檔案、程序、language server 程序。另外有幾個值得注意的設計：

- 管理 RPC 走 helper 的 SSH exec stream；每條程式 stream（stdin／stdout／stderr／fd 7 control）各用一條 forwarded Unix socket 與獨立的 SSH channel window，暫停的輸出不會佔用 control 的流量控制額度。
- 每條 stream 用一把新的 256-bit TLS-PSK 做雙向認證。原因是 file-effect 沙箱仍允許同使用者連線，或在可寫的 temp 目錄替換 socket 路徑，單靠 socket 權限不夠。
- readiness 會驗證 helper（與 PTC bootstrap）的 digest，但文件明說這只能釘住部署產物，**不能證明遠端 OS 沒有惡意**。
- **斷線不重連、不重送**：連線中斷時，所有待處理的操作都失效，client 如實回報結果不明，絕不重送可能已經執行的動作。
- SSH 只是 transport，file effect 由遠端載入的 sandbox provider 執行；網路限制、程序可見性與主機 attestation 都不在範圍內。Web workspace 畫面若假設 host 檔案系統，要另外整合，光換 provider 不會讓它們支援遠端。

---

## 4. `ctx.fs`：目標身分、版本守衛與 read-before-edit

來源：`docs/subsystems/filesystem.md`、`.agents/notes/archived/architecture/2026-06-17-filesystem-capability-seam.md`、`.agents/notes/archived/feature/2026-07-14-cross-family-fs-sandbox.md`。

| Package | 角色 | 職責 |
|---|---|---|
| `dsh-fs` | Definition | abstract `FileSystem`、詞彙、`FsErrorCode`、`fs/*` 事件詞彙 |
| `dsh-fs-local` | Provider | 所有 `node:fs`／`node:path` 存取只在這裡 |
| `dsh-fs-sandbox` | Provider | `SandboxedFileSystem extends LocalFileSystem`，依 mode 圍住寫入 |
| `dsh-fs-ssh` | Provider | 遠端身分與 guarded atomic write |
| `dsh-fs-observation-policy` | 政策 plugin | **不註冊 service**，只監聽 `fs/*` 事件 |
| `dsh-tool-fs` | Consumer | `read`／`write`／`edit`，dispatch 事件、渲染視窗 |

**`FsTarget` 與版本**：每個操作先 `resolve(path)` 成不透明的 `FsTarget { targetKey, displayPath }`。`resolve` 可以是 async，因為遠端或沙箱 backend 可能要一次 round-trip 才能取得穩定身分。backend 發出不透明的 `FsVersion`：本機以 bigint stat 的 `dev`、`ino`、`size`、`mtimeNs`、`ctimeNs` 推導，遠端可以用 revision id。consumer 不解讀這兩個值。

**守衛是選用的**：`writeText` 的 `expected` 是 `FsWriteIntent`，有 `createIfAbsent`（存在就 `FS_NOT_OBSERVED`，發佈本身必須是 no-replace）和 `replaceIfVersion`（版本不符就 `FS_STALE_VERSION`）；省略代表無條件覆寫。「不守衛」用省略參數表示，不是 union 的第三種值。`editText` 是 **provider 原語**，不是在別處組合的 read + write。版本檢查排在 literal 比對**之前**，所以 stale 的 edit 回報 `FS_STALE_VERSION`，而不是「找不到字串」。比對、換行處理、stale 檢查與原子替換都在同一個 critical section。

**read-before-edit 以事件閘門實作**：

| 事件 | 模式 | 語意 |
|---|---|---|
| `fs/write-intent` | 單槽 waterfall | default thunk 回傳 `undefined`（bare provider）；第一個回傳 intent 的 listener 獨佔決定 |
| `fs/edit-intent` | 單槽 waterfall | 同上，回傳 `{ version }` 或 `undefined` |
| `fs/observed` | 純 `emit` | 記錄 `present@version` 或 `absent`；listener 必須同步、只做副作用 |

`fs-observation-policy` 在內部持有 `WeakMap<owner, Map<targetKey, FsObservation>>`，owner 由不透明的 actor 推導（通常是 `exec.agent.session`，只當成 identity 使用）。決策表如下：

| 觀察狀態 | write 的守衛 | edit 的守衛 |
|---|---|---|
| 未見過 | `createIfAbsent` | 拒絕 `FS_NOT_OBSERVED` |
| 確認不存在（`absent`） | `createIfAbsent` | 拒絕 `FS_NOT_FOUND` |
| `present@v` | `replaceIfVersion(v)` | `{ version: v }` |

```mermaid
sequenceDiagram
  participant M as model
  participant T as tool-fs
  participant P as fs-observation-policy
  participant F as ctx.fs
  M->>T: read(path, offset=100)
  T->>F: resolve / stat / streamText
  T-->>P: emit fs/observed(present@v)
  M->>T: edit(path, old, new)
  T->>P: fs/edit-intent waterfall
  P-->>T: { version: v }
  T->>F: editText(target, edit, {version:v}, signal, sandboxPolicy)
  F-->>T: FS_STALE_VERSION 或 {before, after, version}
```

設計重點與理由：

- **授權看新鮮度，不看讀了多少**：沒有 `full`／`partial` 的區分，讀第 100–150 行就能授權編輯第 120 行，只要檔案沒變。早期草稿的 `FS_PARTIAL_OBSERVATION` 因此被移除。
- **政策不綁在 tool 上**：tool 只 dispatch 事件，不呼叫政策方法。拿掉 `fs-observation-policy`，`ctx.fs` 仍是完整、只是沒有限制的 seam；部署時約定兩者一起掛載。
- **沙箱在 provider 內執行，不放在 intent 閘門**：intent 槽是 first-wins 的單一決定，已經被 observation policy 佔用；而且只有 `tool-fs` 會 dispatch 這些事件，直接呼叫 `ctx.fs` 的 plugin 會繞過。放在 provider 才能涵蓋所有呼叫者。
- **錯誤分清楚是誰拒絕的**：`FS_SANDBOX_DENIED` 是政策拒絕，`FS_PERMISSION_DENIED` 是 host kernel 拒絕。`FsError` 帶穩定的 code，tool registry 保留 `{ name, code }`。
- **file IO 不設 timeout**：local syscall 頂多 best-effort abort，timeout 也停不了進行中的 `fsync`／`rename`。設一個 seam 無法執行的期限，等於在禁止隱含預設的地方放了隱含預設。取消仍然經 signal 傳遞。
- `fs-sandbox` 的威脅模型寫在 README 裡：它是「信任程式碼對模型可控路徑的政策圍籬」，不是 kernel 邊界。先 canonicalize 再判斷包含，寫入前再 canonicalize 一次，以縮小 symlink 被替換的 race；完全消除要靠 `openat2 RESOLVE_BENEATH`，可攜性代價不值得。

---

## 5. `ctx.subprocess`、`ctx.shell`、`ctx.terminals`

來源：`docs/subsystems/subprocess.md`、`docs/subsystems/shell.md`、`docs/subsystems/terminal.md`、`packages/subprocess/subprocess/src/index.ts`、`packages/shell/shell-env/README.md`。

### 5.1 `SubprocessSpawnSpec`：seam 不提供任何預設值

`argv`、`cwd`、三條 stdio 的處理方式、`graceMs`、`signal`、`env` 全部要明確指定。理由是讓呼叫者自己的設定決定，而不是 subprocess service 藏著預設值。`argv` 永遠不經 shell 解讀。stdio 依 consumer 各自選擇：LSP JSON-RPC、ACP ndjson 用 raw `pipe`；診斷輸出用 `inherit`；批次輸出用 collect（記憶體只留尾端，spill 檔可選）。

handle 同步回傳；target 與 managed range 的身分留在 provider 內部。`terminate()` 是唯一的終止動詞，`waitForExit()` 觀察**同一個** managed range 是否已清空，不是只看直接子程序有沒有結束。`done` 只帶 `exitCode`／`signal`，**不做原因分類**：timeout 還是 cancel 由擁有 deadline 的呼叫者判斷。collect reader 用整條 stream 的 byte offset 讀、不消耗資料，多個觀察者不會互相搶走輸出。

### 5.2 環境變數：清洗、`DSH_*` 命名空間與合併順序

```
child env = scrubbedParentEnv()      // 移除 /KEY|PASSWORD|SECRET|TOKEN/i 與所有 DSH_*（大小寫不分）
          ⊕ spec.env / ShellExecRequest.env   // 受信任的 in-process plugin 明確指定；undefined = tombstone
          ⊕ dshEnv                       // ctx.shellEnv 每次執行收集的受信任快照，最後合併
```

- `SENSITIVE_ENV_PATTERN` 是所有 in-repo spawner 共用的唯一定義；`node-pty` 與 SDK 管理的 transport 也呼叫同一個函式。`PATH`、`HOME`、locale、proxy 會保留；proxy 還會補上 child Node 需要的旗標。
- `DSH_*` 是 harness 擁有的事實：`DSH_HOME`、`DSH_SHELL=1`、`DSH_SESSION_ID`、`DSH_PROFILE`、`DSH_PROFILE_DIR`。其他 plugin 經 `ctx.shellEnv.register()` 宣告自己的 key（要附 description），回傳未宣告的 key 會讓呼叫失敗，重複擁有則在載入時失敗。先丟掉 ambient 的 `DSH_*` 再合併，是為了讓「目前不可用」的事實不會繼承到 harness 程序裡的舊值。
- `stdin`、`env`、`stdoutMaxBytes` 只開放給受信任的 plugin（例如 hooks bridge），model-facing 的 `bash` 工具不提供這些參數。
- `docs/defensive-patterns/general.md` 把這條寫成 review 規則：spawn 出去的命令要用清洗過的 env，temp／spill 檔要放在 0700 目錄、用隨機名稱、以 `'wx'`＋`0o600` 獨佔開啟。

### 5.3 `ctx.shell`：request／spec 分離與正交結果

`ShellExecRequest`（`workdir`、`timeoutMs` 可省略）經 `ctx.shell.resolve()` 變成完整的 `ShellExecSpec`，這就是 repo 的「package 邊界上明確勝於隱含」規則。`ShellRunResult` 的 `timedOut`、`aborted`、`signal`、`exitCode` 各自獨立：程序可能 timeout 又以 0 結束，因為它攔下了 signal。`timedOut` 與 `aborted` 互斥，只記**第一個**原因。背景的 `ShellProcess` 沒有 id 也沒有 owner，由 `tool-bash` 包進 `ctx.jobs`，job 身分與生命週期歸 jobs runtime。

### 5.4 `ctx.terminals`：PTY 是另一種原語

`spawnTerminal()` 是 subprocess seam 的非 pipe 原語：provider 負責配置 controlling terminal、UTF-8 傳輸、foreground process group 的檢查與 signal，以及一次 await 的 TERM→KILL 直到靜止。PTY consumer（`terminal-bash`）負責 prompt 偵測、idle 推斷、scrollback、沙箱政策與 session 擁有權。`TerminalSessionService` 以**確切的 `Agent` 物件**授權，不看名稱或猜測的 id；同一個 session 一次只接受一個 send。PTY 狀態與 raw bytes 只在程序內；耐久性靠既有的 `tool/call`／`tool/result`，不另外寫 PTY 事件。

刻意的例外：Web sidebar 的**使用者** terminal 直接經 Session 的 subprocess provider 執行，用系統使用者權限，不經 Agent 沙箱也不請求審批，只受 OS 權限與 env 清洗限制（`.agents/notes/implemented/architecture/2026-09-16-user-terminal-permissions.md`）。

---

## 6. `ctx.sandbox` 與 `ctx.sandboxPolicy`

來源：`docs/subsystems/sandbox.md`、`packages/sandbox/sandbox-policy/README.md`、`packages/sandbox/sandbox-local/README.md`、`.agents/notes/archived/feature/2026-07-06-sandbox.md`、`docs/postmortem/0004-*.md`。

### 6.1 詞彙：只管 file effect，enforcement 是回報的事實

| 型別 | 內容 | 要點 |
|---|---|---|
| `SandboxMode` | `read-only`／`workspace-write`／`danger-full-access` | **只管檔案效果**；網路與程序可見性不在這個詞彙內 |
| `ConfinedSandboxMode` | 去掉 `danger-full-access` | 只有這兩種會送到 provider；full access 直接 spawn 原本的 argv |
| `SandboxEnforcement` | `full`／`partial` | 舊版 Landlock ABI、Windows ACL 屬於 `partial`，不會冒充 `full` |
| `SandboxExecutionPolicy` | `mode`、`workspaceRoot`、`additionalWritableRoots?`、`sessionId?` | **每次呼叫帶一份**，不固定在 provider 上 |
| `ConfinedArgv` | 包裝後的 `argv`、`enforcement`、`denialSignatures`、`runnerFailureRules` | consumer 以這個取代自己的 argv 去 spawn |

**為什麼政策跟著每次呼叫走**：兩個 consumer 可能同時用不同政策執行（bash 是 `read-only`，受限的子 agent 卻需要可寫的狀態目錄）；核准後的升權重試是「一次帶著較寬政策的新呼叫」。如果 mode 固定在 provider 設定裡，這些情境就無法表達。

**`ctx.sandboxPolicy` 是唯一的家**：bash、fs、terminal 三族都從它解析，所以不會出現 bash 和 fs 圍在不同 root 的情況。解析順序是 `核准的明確 mode ?? session 最後一筆 sandbox/mode 事件 ?? 部署預設`；workspace root 取 session 不可變的 `SessionHeader.cwd`，沒有才用設定的 fallback。路徑保留執行世界的拼法，由執行端的 provider 在檔案所在處 canonicalize，遠端的 `symlink/..` 不會在 host 上解析。`sandbox/mode` 是 log-only 事件，切換**就是**寫入這筆事件；重播即可還原，session 之間互不影響。

### 6.2 Fail closed 與 runner 歸因

- `confine()` 找不到可用的 backend 時，以 `SANDBOX_UNAVAILABLE` reject。**受限政策下絕不允許無聲地以未受限方式執行。**
- 本機 runner 鏈的選擇先看平台、再做功能性 probe，結果在 provider 生命週期內快取：

| 平台 | Runner 鏈 | 備註 |
|---|---|---|
| linux | `bwrap` → Landlock（in-repo ~300 行 C launcher） | bwrap 會建立 private PID namespace，避免 `/proc` magic link 繞過；probe 是實際執行一次 profile，不只是看 `--version` |
| darwin | Seatbelt（`sandbox-exec`） | 依賴已 deprecated 的 CLI；被移除時會變成 `SANDBOX_UNAVAILABLE` |
| win32 | ACL restricted token | 回報 `partial`（hard link、讀取不受限、AppContainer ACL） |

- `denialSignatures` 與 `runnerFailureRules` 是兩個正交的分類器：前者代表「沙箱正常運作，擋下了命令」，後者代表「runner 自己壞了，命令沒有執行」。consumer 要**先**比對 runner failure。
- **Postmortem 0004 的教訓**：舊版 Landlock ABI 會印出無害的 `landlock-run: partial enforcement (older Landlock ABI)`，但當時的規則是「前綴子字串 + 任意非零 exit」，結果 ripgrep 找不到結果時的 exit 1 被誤判成 `SANDBOX_UNAVAILABLE`。修正後的 `RunnerFailureRule` 要求三個條件同時成立：允許的 exit code（Landlock 是 125）、排除精確比對的資訊行、再在單一行中比對 fatal signature。另一條教訓是：adapter 必須保留下層 seam 的結構化錯誤，不能用自己的通用分類（`SEARCH_FAILED`）蓋掉。文件也承認 stderr 是帶內通道，受限的子程序可以刻意偽造；但那只影響可用性與診斷，不構成沙箱繞過。

### 6.3 哪些東西真的受限

- **OS 程序**：`ctx.shell` 底下的 bash／pwsh 與 hook 命令，經 OS runner 限制；`terminal-bash` 也會用 `ctx.sandbox`。
- **檔案工具**：`read`／`write`／`edit` 經 `fs-sandbox` 的 in-process 路徑圍籬限制，和 bash 看同一個 mode，writable roots 也和 Seatbelt profile 相同（「write 工具不能寫 `/tmp`，bash 卻可以」這種不對稱不會發生）。
- **不受限**：web、todo 等 in-process 工具。argv wrapper 限制不了一個 closure 住 `ctx` 的函式。網路不在 mode 的詞彙裡；決策紀錄說，在 bash 的 `curl` 還能自由連網時只替 web 加網路旋鈕，是一個假邊界。
- **不是本 seam 的 backend**：container、microVM、遠端 executor。它們要以「環境一致的群組」整組替換 `ctx.shell`／`ctx.fs` 等 provider（例如 §3 的 SSH），否則 bash 跑在 container 裡，fs 工具卻寫 host，等於處在兩個分裂的世界。

### 6.4 模型看到什麼

每次請求之前，`sandbox:policy` contribution 會進入 runtime-context snapshot（記成 sourced `user/message`），內容是 mode 的檔案效果契約與 workspace，**不列出已掛載的能力**。system prompt 不提 sandbox mode，維持 byte-identical；policy 變更時在保留的歷史後面附加一份完整的新 snapshot，不破壞 KV cache 前綴。README 引用歷史量測：某版 policy 文字讓 12 個任務中有 5 個完全不呼叫工具，所以明確要求模型「不要只因為 policy 就拒絕，先照常試，再依 denial 指示走」。被拒絕時才由 `[sandbox: file access denied under <mode> mode]` 標記，在需要的時刻說明邊界。

---

## 7. 人機互動：approval、permission presets、user questions

### 7.1 `ctx.approval`：一次性決定

來源：`docs/subsystems/approval.md`、`.agents/notes/implemented/feature/2026-07-06-approval-seam.md`。

- **封閉且 fail closed 的結果**：`ApprovalOutcome = 'allowed-once' | 'rejected' | 'cancelled' | 'unavailable'`。只有 `allowed-once` 會放行，而且只放行被詢問的那**一次**呼叫；任何授權都不會在該呼叫之後保留。answerer 缺席、不擁有該請求、拋例外或回傳不合規的值，一律變成 `unavailable`。
- **機制與政策分開**：service 負責詞彙、`approval/request` answerer waterfall（first-wins 單槽）與稽核；誰來回答由擁有 channel 的 plugin 註冊 listener 決定（UI、ACP bridge 只回答自己的 agent）。不掛載 `dsh-user-approval` 本身就是 fail-closed 的退出方式，consumer 用 `ctx.get('approval')` 選用式取得。
- **per-session 政策** `ask | never`：`never` 在 service **內部**、dispatch waterfall 之前就回傳 `rejected`，之後用 `prepend` 註冊的 answerer 也繞不過。
- **稽核**：`request()` 要求請求的 session 處於 open turn，先 append `approval/asked`，取得結果後再 append `approval/decided`，兩者都是 log-only，不進模型 transcript。`ApprovalRequest` 刻意不帶工具參數，以 `callId` 接到已經串流出去的 tool call，避免兩份參數不一致。
- 刻意做成單一 package，不拆成三角色：分派加稽核的 service 是固定的，可替換的是 answerer，而 answerer 本來就跟著 channel 擁有者。

兩個 consumer：`tools/pre-execute` 回傳的 `ask`（含 Claude Code hook 的 `permissionDecision: ask`），以及沙箱 denial 之後的升權重試：

```mermaid
sequenceDiagram
  participant M as model
  participant B as tool-bash
  participant P as ctx.sandboxPolicy
  participant A as ctx.approval
  participant S as bash-sandbox / ctx.sandbox
  M->>B: bash(cmd)
  B->>P: resolve({session})  → read-only
  B->>S: run → denied → "[sandbox: file access denied under read-only mode]"
  M->>B: bash(cmd, sandbox_permissions=workspace-write, justification)
  B->>B: 檢查是否嚴格更寬（同 mode 免審，較窄直接失敗）
  B->>A: request({agent, toolName, callId, reason})
  A-->>B: allowed-once
  B->>P: resolve({session, mode: workspace-write})
  B->>S: 只有這次呼叫以較寬 mode 執行
```

`sandbox_permissions`／`justification` 欄位只在掛載的 executor 會限制時出現，依 capability 決定而不是依設定。被拒絕就是最終結果，不允許再問一次。共用的 escalation 流程（`approveEscalation`）放在 `dsh-sandbox`，參數是結構型別的 approver，所以 `dsh-sandbox` 不依賴 approval 或 agent package。

### 7.2 `ctx.permissionPresets`：兩個旋鈕的 UI 組合

來源：`docs/subsystems/permission-presets.md`、`packages/bundle/base/cordis.patch.yml`。

preset 把 `sandbox/mode` 與 `approval/policy` 綁成一個選項。base bundle 提供 `read-only`（+ask）、`workspace-write`（+ask）、`danger-full-access`（+never）。這一層**不擁有任何執行政策**：`set()` 先 append log-only 的 `permission/preset` 事件（保存使用者選了哪個名稱，因為兩個 preset 可能是同一組值），再只對有變動的旋鈕呼叫各自的 setter。不符合任何 preset 時，衍生出 `custom`；`custom` 只能顯示，不能當成切換目標，`auto` 則保留給 Auto review 整合。如果底下的 executor 不會限制（沒有 `sandboxMode` capability fact），載入時直接失敗，因為 preset 宣稱包含 sandbox mode。

Postmortem 0002 的教訓：權限控制只能描述它真正管得到的能力。preset 能在執行期切換 bash 的 sandbox 與 approval，但不能掛載、卸載 filesystem stack；「在 full access 時才啟用 fs plugin」這種組合期的條件無法安全地跟著 preset 走。

### 7.3 `ctx.userQuestions`：問人，不等於授權

`user-questions/request` 是 agent-scoped 的 waterfall，由各 UI surface（包括轉送到已連線 client 的 listener）組合而成；`tool-ask-user` 在 provider-neutral 的 `ask()` promise 上暫停。`AskUserQuestionIntent` 的 `plan-review` 與 `approval` 只改變呈現方式，**不改變呼叫者的決策政策**，`approve` 以 label 指名，不靠選項順序推斷。有時限的問題逾時後回傳 `{ pending: true, callId }`，並特別說明 pending 不是空答案、拒絕、確認或許可；之後的晚到回覆以 `user-question-reply` 進入新的 turn。等待狀態與 deadline 都不寫入 log，`userQuestions` projection 從既有事件 fold 出來。

---

## 8. 憑證與設定

### 8.1 `ctx.credentials`：設定只放參照

來源：`docs/subsystems/credentials.md`、`packages/credentials/credentials-local/README.md`、`.agents/notes/implemented/architecture/2026-07-30-credential-boundaries-and-atomic-registration.md`。

- `CredentialRef` 是 branded 的 POSIX 環境變數名稱。settings 與 `cordis.yml` 只放參照，值由 provider 持有。
- **每個操作重新解析，不跨操作快取**：LLM adapter 每次模型請求都 `resolve()`，所以替換的金鑰下一個請求就生效，這就是熱更新機制。`describe()` 只回傳 `{ configured, source?, writable }`，**永遠不含值**；空字串在任何地方都視為不存在。
- `credentials-local` 的來源優先順序：儲存檔（`$DSH_HOME/.credentials.yaml`，0600）> 啟動時的環境 > 專案 `.env` > `$DSH_HOME/.env`。儲存檔勝出，是因為在產品裡明確存下的值必須對所有 provider 一致生效；存檔一定寫在勝出的那一層。
- **誠實承認的非邊界**：模型的 bash 與 fs 工具以同一個 OS 使用者執行，0600 擋得住其他使用者，擋不住模型。dsh 能保證的範圍很窄：不把憑證文件載入 `process.env`、不把它的路徑交給模型，再加上子程序的 env 清洗。真正的解法是 OS keychain provider，目前記為延後工作。
- 被否決的作法：在沙箱裡 read-deny 憑證檔。bwrap 在父目錄不存在時會拒絕整個 confinement；Landlock 無法從 `/` 的讀取授權中扣除，每次都會回報 `partial`。「在有效的地方弄壞沙箱、在無效的地方誤報」比明確記載「沒有這層保護」更糟。從 bash env 拿掉 `DSH_HOME` 也被否決，理由是那只是表演。
- 另一個邊界：pi-ai 已設定參照卻解析不到值時，必須以 `MISSING_CREDENTIAL` 失敗，不能退回 SDK 自己去環境裡找金鑰，否則可能用到別的 provider 的金鑰、向另一個租戶計費。

### 8.2 Settings 分層

來源：`docs/architecture.md`、`docs/subsystems/settings.md`、`packages/settings/settings/README.md`、`packages/boot/config-editor/README.md`。

```
空的 entry list → profile 的 bundles（依序）→ profile 的 cordis.patch.yml → home patch → --patch overlays
                                             ▲ 表單只寫這一層（config-editor）
```

- `ctx.settings` 只投影 plugin 以 `.volatile()` 宣告的欄位，以 profile entry id 為 namespace；一般欄位只能改 Cordis 設定檔。
- 寫入時會驗證完整的 Config，並用 optimistic revision 拒絕過期的寫入；`mutate` 以路徑定位，保留 client 沒拿到的 secret。
- **會被更高層覆蓋的寫入直接拒絕**，因為 home patch 與 CLI overlay 的優先權較高，表單寫了也不會生效。
- secret 角色的值、繼承值、override 與 schema 預設在送給 client 前全部遮蔽，只給「存在」標記。

---

## 9. Web、LSP、Browser／Computer use

**`ctx.web`**（`docs/subsystems/web.md`）：search 與 fetch 沒有共用的 schema 或邏輯，卻刻意放在同一個 seam，好讓 provider 選擇政策、abort／error 詞彙與「這個 harness 怎麼連上網路」的設定只有一個擁有者。provider 註冊的是 capability，不是工具；模型面的名稱與 schema 只在 `tool-web`。選擇與註冊、HMR 順序無關：有明確設定的 id 就用它，否則只在「剛好一個可用」時自動選；多個可用又沒設定時回傳 `WEB_PROVIDER_AMBIGUOUS`，**不是 first-wins**。`available()` 只做本機檢查，不連網；`ready(llmProvider)` 是工具的啟用條件。**安全面**：HTTP provider 不限制目的位址，loopback、私有網段、cloud metadata 都連得到，sandbox preset 也不管網路。文件明說需要時要自行加上網路限制、`tools/pre-execute` 政策，或乾脆不掛 fetch。它只接受 HTTP(S)、拒絕 URL 帶帳密、每個同源 redirect 重新驗證，跨源 redirect 要求模型發一次新的 tool call。

**`ctx.lsp`**（`docs/subsystems/lsp.md`）：`goToDefinition`、`findReferences`、`goToImplementation`、`hover` 四種操作是封閉 union，新增一種是編譯期就會強制檢查的改動；結果也是封閉的 discriminated union。seam **不提供 protocol 型別、程序或文件控制，也沒有 JSON-RPC escape hatch**。provider 以 branded id 與互斥的副檔名對應表原子註冊，衝突時什麼都不發佈。`lsp-stdio` 經 `ctx.fs`＋`ctx.subprocess` 運作，所以會跟著執行世界一起搬到 SSH。

**`ctx.browserUse`／`ctx.computerUse`**（`docs/subsystems/browser-use.md`、`computer-use.md`、`2026-09-12-browser-use-provider-registration.md`）：共用的 service **只註冊一個名稱並回傳 disposer**，第二個註冊一律失敗，同名也一樣。沒有共用的操作方法、資源或由模型控制的 selector。理由是 Playwright、Chrome DevTools、Stagehand 的原生語意不同，目前沒有 consumer 需要可互換的動作 API，所以工具、schema、渲染都歸 provider。browser 資源屬於確切的 live Agent 與 Session，fork 或 reload 都從新的狀態開始；attach 的外部瀏覽器在一個 provider instance 內只保留給一個 Session。computer use 則**不**替 Session 保留桌面，跨 Session 的協調由呼叫者負責；已送到桌面的輸入無法因取消而撤回。

---

## 10. 關鍵不變量

| # | 不變量 | 守護者 |
|---|---|---|
| 1 | Consumer 只 inject service key，不 import provider 型別 | 三角色規則、package 邊界 |
| 2 | 一起掛載的 fs 與 subprocess provider 描述同一個執行世界 | 執行世界決策紀錄 |
| 3 | `targetKey`、`FsVersion` 不透明；路徑事實由 provider 提供 | `FileSystem` 契約 |
| 4 | edit 的 stale 檢查排在比對之前，與原子替換在同一個 critical section | `editText` provider 原語 |
| 5 | 受限政策下絕不無聲地以未受限方式執行 | `SANDBOX_UNAVAILABLE`、`fs-sandbox` |
| 6 | 沙箱政策每次呼叫帶一份；mode 與 root 只有一個家 | `SandboxExecutionPolicy`、`ctx.sandboxPolicy` |
| 7 | `enforcement` 照實回報，`partial` 不冒充 `full` | provider 回報 |
| 8 | 只有 `allowed-once` 放行，且只放行那一次；`never` 繞不過 | `ApprovalService.request` |
| 9 | 子程序預設拿不到 credential 形狀的 env 與舊的 `DSH_*` | `scrubbedParentEnv`、`ctx.shellEnv` |
| 10 | 設定只放憑證參照；值每次操作重新解析；`describe` 永不含值 | `ctx.credentials` |
| 11 | 政策切換就是一筆 log-only 事件，重播即可還原 | `sandbox/mode`、`approval/policy`、`permission/preset` |
| 12 | provider 選擇與註冊順序無關，模糊時明確報錯 | `ctx.web`、`ctx.lsp` |

## 11. 擴充點

| 想做的事 | 掛點 |
|---|---|
| 新的檔案後端（遠端、虛擬） | 註冊 `ctx.fs` provider |
| 新的檔案政策 | 監聽 `fs/write-intent`／`fs/edit-intent`（單槽，與 observation policy 互斥）或 `fs/observed` |
| 新的程序或遠端世界 | 成對提供 `ctx.fs`＋`ctx.subprocess`（＋`ctx.sandbox`）provider |
| 新的 shell | 註冊 `ctx.shell` backend；本機的經 `ctx.subprocess` spawn |
| 新的沙箱 runner | `ctx.sandbox` provider，或 `sandbox-local` 的 `runnerCommand`（由操作者自行擔保） |
| 新的 `DSH_*` 事實 | `ctx.shellEnv.register()` |
| 新的審批 channel／自動政策 | `approval/request` waterfall listener（`prepend` 只給 decide-or-delegate 用） |
| 呼叫前攔截 | `tools/pre-execute` 回傳 `ask` |
| 新的問人 UI | `user-questions/request` listener |
| 新的憑證存放處 | `ctx.credentials` provider（例如尚未實作的 OS keychain） |
| 新的 search／fetch | `ctx.web` 的 `WebSearchProvider`／`WebFetchProvider` |
| 新語言的 LSP | `ctx.lsp.registerProvider()` |
| Browser／desktop 控制 | `ctx.browserUse`／`ctx.computerUse.register(name)`，工具自己提供 |

---

## 對照本框架

- **替換執行環境：做法相近，粒度不同**。本框架的 9.9 讓每個工具 package 定義自己最小的 `Env`（`read.Env`、`grep.Env`、`bash.Env`…），由組合根以建構子注入，沒有 service graph 或 DI（design.md 第 10 章）。dsh 則以 world-level 的 `ctx.fs`＋`ctx.subprocess` 一對 seam，一次替換就讓 Bash／PTY／LSP 一起搬家。本框架要達到同樣效果，組合根必須把同一個 SSH／容器實作傳給每個工具，但「同一個世界」這個不變量目前沒有明文寫出。可以考慮把 dsh 的這個不變量寫進 9.9，並建議以單一型別同時實作多個 `Env`；不必引入 service 容器。
- **審批：耐久程度刻意相反**。dsh 的 `ctx.approval` 是 turn 內同步等待的一次性決定，只有 `allowed-once`，任何授權都不保留，process 重啟後無法接續等待中的審批。本框架的 `extension/approval` 以 Gate 的 `Suspend`／`Resume` 寫入 Path，可以跨 crash 等待；`Decision.Always` 記成 `approval.allow` Custom step，會跟著分支走。dsh 有兩點值得借鏡：answerer 缺席時封閉成 `unavailable` 的語意，以及 `never` 政策在 service 內部執行、後註冊者繞不過。
- **read-before-edit：dsh 有，本框架的設計文件沒有描述**。dsh 以 backend 發出的不透明版本 token，加上 provider 內的 CAS（`replaceIfVersion`、stale 檢查先於比對），把「讀過且沒有變」做成寫入守衛，政策則以事件閘門外掛。design.md 對 `extension/write`、`edit` 沒有描述類似守衛（未確認實作細節）。在本框架中可以由 `read` 結果的 `Detail` 記下版本（從 `State.ToolResults` 讀回，跟著分支走），再由 `edit` 的 `Env` 提供條件式寫入，不必動 Kernel。
- **檔案效果沙箱：本框架沒有 effect 層級的邊界**。本框架明說「工具不限制路徑或指令，權限交給 Annotations 與 ToolGate」，Gate 是**呼叫層級**的判斷；dsh 則在 OS runner 與 fs provider 兩處執行同一個 file-effect mode，並照實回報 `partial`。兩者都同意「container、遠端是整組替換執行環境，不是沙箱 backend」。若要引入，dsh 的「政策每次呼叫帶一份」與「fail closed、絕不無聲降級」是可以直接沿用的設計原則；若不引入，本框架應在文件中說明 Gate 擋不住 bash 內部的檔案效果。
- **子程序 env：dsh 預設清洗，本框架預設繼承**。dsh 的 `scrubbedParentEnv` 以 `/KEY|PASSWORD|SECRET|TOKEN/i` 移除 credential 形狀的變數，明確的 `env` 才會再合併進來。本框架 `extension/bash` 的 `Tool.Environ` 為 nil 時繼承程序環境，`OPENAI_API_KEY` 這類變數模型的 bash 都看得到。值得考慮改成預設清洗，或至少在文件中警告。另一方面，本框架的 LLM Proxy（Agent 不持有金鑰）是比 dsh 本機 0600 檔更強的邊界；dsh 自己也承認它的檔案擋不住模型。
- **Web fetch：預設剛好相反**。本框架的 `web.PublicClient` 對每條連線（含 redirect）拒絕非公開位址、不走環境變數 proxy，預設防止 SSRF。dsh 的 `web-fetch-http` 不限制目的位址，把網路限制交給部署。本框架的預設較安全，應該維持；dsh「跨源 redirect 要求新的 tool call」這點可以參考。
- **讓模型知道政策：精神一致**。dsh 不在 system prompt 中說明 sandbox mode，改在 runtime-context snapshot 附加完整政策，並在拒絕的當下以標記說明。本框架的 `policy.Gate` 刻意不實作 `rules.Provider`，讓 Block 訊息在呼叫當下說明。兩者都採用「在需要的時刻說明邊界，避免每次請求都付 token」。dsh 量測到 policy 文字會讓模型不敢呼叫工具，這個反例可以作為本框架調整 `approval` 的 `rules.Provider` 文字時的測試依據。
- **Preset 與設定分層屬於應用層**。dsh 的 `permission-presets`、settings 多層 patch、YAML 組合，在本框架都歸應用層（第 10 章：不做 YAML 設定檔與 Preset，`[]Extension` 就是設定）。dsh 的 postmortem 0002（preset 管不到組合期才決定的 fs stack）也印證了這點：權限控制只能宣稱它真正掌握的能力。本框架把權限放在執行副作用的 Gate 與工具上，不會出現這類落差。
