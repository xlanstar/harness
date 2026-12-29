# Agent Framework 設計文件

> 第 1–10 章是**通用設計**，不綁定任何產品。
> 程式碼是 API 的 source of truth；本文件只記不變量、邊界與取捨的理由。附錄是決策紀錄，參考過的框架研究見 [research/](research/)。

---

## 1. 目標

用 Go 實作一個**小而穩**的 Agent Framework：

- **Kernel 只做一件事**：執行 Agent Loop（模型 ⇄ 工具），直到 Turn 結束。
- **狀態全部是 Step**：Session 的狀態就是依序套用 Path 上的 Step 的結果。恢復、分支、審計都只看 Path。
- **操作就是值**：應用程式與 Extension 用同一組 `Command` 操作 Session，由 Kernel 在同一個時間點、用同一種方式套用。
- **其他一切都是 Extension**：模型、工具、Prompt、壓縮、權限、計量都由 Extension 提供。
- **擴充只靠 Go 的原生手段**：interface、middleware、建構子注入，加上**固定數量的 hook 點**。不另外發明擴充機制。

一句話：**Kernel 負責「怎麼跑」，Extension 負責「跑什麼」，應用程式負責「在哪裡跑、跑給誰」；應用程式和 Extension 說同一種語言（Command）。**

---

## 2. 設計原則

1. **小 Kernel**：只有 Loop、Tool 執行、事件與 Step 投影。除了透過 Store 介面，不做 I/O；沒有全域狀態、不用反射；只在並行執行工具時開啟 goroutine。
2. **Everything is an Extension**：官方功能和自訂功能用同一套 API，地位相同。
3. **每次 Open 從 Path 重建**：Session 是便宜的值物件，每次 `Open` 都由 Extension 組裝、從 Path 重建狀態。設定變更也是 Step，不需要管理生命週期。
4. **錯誤是資料**：失敗、阻擋、暫停都以回傳值表達。Model 與 Tool 不得 panic。
5. **先記錄再前進**：每個會影響後續行為的事實都先寫入 Store（直接使用 `agent` 時是呼叫者的 `Commit`，第 3 章），再進行下一步；非冪等的工具在執行**前**先寫入 `ToolStarted`。`session` 在 crash 後可以從最後一步接續。
6. **組合順序就是註冊順序**：沒有優先級、Band 這類隱性規則。
7. **狀態 = fold(Path)**：Kernel 不持有任何無法由 Path 推導出來的狀態（串流中的 delta 與排隊中的 Command 除外）。
8. **操作就是值**：使用者能在一次 Run 內做的事，Extension 都能用回傳 Command 做到。唯一的例外是在樹上移動（`Session.Checkout`）：只由應用程式在閒置時呼叫，Extension 不能從 hook 觸發，所以不會重入。

---

## 3. 架構

```
應用程式   組合根：選擇 Extension、提供 Store、對外 I/O、把使用者操作轉成 Command、多租戶、排程、恢復
extension  官方 Extension
session    Step · Store · Command · Project · Builder · Session（Open / Do / Run）
agent      Loop · Tool · Gate · Middleware · Event
ai         Message · 模型介面 · 串流型別（獨立 module）
```

依賴只能由上往下。`ai` 不依賴 `agent`，因此其他服務（例如 LLM Proxy）也能單獨使用它。

**Module 切分**：`ai/` 是獨立的 module，只用 LLM 的服務依賴它時不會帶進框架其他部分的依賴（goja、MCP…）。框架 module 依賴 `ai`，反過來不行（`layering_test.go` 的 `TestAIModule`）。`ai` package 本身不依賴外部套件。

**Kernel = `agent` + `session`。** `agent` 不讀寫 Store、也不認識 Command：每產生一個要記錄的事實，就呼叫呼叫者提供的 `Commit` 回呼，成功才前進。因此 Loop 可以單獨測試，也可以不經 `session` 使用。

**兩個入口**：

| 入口 | 給誰 | 紀錄與恢復 |
|---|---|---|
| `session`：對話執行環境 | 自己持有對話歷史的應用程式 | Path 寫在 Store，crash 後從 Path 恢復。紀錄放在別處時實作自己的 Store，以 `sessiontest.CheckStore`、`CheckRecovery` 驗證（4.4、6.5） |
| `agent`：turn executor | 歷史由上游（例如 controller）持有、每個請求跑一個 Turn 的服務 | 以自己的 `Commit` 記錄事實（例如送出後等外部 ACK 才回傳），不從 harness 的 Step 恢復 |

怎麼選：自己持有歷史，或要從自己的紀錄恢復 → `session`（紀錄在別處時用自訂 Store）。歷史由上游持有、一個請求跑一個 Turn → `agent`。

- **turn executor 放棄的**是 `session` 的一切：State、Command、壓縮、分支、從 Path 恢復（包括暫停後的 `Resume`：要接續就自己從紀錄組出 `agent.Start`），以及 4.7 的 hook 點，只剩 `agent.Hooks` 的三個安全點、Gate 與 middleware。官方 Extension 各自匯出不需要 `session` 的 Kernel 層元件（Gate、middleware、Observer、對 `agent` 型別的決策函式），寫死的選擇改成選項，`session.Extension` 只是把它們（加上真的需要 `session` 的 State、Command、`BeforeRun`）裝進 Builder 的薄包裝，預設與 session 的行為不變（第 9 章）。這樣提供的有五個：`uncertain`（`Skipper`、`Decide`，第 8 章）、`policy`（`Gate.Func`，9.3）、`toolresult`（`Truncator.Middleware`，9.2）、`limit`（`Budget`、`Limit.ToolMiddleware`，9.3）、`validate`（`Reply.Decide`，9.11）。原本就不需要 `session` 的：`analyzer`（`Analyzer.Middleware`）、`llmproxy`（`Models.Model` 等是 `ai` 的模型）。其餘只以 `session.Extension` 提供，因為它們做的就是 `session` 的事：
  - `compact`：壓縮是 `BeforeModel` 寫入的 `Compaction` Step；turn executor 的歷史由上游壓縮（10.2）。
  - `approval`、`askuser`：暫停的 call 由 `Resume` 等 Command 接續，「一律允許」是 Custom Step；turn executor 從自己的紀錄組出 `Start` 接續。
  - `steer`：Queue 在安全點以 Steer、FollowUp 的 `Send` 送出，`Drive`、`Runs` 驅動 `session.Run`。
  - `inject`：在 `OnInput` 把 context 寫成 Custom Step；它的 `Source` 不需要 `session`，turn executor 在 `PrepareModel` 呼叫即可。
  - `rules`：`Collect` 從 `session.Extension` 收集規則、裝成 section；`Render` 不需要 `session`。
  - `live`：合併 delta 的 `Bridge` 只以 Observer 裝進 Builder；`Hub` 不需要 `session`，turn executor 從 `Emit` 發布。
  - `otelsession`：middleware 讀 `session.ModelInfoFrom`、`Run` 包住 `session.Run`；不經 `session` 時以 `ai/otelmodel` 追蹤模型呼叫。
- **turn executor 必須提供的**：`Commit`，事實耐久之後才回傳（回傳 error 時 Loop 停下，之後不再記錄任何事實），回傳的 ID 就是工具的冪等鍵（4.3），同一個事實重試時要回傳同一個 ID；`StatusAborted` 之後，為還沒有結果的 call（包括暫停中的）記錄 aborted 結果，如同 session 的做法（10.1 第 8 項），否則歷史中的 tool call 沒有 result，下一次請求會被 provider 拒絕；歷史的組裝，`Hooks.PrepareModel` 組出每次的請求，模型呼叫的 `StepInfo` 也由它設定（4.3）；事件的轉譯，`Event` 會遺失（6.4），對外的耐久事件從自己記錄的事實衍生。
- 除了 godoc 寫明的 API，它能依賴的只有 10.1 的 Loop 合約；為什麼支援這個入口見 10.2。測試用 `agent/agenttest`：`Recorder` 是記錄事實的 `Commit`，依序保存每個事實與呼叫時 ctx 的狀態、回傳固定的 ID，可以從第 N 次起失敗或在指定的事實取消；10.1 的合約測試也用它。不提供檢查 `Commit` 本身的 `CheckCommit`（對照 `sessiontest.CheckStore`）：不依後端就能檢查的只有「接受已取消的 ctx」，耐久與重試時回傳同一個 ID 都要看後端。不為它新增不經 `session` 的 State、Command 或 Step 種類（第 10 章）。
- 完整的例子是 `examples/servicehost`：以 HTTP 接受上游組好的歷史、工具選擇與限制；`Commit` 把每個事實對應到固定幾種 journal 事件，fsync 之後才回傳，序號由 journal 指定，就是回傳的 ID 與工具的 `StepID`；寫入不受 run 的取消影響。`StatusAborted` 之後先為沒有結果的 call 記錄 aborted 結果，再記錄結束事件；失敗以 `ErrModelPanicked` 等標記分類。文字 delta 以 NDJSON 串流給 client，不寫入 journal。

**放置規則**：某一層介面的實作或 helper，放在定義該介面的那一層底下（`ai/api`、`ai/provider` 實作模型；`session/memstore`、`session/filestore` 實作 Store；`agent/tool` 建構 Tool；測試 fake 在 `ai/aitest`、`agent/agenttest`、`session/sessiontest`）。這些子 package 不屬於 Kernel，可以使用反射、I/O 與第三方套件（provider adapter 用官方 SDK，不自行實作協定），但遵守所在層的依賴方向（例如 `agent/tool` 不得 import `session`），由 `layering_test.go` 檢查。`extension/` 放 `session.Extension`，以及使用它的 helper（例如 `live.Hub`、`steer.Drive`、`steer.Runs`）；這些 helper 不在 Kernel 內，可以開 goroutine。Store 由應用程式傳給 `Open`，不是 Extension。`examples/` 是應用程式層的組合根，任何 package 都不得 import。

---

## 4. 核心概念

### 4.1 名詞

| 名詞 | 意義 |
|---|---|
| **Turn** | 從一個新輸入（或恢復）開始，到停下（Settled，或有 call 等待 Resume）為止。對應產品上的「一輪」。 |
| **Iteration** | Turn 內的一次模型呼叫，加上它產生的那批工具呼叫。 |
| **Step** | Store 中的一筆紀錄。帶 `ParentID`，形成樹。 |
| **Path / Head** | 從 root 到 Head 的線性 Step 序列；Head 決定目前所在的分支。 |
| **State** | `Project(Path)` 的結果：要送給模型的訊息、生效的設定、待回填項目、用量…… |
| **Command** | 對 Session 的一次操作，例如送訊息、中止、切模型、壓縮。 |

### 4.2 `ai`

模型分四種介面：`ChatModel`（串流對話）、`ClassifierModel`、`ImageModel`、`EmbeddingModel`。後三者不擴充 `ChatModel`：它們不串流、沒有對話歷史與工具，合約也不同。Kernel 只使用 `ChatModel`；其他種類由 Extension 或應用程式直接呼叫。

**共同的合約：**

- **如實回報**：結果（對話為最後一個 Chunk）帶 `Usage`（含成本）與**實際回應的** provider 與 model；路由或代理型的模型也必須如實回報。已計費卻失敗的一次性呼叫，連同 error 回傳它的 `Usage`。
- **錯誤是資料、不得 panic**。失敗以標記分類，呼叫者用 `errors.Is` 判斷：
  - `ErrContextOverflow`：Kernel 據此給壓縮一次機會（第 5 章不變量 3）。
  - `ErrTransient`：重送同一個請求可能成功（限流、過載、連線中斷）；配額、計費、認證不算。只有 adapter 拿得到 HTTP 狀態與 SDK 錯誤型別，所以由 adapter 標記；重試策略屬於 Kernel 外的 wrapper（9.1）。
  - `ErrRefused`：拒答、內容過濾、guardrail。不標 `ErrTransient`：重送得到同一個拒答。
  - `*ai.APIError` 帶服務回報的事實（狀態、各家的錯誤碼、`RetryAfter`），標記包在它外面。`ai` 只放欄位、不依錯誤碼判斷：碼是各家的，判斷留在 adapter 的標記與 wrapper 的策略。
- **送出前驗證**：請求的 `Validate` 擋下任何模型都無法回答的請求（例如指定不存在的工具），讓錯誤一致、不計費。所有 adapter、proxy client 與 `aitest` 的 fake 都檢查，Kernel 組出的不合法請求在測試中就會失敗。
- `ModelInfo.Type` 的零值代表對話，違反「零值為未知」的慣例，是為了讓這個欄位出現之前的 `ModelInfo`（proxy 目錄、應用程式設定）維持有效。

**對話（`ChatModel`）：**

- 拒答、`pause_turn` 等「回覆不是答案或不完整」的停止原因都視為錯誤，不對應成 `stop` 或 `length`。拒答的文字當成回覆的文字串流，Kernel 以 `stopReason=error` 保留它。不是合法 JSON 的工具參數（例如被 `length` 截斷）不修補，原樣交給驗證回報錯誤。
- 歷史可能混有不同 provider 的訊息。`ai.Normalize` 與各 API 的 transcript 修正，讓**任何歷史都能送給任何模型**：provider 專屬資料（thinking signature）依形式判斷歸屬，只重播給產生它的 API；沒有結果的 tool call 補錯誤結果；模型不收的圖片、文件以註明原因的文字替代。替代而不是失敗，因為歷史會隨 `SetModel`、`ai/fallback` 換到能力不同的模型，失敗會讓整段對話無法繼續。
- **取樣與結構化輸出**（`Temperature`、`TopP`、`Stop`、`OutputSchema`、`CacheKey`）是每次請求的選項，零值為模型預設，不寫入 Path（7.3、第 10 章）。模型或設定拒收取樣時，adapter **丟棄取樣、不回報錯誤**：取樣是偏好，而 thinking 與模型會隨 `SetModel`、`ai/fallback` 改變，回報錯誤會讓同一個請求時好時壞。`Stop` 與 `OutputSchema` 是輸出的合約，**不丟棄**：API 沒有欄位時（例如 DeepSeek 沒有 `json_schema`）送出前失敗，默默丟掉會讓呼叫者收到它要求截斷或不是 JSON 的文字。
- **Thinking 等級**依序排列；模型沒有所要求的等級時取**較低的最近等級**，沒有更低的才往上：寧可少想，也不默默花更多錢。各模型支援的等級依模型 ID 寫在 adapter 內，不放進 `ModelInfo`（多數模型的 `ModelInfo` 由應用程式提供，要求它宣告等級只會缺資料）。模型在 thinking 時拒收強制的 tool call（`ToolChoiceRequired`、`ToolChoiceNamed`；Claude 4.6 以前、DeepSeek）時，這種請求**關閉 thinking**：強制呼叫是請求的合約，thinking 不是。

**Adapter 的分法**：**API**（`ai/api/`）是線路格式，各實作一次，只做型別轉換：不讀環境變數，也不判斷 provider 名稱或 URL，各家的差異寫成該 API 的 `Compat` 設定（零值為標準行為）。**Provider**（`ai/provider/`）是端點、金鑰與特性，經由一或多個 API 提供模型；環境變數只由它讀取，每把金鑰只交給自己的 provider。`provider.FromEnv` 給 CLI 與操作者，金鑰只取自環境變數；`provider.New` 給自己持有金鑰的程式（例如每個租戶一把），金鑰與端點只取自參數、完全不讀環境變數：租戶漏給金鑰時回報錯誤，而不是默默用上操作者的金鑰。跟著模型而非 provider 的規則（例如 Claude、GPT 的 thinking）放在 `ai/internal`，各 API 共用。**一次呼叫就是一次嘗試**：adapter 一律關閉官方 SDK 自己的重試，重試只在 `ai/retry`（`retry.Wrap…`、`provider.WithRetry`，9.1）。各家 SDK 的預設不同（有的重試兩次，有的不重試），又會與外層的重試相乘；關掉之後，每次呼叫回報的 `RetryAfter` 與用量就是那一次嘗試的，是否重試、等多久也只在一處決定。代價是不包 `ai/retry` 就沒有重試。Provider 的建構子預設的 HTTP client 限制回應開始前的等待（對話 2 分鐘；分類、圖片、embedding 的結果完成才開始回應，10 分鐘）：沒有它，卡住的連線要等到呼叫者自己的逾時才失敗；不設整體逾時，因為串流回覆可能持續數分鐘。

**訂閱帳號**：provider 可以用 OAuth token 代替金鑰，消耗訂閱的額度而不是 API 計費。OAuth 的共通部分在 `ai/oauth`，provider 只提供各自的差異，加入新的 provider 不必重寫流程：`Config` 描述 OAuth client（端點、client ID、scope、redirect）與授權伺服器偏離 RFC 6749 之處（JSON 而非 form 的 token 請求、code 交換要帶 state、接受任何 loopback port）；`Login` 以 authorization code + PKCE 登入（loopback redirect，或讓使用者貼上 code，給沒有本機瀏覽器的環境）；`Store` 保存登入；`Source` 是每次請求前取 token 的 `TokenSource`，快到期時 refresh。模型只認得 `TokenSource`（`anthropicmessages.Model.Tokens`、`openaicodex.Model.Tokens`），`StaticToken` 是程式自己持有的 token；`provider.New` 以 `WithTokenSource` 接受它。Token 在送出前取得、取不到時在送出前回報，不交給 SDK 的 middleware：SDK 把 middleware 的錯誤當成連線錯誤，呼叫者以 `Options` 打開 SDK 的重試時，失效的登入會被重試。

`Source` 的不變量都來自 refresh token 可能只能用一次：(1) 同一個 process 的 refresh 排隊，並行的請求等同一次 refresh，不會各自用掉 refresh token；(2) refresh 一旦開始就不受呼叫者的取消影響（只受 30 秒逾時限制）：伺服器可能已經用掉 refresh token，只有回覆裡有新的；(3) refresh 後寫回 `Store`，寫不進去時仍沿用新 token；(4) refresh 失敗時重讀 `Store`，若另一個共用它的程式（CLI）已經 refresh，就改用它寫入的 token。`Store` 寫入時不能留下寫一半的檔案（先寫暫存檔再改名），並保留 harness 不用的欄位。需要重新登入的錯誤（沒有登入、refresh 被拒）標 `oauth.ErrSignInRequired`，訊息結尾說明怎麼登入。每個 provider 的 `Store` 與它的 CLI 共用同一個檔案：`openaicodex.AuthFile` 是 Codex CLI 的 `auth.json`，`anthropic.CredentialsFile` 是 Claude Code 的 `.credentials.json`（macOS 上 Claude Code 改存 Keychain，檔案只有 `Login` 寫入的登入）；沒有 CLI 可共用的 provider 用 `oauth.File`。`FromEnv` 讀這些檔案是讀環境變數之外的例外（如同 Bedrock 讀 AWS 設定），而且延到請求需要 token 時才讀，建構仍不做 I/O；只有明確指名 provider、又沒有設定金鑰時才用，空名稱不會因此選中它。

Claude 訂閱的 token（`sk-ant-oat…`）走 Anthropic API 本身，以 bearer 送出：固定的 token（`claude setup-token` 產生的有效一年）給 `anthropic.New`，`TokenSource` 給 `anthropic.NewSubscription`。Anthropic 只服務看起來是 Claude Code 發出的請求：system prompt 必須以 Claude Code 身分**單獨**開頭（同一個 block 混入其他文字也會被拒，而且回的是看似暫時性的 429），其他特徵（client header、beta、工具名稱）也可能被檢查。所以 `anthropic` provider 依 token 的形式比照 pi 送出：加上 `anthropicmessages.Compat.SystemPreamble`、Claude Code 的 `User-Agent`／`X-App` 與 beta，並以 `Compat.ToolNames` 讓大小寫之外與 Claude Code 工具同名的工具改用它的拼法送出、回覆時換回原名（兩個工具對到同一個拼法時不改，否則送出的名稱會重複）。API 本身仍不判斷金鑰。ChatGPT 訂閱走另一個端點（`openaicodex`：ChatGPT 後端的 Responses API），token 十天就過期。後端與 OpenAI API 的差異（拒收取樣參數與 `prompt_cache_retention`）寫成 `openairesponses.Compat`。訂閱不按 token 計費，目錄沿用 pi 列的 API 價格，回報的成本是同樣用量在 API 的價格：價格為零的模型會被目錄排除，預算類的 Extension 也需要一個量。

**模型目錄**（`ai/catalog`）是靜態、唯讀的資料，不連網：建構模型不做 I/O、結果可重現。它不提供註冊、查詢回傳副本，所以不是全域註冊表，也不在 Kernel 內。只收錄資料來源有數字的模型、不推估：錯的價格比零更難察覺；應用程式可以覆寫。表格（`models.go`）由 `ai/catalog/internal/update` 從 pi 的 npm 套件（`@earendil-works/pi-ai`）產生，收錄規則與偏離 pi 資料之處都寫在產生器裡；排程的 CI（`.github/workflows/catalog.yml`）每天重新產生並開 PR，價格經過 review 才進 main，執行時仍不連網。pi 不再列出的模型從目錄刪除：退役的模型可能仍以原價服務、轉向後繼模型而改按它的價格計費（如 Gemini 2.5 Pro），或已下線，資料分不出來，保留舊價就可能是過期的價格。確定仍以原價服務的，連同依據寫進產生器的 `retained` 清單；不自行維護「舊 ID → 新 ID」的轉向表，那是推估，pi 對仍列出的 ID 已經反映轉向後的價格。

**其他種類**：分類的答案是模型對各選項的機率分佈（例如 logprobs），而不是模型自述的信心。**不同模型的 embedding 不能比較**：存向量的程式要記下模型，`fallback` 只能在同一個模型的不同 provider 之間切換。`ai/retry`、`ai/fallback`、`ai/otelmodel`、`ai/proxy` 都能包四種模型；Go 無法對方法名不同的介面寫泛型，所以每種一個建構子，底下共用泛型實作。

### 4.3 `agent`

- **Tool** = `Spec()` + `Call(ctx, args) Result`。`ToolSpec` 的執行策略（`Annotations`、`Replay`、`Parallel`、`Exposure`）不送給模型；送給模型的是 `ai.ToolDecl`，所以 `ai` 不依賴 `agent`。Schema 在 Kernel 中是 `json.RawMessage`：MCP 等外部 schema 原樣透傳，Loadout 比對穩定；Kernel 不用反射。
- **Result** 只有 `Content`、`Detail`、`IsError`、`Usage`、`Terminate` 寫入 Store；`Data` 給程式（巢狀呼叫、腳本），不寫入。`Suspend` 非 nil 表示暫停，等 Resume。
- **Gate** 依序執行，判決可以允許、阻擋（成為錯誤結果）、改寫參數（會再驗證一次）或暫停。Model 與 Tool 以 middleware 包住。
- **Executor 選項**（`NewExecutorWith`；`NewExecutor` 就是不帶選項，行為不變）。兩者都只取代管線中固定的一步，不是新的 hook 點（第 10 章）：
  - `Fallback`（`ToolFunc`）執行**沒有註冊工具的名字**，照常經過驗證、Gate、`ToolStarted`、`WrapTool` 與事件，batch 與巢狀呼叫都是；錯誤文字也由它決定。`Call.Name` 是被呼叫的名字。`Call.Spec` 是 `FallbackSpec`，`Name` 換成這個名字：`Schema` 驗證參數（空的接受任何 JSON），`Annotations`、`Replay`、`Parallel` 是執行策略，恢復時也依這個 `Replay`（6.1）。`Name` 與 `Exposure` 不使用：fallback 不宣告給模型，`CallableTools` 也不列出。型別是 `ToolFunc` 而不是 `Tool`，因為 `Tool.Call` 拿不到被呼叫的名字。
  - **已註冊、但這個 call 不能呼叫的工具**（不在作用中、`ExposureDeferred` 還沒啟用）**不交給 fallback**，仍是 unknown tool 結果。否則模型呼叫被停用的名字，就會落到不知道這些限制的 fallback，繞過 Active 與 Exposure 的限制。
  - `Validator`（`ArgsValidator`）取代內建的 JSON Schema 子集。batch 與巢狀呼叫、Gate 改寫參數後的再驗證都用它，錯誤成為同樣的 invalid arguments 結果。nil 沿用內建驗證（schema 解碼一次後快取）。並行的巢狀呼叫會同時呼叫它，所以它必須能被同時呼叫。完整 JSON Schema 的 adapter 需要第三方套件，Kernel 不新增依賴；需要時另放在子 package（例如 `agent/tool/jsonschema`，尚未提供）。
- Kernel 會把 Model、Tool、Gate 的 panic 轉成錯誤（防禦性處理），但這仍然違反合約。服務常把 panic 當成程式錯誤處理（告警、讓 Turn 失敗），所以轉成的錯誤可以辨認，文字與以前相同：
  - Tool（包括巢狀呼叫）的 panic 是在 `Detail` 標記的錯誤結果，`IsPanicked` 判讀，標記方式與理由同下方的結果不明；與 aborted 結果一樣，新寫入的 panic 結果與升級前的 Step ID 不同，恢復不會重寫已記錄的結果。panic 穿過 `WrapTool`，middleware 收不到這個結果；要讓它結束 Turn（而不是交給模型繼續），Extension 在 `AfterIteration` 看到它就回傳 `End`，如同 `extension/uncertain` 處理結果不明（第 8 章）。
  - Model 的 panic 以 wrap `ErrModelPanicked` 的錯誤結束 Turn（第 5 章不變量 3）。Path 只記文字（`model panicked: <值>`，所以 Step ID 不變），恢復時補寫的錯誤沒有這個標記。
  - Gate 的 panic 仍是一般的阻擋：call 沒有執行，`Verdict` 也沒有放標記的地方。`Validator` 的 panic 同理，成為 invalid arguments 錯誤結果。
- **ctx 提供的值**：`StepFrom(ctx).StepID` 在模型呼叫時是它所接續的 Step，在工具呼叫時是它的 `ToolStarted` Step（`Commit` 為它回傳的 ID）；兩者恢復後不變，可作冪等鍵。模型呼叫的不由 Loop 設定，由 `Hooks.PrepareModel` 回傳的 `Model` 以 `WithStep` 設定：session 設為 Head，turn executor 自己決定（第 3 章）。`StepFrom(ctx).Purpose` 標示 Extension 為自己發出的輔助模型呼叫（例如 compaction 摘要）：它與 Agent 自己的呼叫可能接續同一個 Step，middleware、觀察者與冪等鍵要靠它分開。Agent 自己的模型與工具呼叫為空；Kernel 不自行設定，只帶上 `session.AuxModel` 的呼叫者給的值（7.3）。`StepFrom(ctx).Index` 是工具呼叫在 assistant 訊息的 tool call 中的位置（從 0 起）：call ID 可能重複（provider 的錯誤、測試資料），應用程式要對齊自己的紀錄時靠它區分；交給 `Commit` 的 `ToolStarted`、tool result、`Suspend` 事實（`Fact.Index`）也帶同一個值。0 也是有效位置，所以 `Index` 只在 `CallID` 不為空時有意義，而不另設 -1：模型呼叫（包括工具內發出的輔助呼叫）沒有 `CallID`，`Index` 為零值，`StepInfo` 與 `Fact` 的零值不必特別初始化。巢狀呼叫不屬於任何 batch，沿用所在呼叫的 `StepID` 與 `Index`。恢復與 Resume 後仍是原始位置：`Batch.Calls` 依序列出 assistant 訊息的所有 call（已完成的也在內），位置就是 `Index`。session 不記錄它：Body 不變，Step ID 也不變（4.4）。`ResumeFrom(ctx)` 的 Payload 只有暫停的那一層看得到。`ExecuteTool` 是巢狀呼叫（第 8 章）。
- `Annotations` 的零值代表「未標示」，套用 MCP 預設（非唯讀、可能有破壞性、接觸外部世界）。
- **結果不明**：恢復時不能重跑的 call，或工具回傳 wrap 了 `ErrOutcomeUnknown` 的 error，記為結果不明的錯誤結果。標記放在 `Detail`：不新增 Step 欄位，而 `Data` 不寫入 Store，標記要能在恢復後從 Path 判讀。Kernel 因取消而補上的結果（`AbortedResult`）同樣在 `Detail` 標記，`IsAborted` 判讀，畫面才能把「被中止」和「失敗」分開；標記出現之前記錄的結果沒有它，只是一般的錯誤結果；Body 多了這個欄位，同一個 call 新寫入的 aborted 結果與升級前的 Step ID 不同（4.4）。接受這個改變：恢復不會重寫已記錄的 aborted 結果，相同的取消也幾乎不會再從同一步發生、需要合流。
- **進度**：`Progress` 的 partial 是**到目前為止的快照**，取代前一個，不是增量。事件可能遺失（6.4），快照讓即時畫面只要顯示最新一個，不必合併；輸出很長的工具送尾端的視窗。

### 4.4 `session`：Step 與 Store

**Store** 只有三個操作：讀 root → head 的 Path（head 為 `Latest`，即空字串時，取最後寫入的 Step）、以 Step ID 冪等地 `Append`、以 `Child` 開子 Agent 的獨立命名空間（線性）。能列出整棵樹的 Store 另實作選用的 `Tree`：一次讀出命名空間的所有 Step（寫入順序）；Kernel 只讀 Path，不用它。Path 的 head、Append 的 parent 不存在時，回傳 wrap `ErrUnknownStep` 的錯誤，呼叫者用 `errors.Is` 判斷，不比對各實作的訊息。Kernel 編碼的 Body 必須**逐位元組**保存：ID 是對它的雜湊，工具參數也原樣重播給模型，重新編碼 JSON 的 Store（例如 Postgres 的 `jsonb`）會改變模型看到的前綴、讓 prompt cache 失效。應用程式自己 `Append` 的非標準形式（例如帶空白）可能以標準形式讀回（`filestore` 一行一筆 JSON）。`sessiontest.CheckStore` 檢查實作是否符合這些合約（與 `CheckRecovery` 並列），應用程式自己的 Store 也能用。

| Kind | 意義 | 進 context | 寫入者 |
|---|---|---|---|
| `Message` | user / assistant / tool_result；被模型錯誤中斷的 assistant 另帶錯誤 | 是 | `Send`、Kernel |
| `Loadout` | 指令與工具宣告的差異（**模型實際看到的**） | 是（system） | Kernel，呼叫模型前 |
| `Config` | 模型、thinking、section、工具的覆寫 | 否 | `SetModel`、`SetSection`、`SetTools` |
| `ToolStarted` | 即將執行的 call 與（Gate 改寫後的）參數 | 否 | Kernel，執行工具前 |
| `Suspend` | 暫停的 call 與暫停所在的層 | 否 | Kernel |
| `Resume` | 回填的 Payload | 否 | `Resume` |
| `Compaction` | 摘要、保留起點、Loadout 快照 | 是 | `Compact` |
| `ContextEdit` | 對某個 Step 的遮蔽或替換 | 改變投影 | `EditContext` |
| `Custom` | Extension 的資料 | 否 | `AppendCustom` |
| `CustomMessage` | Extension 的資料，帶進 context 的內容 | 是 | `AppendCustom`（帶 Content） |
| `Settled` | 結束原因 | 否 | Kernel，Turn 結束 |

**Step ID 是內容定址的**（`ParentID`、Kind、Body 的雜湊）：恢復後重寫同一步會得到同一個 ID（Append 冪等），同一個 parent 的不同分支也不會衝突。`Send.ID` 記在 user Message 上，同一條 Path 上重複的 `Send` 不會再寫入。

Body 由 Kernel 以 `encoding/json` 的 `Marshal` 編碼。**Body 的 JSON 是穩定的格式**：各 `*Body` 型別（與其中的 `ai` 型別）的欄位名稱與型別只增不改，新版本讀得懂舊的 Body，所以 Store 與應用程式可以不經 Kernel 讀它（例如在 SQL 裡）。新增的選填欄位在零值時省略（例如 `CustomBody` 的 `Usage`），沒有用到它的 Body 位元組不變，ID 也不變。編碼本身（緊湊、依宣告順序、省略空的選填欄位、HTML 跳脫）也固定：ID 是對這些位元組的雜湊，改變編碼（例如不再把 `<` 寫成 `\u003c`）會讓升級後恢復時重寫的 Step 得到新的 ID，從同一步送出相同的內容也不再合流到既有的 child（6.3）。跳脫只影響外觀，解碼結果相同，所以保留。應用程式以 `Step.Message`、`Step.Settled` 讀取；只有 Body 時（例如查詢選出的欄位）用 `DecodeBody`。規則與投影相同：解不開時回報失敗（投影是全函式，略過這種 Step）。

### 4.5 `session`：State

`Project(path, defaults) State` 是純函式。`State.Pending` 也包含已記錄 `Resume`、但尚未重新執行的 call。

**`ToolResults` 是記錄，不是 context**：Extension 的狀態常放在工具結果的 `Detail`（例如 todo 清單），hook 直接從 Path 讀回，不必再複製成 `Custom`（重複儲存，每個 Extension 都要自己轉換）。

- 涵蓋整條 Path：壓縮與 `ContextEdit` 只改變 `Messages`，不影響它；被遮蔽的原文 Extension 仍讀得到。
- 依**寫入順序**：「最後一筆是最新的」；`Messages` 則依 tool call 的原始順序（第 5 章不變量 4）。巢狀呼叫不寫入 transcript，不在其中。

**`ToolCalls` 是每個 tool call 的進度**：Path 上各 assistant 訊息的 tool call，依原始順序，帶著 Path 記錄的狀態（未開始、已開始、暫停、已 `Resume`、有結果）、生效的參數與結果。它與 Kernel 恢復時依據的是同一份投影，畫面不必自己從 `ToolStarted`、`Suspend`、`Resume` 再推一次。有些 provider 在之後的訊息重複使用 call ID：每個 call 各列一筆，與 `ToolResults` 一致。

**`Outcome` 是上一個 Turn 的結束方式**：Path 處於 Settled 時，為最後一個 `Settled` 的 body；之後有新輸入或 `Resume` 就沒有。模型錯誤結束、但 crash 前還沒寫入 `Settled` 的 Path 不回報：那個 `Settled` 由恢復寫入（6.1）。

**`Turn` 是 Path 的投影**，不看 Run 的邊界（crash 會多出 Run），所以恢復後相同。上一個 Turn 停下之後，第一個 user 訊息或 `Resume` 開始新的 Turn（在安全點 ② 套用的 `Resume` 也是，因為那時這批工具已全部停在暫停）；Steer、FollowUp 與 hook 寫入的訊息計入進行中的 Turn。Turn 之間的 `Compact` 不屬於任何 Turn。

**`Usage` 是 Path 記錄的用量**：模型回覆、工具結果，以及 Extension 在 Loop 之外的計費：`Compaction` 與帶 `Usage` 的 `AppendCustom`（例如失敗的摘要：`ai` 連同 error 回傳已計費的 `Usage`，不記錄就會少算）。`Turn.Usage` 只計入 Turn 進行中寫入的；Turn 之間寫入的只在 `Usage`。

**設定的來源**：Builder 提供預設值；`Config` Step 記錄覆寫。覆寫跨 `Open` 保留，並且**跟著分支走**。Extension 應只覆寫自己擁有的 section。

### 4.6 `session`：Command

Command 是**封閉的集合**，框架之外不能新增種類；需要擴充時用 `AppendCustom`。

| Command | 閒置時 `Do` | Run 中 `Do` | Hook 回傳 |
|---|---|---|---|
| `Send` | 寫入 user 訊息；有 call 等待 `Resume` 時回傳 `ErrPending` | `ModeSteer`：下一個安全點 ② 或 ③；`ModeFollowUp`：安全點 ③ | 於該點寫入 |
| `Abort` | 回傳 `ErrNotRunning` | 立即取消 | 立即取消（閒置時 `OnInput` 附帶的無作用） |
| `Resume` | 寫入 `Resume` Step | 下一個安全點 | ✗ |
| `SetModel` / `SetSection` / `SetTools` | 寫入 `Config` Step | 下一個安全點 | 於該點寫入 |
| `Compact` | 寫入 `Compaction` Step | 安全點 ① | 於該點寫入 |
| `EditContext` / `AppendCustom` | 寫入 | 下一個安全點 | 於該點寫入 |
| `Continue` / `End` | ✗ | ✗ | 只限 `AfterIteration`、`BeforeSettle` |

三個安全點：① 呼叫模型前；② 一批工具結束後；③ 準備結束前。這張表就是 `session/command.go` 的 `ruleOf`；改表時兩邊一起改。

- Run 中送來的 `Send{Mode: ModePrompt}` 視同 `ModeFollowUp`。在 ② 寫入的 `Send` 會讓 Loop 再呼叫一次模型。
- 閒置時有 call 等待 `Resume`，應用程式的 `Send` 回傳 `ErrPending`：訊息寫入後只會停在 Path 上，下一次 Run 立即以 suspended 結束，應用程式以為送出了卻等不到回答。已記錄 `Resume`、只等重新執行的 call 不擋。`Send.ID` 已寫入時仍先視為無作用，恢復時重送的輸入照常成功。Hook 回傳的 `Send` 不受影響。
- Run 結束時還沒遇到適用安全點的 Command，在 Run 結束後依閒置規則套用（Run 以 error 結束時也是）。唯一的例外是 `Send`：有 call 等待 `Resume` 時仍寫入。`Do` 已經接受它，這時拒絕沒有人收得到錯誤，等於默默遺失。
- `AfterIteration` 回傳的 `End` 立即寫入 `Settled`（6.1），之後的 Command 與 hook 照常寫在它之後，但不再經過安全點 ②。同一次 `AfterIteration` 中 `End` 優先於 `Continue` 與寫入的 `Send`，多個 `End` 以第一個為準；有 call 等待 `Resume` 時 `End` 無作用。寫在 `Settled` 之後的 user 訊息開始新的 Turn，由下一次 Run 回答。
- 寫入 Path 之後每次呼叫都會失敗的值，寫入前就拒絕（例如 `SetModel` 的 thinking 以 `ai.ChatRequest.Validate` 檢查）；檢查之前已寫入的未知值，投影時視為模型預設，舊 session 照舊能恢復。
- `AppendCustom` 的 `Usage` 記在 Custom Step 上（4.5），預算與觀測從 Path 讀到同一份用量。
- `Resume` 只接受等待中的 CallID。Hook 回傳不合法的 Command 是 Extension 的錯誤，Run 以 error 結束。
- `OnInput` 附帶的 Command 視同 Hook 回傳，且在寫入訊息**之前**全部檢查：只要一個不合法，訊息就不寫入。
- Run 中排隊的 `Resume` 若套用前已失效、`Compact` 若已過期，會被略過；其他排隊 Command 套用失敗時，Run 以 error 結束。

### 4.7 `session`：Extension 與 Builder

Extension 只有 `Install(*Builder) error`。`Install` 只做註冊、不做 I/O；需要的資料在建構 Extension 時就傳入。Builder 提供能力（模型、工具、section、迭代上限、並行上限、工具 fallback 與參數驗證器（4.3），後兩者與其他 `Set*` 一樣以最後一次設定為準），以及**固定 9 個 hook 點**：

| Hook | 時間點 | 能做什麼 |
|---|---|---|
| `OnInput` | `Send` 寫入前 | 改寫訊息、標記已處理、附帶 Command |
| `BeforeRun` | Run 開始 | 回傳 Command；知道 Run 的起因（Input / Resume / Recover） |
| `BeforeModel` | 安全點 ①：每次呼叫模型前；overflow 後的重試前也會執行 | 回傳 Command（壓縮的時機） |
| `WrapModel` | 呼叫模型（含 `AuxModel` 的輔助呼叫） | 暫時的請求轉換（不寫入 Path） |
| `ToolGate` | 參數驗證後，依序執行 | 允許、阻擋、改寫參數、暫停 |
| `WrapTool` | 執行工具 | 包住執行 |
| `AfterIteration` | 一個 Iteration 的結果都寫入後 | 回傳 Command，可含 `Continue` / `End` |
| `BeforeSettle` | Turn 準備結束時 | 回傳 Command，可含 `Continue` / `End`（`End` 優先） |
| `Observe` | 任何事件 | 只觀察 |

- `OnInput` 只處理應用程式送來的 `Send`；Hook 回傳的 `Send` 不再經過 `OnInput`（避免遞迴）。
- Gate 以註冊它的 Extension 名稱命名，這個名稱就是 `Suspend` 記錄的層。
- Hook、middleware、Gate 與 Tool 從 `ctx` 取得當下的 State（唯讀）與生效模型的 `ModelInfo`。Builder 不提供查詢，所以 Install 之間沒有順序依賴。應用程式在閒置時代 Session 執行的程式（例如手動壓縮）以 `Session.Context` 取得同樣的 ctx（State 是當下的快照）。
- `AuxModel(ctx, purpose, m)` 讓 Extension 代 Session 發出的模型呼叫經過 `WrapModel`（7.3）；ctx 不屬於任何 Session 時原樣回傳 `m`。`purpose` 為空是呼叫者的錯誤，以呼叫失敗回報，不 panic。
- 輔助呼叫可能彼此、或與 Agent 的呼叫同時進行（並行的工具；Run 進行中以 `Session.Context` 執行的程式，例如手動壓縮），所以 `WrapModel` 的 middleware 必須能被同時呼叫。

### 4.8 `session`：Session

- `Do` 可從任何 goroutine 呼叫；Run 進行中送來的 Command 先排隊，在安全點套用。同一個 Session 同一時間只能有一個 `Run`。
- 沒有回傳 error 的 `Run` 以恰好一個 `EventDone` 結束，它是最後一個事件，`Reason` 說明原因（`agent.Reason*`、`session.Reason*`，暫停也是）。應用程式只看最後一個事件就知道 Run 怎麼結束，不必另外辨認暫停的事件。
- 模型錯誤（包括 `PrepareModel` 的 `FailTurn` 與恢復時補寫的錯誤）以 `Settled{Reason: "error"}` 結束 Turn，只記在 `EventDone` 的 `Err`，`Run` 不另外回傳 error：Turn 已經結束並記錄，是結果而不是失敗，同一個失敗不報兩次。`Run` 回傳的 error 只留給**沒有結束 Turn 就停下**的失敗，之後沒有 `EventDone`：記錄失敗（`*StoreError`，不再寫入任何 Step，之後以 `Open` + `Run` 恢復）、Hook 回傳不合法的 Command（Extension 的錯誤）、`ErrRunning`。中途 `break` 出 `Run` 的迴圈等同 `Abort`。
- 換分支用 `Checkout`（6.3），不是 Command；開新對話用另一個 Store 命名空間。

### 4.9 `session`：Compact

Kernel 只負責**檢查、寫入與投影**壓縮的結果；何時壓縮、切在哪裡、怎麼摘要都由 Extension 決定（7.5）。寫入前檢查：沒有待回填的 call（`ErrPending`）；`Base` 是最新的 Compaction（`ErrStaleCompaction`：摘要不是依過期的 State 產生的）；保留起點不是 tool result（不切開 tool call 與 result）、前面至少有一則可摘要的訊息。Loadout 快照由 Kernel 計算（7.5），因為只有它知道尚未送出的 section 與工具變動。

**分工**：結構規則（配對、基準、每次呼叫的 overflow 只重試一次）由 Kernel 檢查，寫錯的 Extension 不會讓 Path 失去 tool call 與 result 的配對，也不會無限重試；策略（門檻、保留量、摘要方式、是否先遮蔽工具結果）由 Extension 決定，可以替換或疊加。

---

## 5. Agent Loop

```mermaid
flowchart TD
  OPEN[Open：讀取 Path → Project] --> RUN[Run 開始 → BeforeRun]
  RUN --> P1[安全點 ①：套用排隊的 Command → BeforeModel]
  P1 --> M[必要時 Append Loadout 差異 → WrapModel → 模型串流]
  M -- 該次呼叫首次 ErrContextOverflow --> OV[BeforeModel（Overflow）]
  OV -- 寫入了 Compaction --> M
  OV -- 沒有 --> ERR
  M -- 其他錯誤 --> ERR[有文字時 Append assistant（stopReason=error）→ Append Settled（error）→ Done（Err）]
  M --> S1[Append assistant Message]
  S1 --> TC{有 tool call?}
  TC -- 是 --> G[驗證 → ToolGate（依序）]
  G --> T[Append ToolStarted → WrapTool → 執行 → 依原始順序 Append 結果]
  T --> IT
  TC -- 否 --> IT[AfterIteration（End 立即 Append Settled）→ 沒有 End 時安全點 ②]
  IT --> SUS{有 Suspend 待回填?}
  SUS -- 是 --> PAUSE[Done（suspended，Pending 列出等待的 call）]
  SUS -- 否 --> E{End?}
  E -- 是 --> ENDED[Done]
  E -- 否 --> NX{有工具結果（且非全部 Terminate）或 Continue?}
  NX -- 是 --> P1
  NX -- 否 --> P3{安全點 ③：有排隊的 Send?}
  P3 -- 有 --> P1
  P3 -- 無 --> BS[BeforeSettle]
  BS --> D{Continue 或新的 Send?}
  D -- 是 --> P1
  D -- 否 --> DONE[Append Settled → Done]
```

**不變量：**

1. **每個 tool call 最終都有一個 result**，包括被阻擋、驗證失敗、取消與 ambiguous 的情況。所有 result 齊備之前不呼叫模型；暫停中的 call 以 `Suspend` Step 佔位。
2. **先記錄再前進**：訊息、`ToolStarted`、`Suspend`、`Resume`、`Config`、`Compaction`，以及 hook 回傳的 `End`（`Settled`）都先 Append 成功才繼續；`End` 寫入後的取消不再改寫結束原因。
3. **取消只透過 `ctx`**（`Abort` 也是取消 `ctx`）。以 `context.WithCancelCause` 取消傳給 `Run` 的 ctx、cause 為 `session.AbortError{Reason}`，與 `Do(Abort{Reason})` 相同，記為 `Settled{Reason: "aborted", Error: cause.Error()}`；不同的是在 `Run` 開始前取消也有效，應用程式不必持有 `*Session`、也不必和 Run 的開始搶時間，就能停止它。閒置時的 `Do(Abort)` 回傳 `ErrNotRunning`：沒有 Run 可取消，默默成功會讓應用程式以為已經停住接下來的 Run。取消時，沒有完整結束（沒收到最終 chunk，或以錯誤結束）的 assistant 輸出以 `stopReason=aborted` 記錄，未完成的 call（包括暫停中的）補上 aborted 結果，再寫入 `Settled{Reason: "aborted"}`。被取消中斷的模型呼叫結束時回傳的錯誤原樣放在 `agent.Loop` 回傳的 `Outcome.Err`（常是 provider 回傳的 `context.Canceled`；串流直接停止時是 `ai.ErrIncomplete`），直接使用 Loop 的程式（turn executor，第 3 章）才知道取消時模型的狀況；其他時間點的取消沒有它。它不寫入 Path（訊息仍是 `stopReason=aborted`，Step 不帶錯誤），session 也不轉交：`Settled` 與 `EventDone` 說明的是取消，原因由 cause 提供，那個錯誤多半只是取消的回聲。已完整結束的回覆不因取消降級：照原 `stopReason` 記錄、照常發出 `ModelDone`，再處理取消：它的 tool call 照樣進入 batch，一個都不開始、各得 aborted 結果，與 batch 中途取消時還沒開始的 call 相同；之後不再執行 `AfterIteration`、安全點 ③ 與 `BeforeSettle`，與其他取消一樣，取消後不跑 hook。回覆已經完整送到應用程式，記成被中止會讓 Path 與畫面不一致。模型錯誤會結束 Turn：已收到的文字以 `stopReason=error` 記錄（錯誤一併記在 Step 上，crash 後能寫出相同的 `Settled`），再寫入 `Settled{Reason: "error"}`；沒有文字時不記錄。這則訊息只留非空白的文字：未完成的 tool call 參數可能不完整，**絕不執行**；thinking 可能缺 signature，重播會被拒絕，也丟棄。唯一的例外是同一次模型呼叫首次的 `ErrContextOverflow`：丟棄輸出，再執行一次 `BeforeModel`（帶 Overflow）；hook 寫入了 Compaction 才重試一次，否則以該錯誤結束 Turn。
4. **結果依 assistant 輸出中的原始順序寫入**，與實際執行順序無關。暫停後才回填的結果在 Path 上必然較晚寫入，投影時仍放回原始順序、緊接在它的 tool call 之後。
5. **Run 中的 Command 只在三個安全點套用**；`Abort` 立即生效。
6. **狀態 = `Project(Path)`**。測試要求：在任意一次 Append 之後中斷並恢復，最後的 `Project` 結果必須與不中斷時相同（`sessiontest.CheckRecovery`）。例外有二：同一次 `AfterIteration` 中與 `End` 並存的寫入，以及 `Settled{Reason: "aborted"}` 寫入前 crash 而遺失的取消：取消不在 Path 上，由應用程式在恢復時再取消一次（6.1）。
7. 內建 **`MaxIterations`** 斷路器，`Continue` 也計入。

---

## 6. 耐久、恢復與暫停

### 6.1 恢復

crash 後，應用程式以同一個 Head 再 `Open` 一次，然後呼叫 `Run`（Cause = Recover），Kernel 依 Path 末端的狀態接續。這是 `session` 的恢復；turn executor 不從 harness 的 Step 恢復（第 3 章）。

| Path 末端 | 恢復行為 |
|---|---|
| user 訊息，或某個 Iteration 的所有 tool result 都已齊備 | 呼叫模型（全部 `Terminate` 時改為安全點 ③） |
| assistant 有 tool call，但該 call 沒有 `ToolStarted` | 確定還沒開始：正常執行（驗證 → Gate → 執行） |
| 有 `ToolStarted`，沒有 result | `ReplaySafe`：重跑；`ReplayNever`：記為 ambiguous 錯誤結果，不重跑。名字沒有註冊的工具時依 `FallbackSpec.Replay`；沒有 fallback 時記為 unknown tool 錯誤結果（4.3） |
| 有 `Suspend`，沒有 `Resume` | 立即以 `Done{Reason: "suspended"}` 結束，等待 Resume |
| 有 `Resume`，沒有 result | 從暫停的那一層重新進入（6.2） |
| assistant 為 `stopReason=error`，之後沒有 user 訊息或 `Settled` | 以記錄的錯誤寫入 `Settled{Reason: "error"}`、以帶該錯誤的 `EventDone` 結束，不呼叫模型 |
| Path 剛好停在某個 Iteration 的結尾 | `AfterIteration` 可能還沒執行：先執行它與安全點 ②，再照常前進 |
| assistant 沒有 tool call，之後還有其他 Step，也沒有 `Settled` | 執行安全點 ③ 與 `BeforeSettle` |
| `Settled` | 立即回傳 `EventDone`；有新輸入才繼續 |

**Hook 回傳的 `End` 與 `Continue`。** 只有 Path 剛好停在 Iteration 的結尾，恢復時才會再執行 `AfterIteration`；所以同一次 `AfterIteration` 寫入第一個 Step 之後 crash，其餘的 Command（含之後的 hook）不再執行，是至多一次（`session/hookend_test.go`）。

- **`End` 立即寫入 `Settled`**：之後 crash，恢復時 Turn 已結束、不再呼叫模型，遺失的只有寫在 `Settled` 之後的 Step。不採用「先收集所有 hook 的 Command 再決定」：後註冊的 hook 就看不到前面寫入的結果，改變了依註冊順序疊加的語意。
- **剩下的窗口**：`End` 之前已有寫入（先註冊的 hook，或同一個 hook 中排在 `End` 前的 Command），而 `Settled` 還沒寫入就 crash，恢復時 `End` 遺失。所以回傳 `End` 的 Extension 比在 `AfterIteration` 寫入 Step 的 Extension 先註冊（第 9 章「順序」），同一個 hook 也不在 `End` 之前回傳會寫入的 Command。
- **`Continue` 不是 Step**：寫入之後 crash，恢復依 Path 末端決定：最後是 tool result 或 CustomMessage 時呼叫模型，與 `Continue` 相同；否則進入 `BeforeSettle`，`Continue` 遺失。要可靠地再呼叫一次模型，就先寫入 CustomMessage（9.11）。

**取消也不是 Step。** `Settled{Reason: "aborted"}` 寫入前 crash，取消遺失，恢復照上表依 Path 末端前進。例如取消前已完整結束的回覆（第 5 章不變量 3）已記錄、它的 aborted 結果還沒寫完就 crash：沒有結果的 call 也沒有 `ToolStarted`，恢復時確定還沒開始、照常執行；沒有 tool call 的回覆則是 Path 停在 Iteration 的結尾，照常執行 `AfterIteration` 與之後的安全點。其他取消的窗口也一樣（batch 中途取消之後、以 `stopReason=aborted` 記錄回覆之後 crash）：取消來自 Path 之外，要記錄它就得多一種 Step（第 10 章）。要讓取消在 crash 後仍然有效，應用程式在恢復時再取消一次（以 `AbortError` 取消 `Run` 的 ctx，或由 `BeforeRun` 回傳 `Abort`）；還沒有結果的 call 會得到與沒有中斷時相同的 aborted 結果（`session/run_test.go`）。

### 6.2 暫停與恢復

Tool 或 ToolGate 需要等待外部事件時（使用者回答、人工審批、長時間任務），回傳 `Suspend`。

- **同一批的其他 call 照常執行**；整批結束後，只要還有待回填的項目，Run 就以 `Done{Reason: "suspended"}` 結束，`Pending` 列出等待的 call；Turn 沒有結束，不寫入 `Settled`。應用程式收到外部事件後送出 `Resume`、再呼叫 `Run`，中間可以跨 process 重啟。
- **Resume 從暫停的那一層重新進入**，而不是直接回填結果：「審批後執行」必須能在恢復後真的執行工具。
  - 在 Gate 暫停：重跑該 Gate（帶 Payload）、之後的 Gate，再執行工具；之前的 Gate 不重跑。
  - 在工具暫停：只重跑 WrapTool 與工具（帶 Payload），Gate 不重跑。
- Payload 只有暫停的那一層看得到，由它決定要繼續執行、回傳結果、阻擋，或再次暫停。

### 6.3 分支

每個 Step 帶 `ParentID`，Store 裡的對話是一棵樹；Kernel 只看到從 root 到 Head 的一條線性 Path，不需要理解樹狀結構。`Config`、`ContextEdit`、`Custom` 都在 Path 上，所以**設定與 Extension 狀態都跟著分支走**。分支沒有名字，也不另外記錄。

- **`Checkout` 只在閒置時允許**，和 `Open` 一樣從新的 Path 重新投影，下一次 `Run` 的 Cause 為 Recover；Extension 不重新 `Install`，所以 Extension 的狀態必須放在 Path 上。它不是 Command，Extension 無法在 Run 中換 Head，所以不會重入。
- **目前位置不寫入**：重新 `Open` 空 head 會回到最後寫入的那一步。需要記住位置的應用程式自己保存 Head。
- **空字串的兩種意思**：`Open` 與 `Store.Path` 的空 head 是最後寫入的 Step（`Latest`），`Checkout` 的空 id 是 root（`Root`，下一步開始新的樹）。兩者都是空字串，為了相容不改值，只以具名常數讓呼叫處說清楚是哪一個；要到最後寫入的分支用 `Checkout(LatestLeaf(steps, Root))`。
- **內容定址的合流**：從同一點送出與既有 child 完全相同的內容，會得到同一個 Step ID，Session 直接走進既有的那一步。
- 子 Agent 的 `Child` 命名空間是線性的，不參與分支。
- **列出整棵樹**：`Tree.Steps` 一次讀出所有 Step，`Leaves`（各分支的尾端）、`LatestLeaf`（某一步之後最後寫入的尾端，即「到這個分支的最後」）、`MessageTree`（訊息樹與各訊息的版本）都是對它的純函式。不提供逐節點的 `Children`：應用程式本來就要列出整段對話，逐節點查詢是 N+1 次讀取。`MessageTree` 找上一則訊息時略過其他種類的 Step，所以重新生成的回覆、編輯過的 user 訊息，即使與上一則訊息之間隔著不同的 `Loadout`、`Config`、`Settled`，仍是同一則訊息的版本。`MessageTreeFunc` 以同一條規則只取畫面要顯示的訊息（例如略過 tool call 與結果），被略過的訊息與其他種類的 Step 一樣，不影響上一則與版本的判斷。

### 6.4 事件的耐久性

`Store.Append` 是唯一的耐久點（turn executor 是它的 `Commit`）。需要耐久的對外事件，由 Store 實作在同一個交易中從 Step 衍生、寫入 outbox（Append 以 ID 冪等，重複時不再寫）。**Observer 的事件**可能遺失或重複（它與 Append 不在同一交易），只用於即時畫面、日誌與指標。Observer 不得做耗時工作，否則會拖慢串流（9.6）。

### 6.5 外部 journal 的 Store（設計筆記，未實作）

紀錄由外部 journal（例如後端的事件服務）持有、又要用 `session` 時，可以寫成一個 Store，不新增 Step 種類：

- `Append` = 送出 Step，等 journal 的 ACK 才回傳，先記錄再前進不變；同一個 ID 重送時冪等。
- ID 仍是內容定址的 Step ID（4.4），journal 指定的序號由 Store 自己對應，Kernel 不知道序號。
- `Path` = 從 journal replay，依 `ParentID` 組出 root → head；Body 逐位元組保存，`CheckStore`、`CheckRecovery` 照樣適用。
- 難處一：journal 只接受固定的事件種類時，`Loadout`、`Config`、`Suspend`、`Resume`、`Compaction`、`ContextEdit`、`Custom` 沒有對應，只能包成 journal 原樣保存的不透明 Step 信封；journal 的其他讀者（例如組下一輪歷史的 controller）也要學會解開或略過它。
- 難處二：歷史的權威。上游自己壓縮、改寫跨 Turn 的歷史時，與 `Compaction`、`SetModel`、分支衝突：兩邊都以為自己是唯一的來源。

這兩點都需要 journal 的一方配合。做不到的服務用 turn executor（第 3 章、10.2）。

---

## 7. Context 組裝

每次呼叫模型前，Kernel 依序組裝。送出的 request 形狀如下：

```
[system]    完整 Loadout：生效的 section 依註冊順序串接        ← 穩定前綴（7.1），只在壓縮時改變
[user]      （壓縮過才有）摘要                                  ← 7.5
[user]      ...
[assistant] ... tool call
[tool]      result（依 tool call 的原始順序）
[system]    Loadout 差異（section 或工具啟停有變動時）          ← 附加在尾端，不動前綴（7.1）
[user]      CustomMessage / 新輸入
...
+ Tools：最新 Loadout 的工具宣告（含已停用、保留到下次壓縮的宣告，7.1）
+ WrapModel 的暫時轉換（不寫入 Path，7.3）
```

訊息部分就是 `State.Messages`（7.2）。provider 無法表示對話中途的 system 訊息時，由 `ai` adapter 轉換。

### 7.1 Loadout：指令與工具宣告

- 指令由生效的 section 依註冊順序組成；工具宣告是作用中的工具。
- 第一次呼叫模型時寫入完整的 `Loadout` Step（作為前綴）；之後只在內容變化時寫入**差異**，放在對話尾端。寫入 Path 讓恢復時可重現送出的內容；前綴不變，prompt cache 就不會失效。
- **工具宣告位在 cache 的最前面**，工具清單一變，整段 cache 都失效。因此：
  - **停用保留宣告**：工具不再作用中（停用，或重新 `Open` 時已不存在）時，宣告留在原位，並在尾端附註它已停用；模型仍呼叫它時回傳 unknown tool 錯誤結果（已不存在的工具沒有註冊，設有 fallback 時交給 fallback，4.3）。重新啟用時同樣只附註。工具清單不變，cache 不失效。
  - **新增或變更宣告一定會讓整段 cache 失效**（啟用 `ExposureDeferred` 工具、Description 或 Schema 改變）。需要頻繁切換的工具應一開始就宣告，再以停用控制；大量載入的工具（例如 MCP）適合一次啟用，或改經 codemode 呼叫（第 8 章）。
  - 壓縮本來就會重建前綴，所以 Compaction 的 Loadout 快照會丟棄已停用的宣告（7.5）。
- **每次請求都會變的內容（時間、檢索結果）不要放進 section**：改用 `AppendCustom` 附加在新輸入之後（9.4），或用 `WrapModel` 做暫時注入。
- **暫時不讓模型呼叫工具時，也不要拿掉工具宣告**：改設 `ToolChoiceNone`（9.3 的 `limit`）。

### 7.2 Path 投影

1. 最新一個 `Compaction` 的 Loadout 快照與摘要。
2. 保留起點之後的訊息，以及壓縮之後的所有 Step。
3. 套用 `ContextEdit`：同一個 Target 以最新的為準，原始內容仍留在 Store。
4. `Custom`、`Config`、`ToolStarted` 等不進 context。

歷史中可能出現目前已不存在的工具：原本的呼叫與結果保留；模型只能呼叫 Loadout 中宣告給它、且未停用的工具，其他名稱（包括未啟用的 `ExposureDeferred` 與已停用的工具）一律視為 unknown tool。

`ContextEdit` 的 Omit 不會破壞 tool call 與 result 的配對：作用在 tool result 上時改為 `[omitted]`，作用在帶 tool call 的 assistant 上時只保留 tool call；沒有 tool call 的 assistant 則整則不投影。

### 7.3 WrapModel

最後一關，例如動態注入記憶或遮罩 PII。它的轉換**是暫時的**，不寫入 Path，下一次請求就看不到；需要之後的請求也看得到時，改用 `AppendCustom`（帶 Content）。

**輔助呼叫**：Extension 代 Session 發出的模型呼叫（例如壓縮的摘要）以 `session.AuxModel` 包住，經過同一條 chain、順序與 Agent 的呼叫相同。ctx 帶著呼叫者當下的 State、實際呼叫的模型的 `ModelInfo`，以及 `StepInfo{StepID: 呼叫者的 StepID，沒有時為 State.Head, Purpose}`。middleware 以 `Purpose` 不為空分辨它們：塑形 Agent context 的（注入記憶、RAG、cache key）應直接放行；遮罩、預算與觀察照常作用，PII 遮罩因此也涵蓋送給摘要模型的對話。輔助呼叫可能與 Agent 的呼叫或其他輔助呼叫同時進行（並行的工具、Run 進行中的 `Session.Context`），middleware 必須能被同時呼叫。

取樣、結構化輸出與 cache key 也在這裡逐次設定：它們是每次請求的選項，沒有 Command 或 Step（4.2）；恢復時重新呼叫模型，middleware 同樣會再設定一次。不另設 `context` hook：`ai.ChatRequest` 已是 provider 中立的型別，`WrapModel` 涵蓋同樣的能力。middleware 收到的 `Messages` 與 State 共用：`ai.Normalize` 沒有要丟棄的內容時不複製，因為每次模型呼叫都要正規化整段歷史。要原地修改訊息先 `ChatRequest.Clone`；替換 slice 或 append 不必。

### 7.4 Skill 漸進揭露

Section 只放 Skill 的名稱與摘要，模型需要時再呼叫讀取工具取得全文；Kernel 不需要知道。官方的 `extension/skill` 在 `Open` 前載入清單（`Install` 不做 I/O），全文在模型呼叫工具時才載入並鎖定清單當時的版本，讓模型依據的描述與拿到的內容一致，crash 後重跑也相同。`skill.FS` 只讀 `SKILL.md`，其他格式各自實作 `Source`：只需要一種擴充方式。清單變動時只有差異附加在尾端（7.1）。

### 7.5 壓縮

Kernel 提供的是 `Compact`（4.9）、兩個時機（`BeforeModel`，以及 overflow 時帶 Overflow 的那一次，第 5 章不變量 3）、Compaction 的投影（7.2）與 Loadout 快照：前綴本來就要重建，所以快照取當下應有的 Loadout，尚未送出的變動直接併入，已停用的工具宣告丟棄，其餘宣告維持原本的順序。

其餘是官方的 `extension/compact` 的策略：

- **觸發**：在 `BeforeModel`，以 `State.ContextTokens()`（上一個回覆回報的用量加上之後內容的估算）與 window 扣掉保留量比較；另有手動壓縮與 overflow 恢復。
- **門檻與保留量**有 token 數與相對 window 的比例，兩者都設定時取**較小者**：token 數是大 window 的上限，比例讓小 window 的模型不會因保留量太大而永遠無法壓縮。
- **切點**從尾端往回累計到保留量，不切在 tool result 上；上一次的摘要傳入，做迭代摘要。
- **失敗記在 Path 上**（Custom Step，帶 Turn 起點）：同一個 Turn 內不再自動重試（overflow 恢復除外），crash 恢復後也不會重試，且跟著分支走。
- **失敗也記用量**：摘要失敗時 Func 仍回報已計費的 `Usage`（`compact.Model` 轉交 `ai` 連同 error 回傳的），失敗的 Custom Step 帶著它（4.5），否則 `State.Usage` 與預算少算。`Now` 失敗時把 error 交給應用程式；已計費的另記一種 Custom Step，只為計入用量，不阻止同一個 Turn 的自動壓縮；沒有計費就不寫入。Func panic 沒有用量。
- **無效時不壓縮**：估算壓縮後仍超過門檻時，每個 Iteration 都會再摘要一小段，所以不摘要、視為失敗，交給 overflow 恢復。判斷只依 State 與設定，恢復後結果相同。
- **摘要經過 middleware**：`compact.Model` 以 `session.AuxModel` 呼叫模型（`Purpose` 為 `compact.Purpose`，7.3），自動壓縮與 `Now`（以 `Session.Context` 取得 ctx）都一樣：遮罩、預算、追蹤與 analyzer 都看得到它，LLM Proxy 也為它送冪等鍵（9.1），應用程式不必另外包住摘要模型。自己寫的 Func 呼叫模型時也應經過 `AuxModel`；Session 外呼叫時不變。

---

## 8. Tool 執行

每個 tool call 的處理順序：

1. 解析參數，以 JSON Schema（或 Executor 的 `Validator`）驗證；驗證失敗就回傳錯誤結果。名字沒有註冊的工具、也沒有 fallback 時，回傳 unknown tool 錯誤結果（4.3）。
2. **ToolGate**：依註冊順序執行，看到的是已驗證的參數；可以阻擋、改寫參數（會再驗證一次）或暫停。
3. Append `ToolStarted`。
4. **WrapTool** → `Tool.Call`。
5. 依原始順序 Append 結果。

**並行**：Gate 永遠依原始順序逐一執行，審批不會同時跳出好幾個。可並行的工具是 `ReadOnly` 的，以及標示 `Parallel` 的（會寫入、但與其他呼叫互不影響）；不要為了並行把工具標成 `ReadOnly`，權限類 Extension 依 Annotations 判斷。同一批工具**全部可並行**才並行執行，否則整批依原始順序逐一執行。有並行上限時，`ToolStarted` 仍依原始順序寫入，但在呼叫真正開始前才寫：排隊中的呼叫在 crash 後是「還沒開始」，不會被誤記為 ambiguous。不論並行或逐一執行、有沒有上限，每個 `ToolStarted` 寫入前都檢查 ctx（有上限時，等名額的期間也看 ctx）：檢查到取消的 call 與之後的 call 都不寫入、不執行，得到 aborted 結果；寫入了 `ToolStarted` 的 call 一定進入 WrapTool，即使之後才取消，Path 上的 `ToolStarted` 才能代表「已開始」（6.1）。這些是 Loop 合約（10.1）。要「先記錄開始、再排隊」見 9.2。

**Exposure**：註冊與宣告分開，可延後啟用。`ExposureDirect` 作用中時宣告；`ExposureDeferred` 啟用後才宣告（會讓 prompt cache 失效，7.1），但巢狀呼叫隨時可以呼叫它。沒有「隱藏」：模型與巢狀呼叫都不能呼叫的工具等於沒有註冊，不註冊即可。

**Annotations** 是提示、不經驗證，語意與預設值與 MCP 相同。

**提前結束**：同一批的結果全部 `Terminate` 時，不再呼叫模型，直接進入安全點 ③。

**結果不明就停下**：Kernel 只記錄結果不明（4.3、6.1），之後照常呼叫模型；模型可能把猜測當事實，或重做可能已發生的事。官方的 `extension/uncertain` 改為停下：同一批出現結果不明之後，還沒進入工具的 call 不執行（確定沒有執行，以錯誤結果記錄）；**已在執行的不取消**，因為取消非冪等的工具會製造更多不明的結果。`AfterIteration` 看到結果不明就回傳 `End`；結束只看 Path，crash 後同樣結束（須比在 `AfterIteration` 寫入 Step 的 Extension 先註冊，6.1）。

- **不經 session**：`Stop` 是薄包裝，裝的是兩個不需要 `session` 的元件，turn executor（第 3 章）直接使用：`Skipper` 的 tool middleware 略過 call，它的 `Observe` 從 `EventToolDone` 得知結果不明；`Decide` 是 `AfterIteration` 的決定，只看 `Iteration` 記錄的結果。`Skipper` 每個 batch 之後、每次 Run 之前 `Reset`；batch 開始前已記錄的結果由 `HasRecordedUncertain` 回答：session 從 State 讀，turn executor 從自己的紀錄讀（例如 `Start.Batch`）。`Observe` 必須在 `Emit` 內同步呼叫：它依賴 `EventToolDone` 在下一個 call 開始、等待中的 call 拿到名額之前發出。這個時機不在 10.1 的合約內，是 harness 內部的依賴，由 `extension/uncertain` 的測試固定、與 Loop 一起改；嵌入者只依賴 `Skipper` 的合約。
- **`Mode`**：`ModeEndTurn`（預設）以 `Reason` 結束 Turn；`ModeFailTurn` 讓 Turn 失敗：`Decide` 回傳 wrap `ErrOutcomeUnknown` 的 `FailTurn`，`Loop.Run` 以 `StatusFailed` 結束，給把結果不明當成失敗的上游。同一批有暫停中的 call 時兩種模式都回傳 `End`、Turn 先暫停：Loop 不為暫停中的 call 補結果（10.1 第 8 項），失敗會讓它們沒有 result；`Resume` 之後那一批的 Iteration 仍帶著結果不明，這時才失敗。**`Stop` 沒有 `Mode`，只能結束**：session 的 hook 只能以 `End` 結束 Turn，`Settled` 只有 Reason、沒有錯誤，失敗的 Turn（`Settled{Reason: "error"}` 帶錯誤）只來自 Loop 的模型錯誤。讓下一次模型呼叫失敗（如同 `limit.ErrExhausted`）會先執行安全點 ② 與 `BeforeModel`（寫入排隊的訊息、可能壓縮），`End{Reason: "error"}` 則回報了失敗卻沒有錯誤；從 hook 讓 Turn 失敗需要新的 Command，超出第 10 章的複雜度預算。

**巢狀呼叫**：`agent.ExecuteTool` 走同一條「驗證 → Gate → WrapTool → Tool」，權限檢查不能被它繞過，沒有註冊的名字同樣交給 fallback；它不寫入 transcript，用量加總到外層工具的結果，不能暫停。同時發出的巢狀呼叫套用與同一批相同的並行規則：Gate 一次只跑一個（所以 Gate 不能再呼叫 `ExecuteTool`），不可並行的呼叫獨佔執行。並行上限**每一層各自計算**：共用一個上限時，佔住名額的外層呼叫會等不到自己的巢狀呼叫而死鎖；代價是全部的並行數可能超過上限。

**Codemode**：`extension/codemode` 讓模型寫 JavaScript，經 `ExecuteTool` 呼叫其他工具，只有腳本的輸出進 context；配合 `ExposureDeferred` 可把大量工具留在工具清單之外。腳本的持久資料記在結果的 `Detail`、再轉成 Custom Step，所以跟著分支走、crash 後也在。

**子 Agent**：見 9.8。

---

## 9. 擴充方式

能力（模型、工具、section）以 Builder 註冊；介入流程只用 4.7 的 9 個 hook 點；Extension 狀態放在 Path 上（`Custom`、工具結果的 `Detail`）。

**Kernel 層的元件**：官方 Extension 把不需要 `session` 的部分匯出成 `agent` 的型別（`GateFunc`、`ToolMiddleware`、`ModelMiddleware`、`Observer`，或對 `agent` 型別的決策函式），簽名不要求 `session` 的型別，turn executor 不經 Builder 就能組合（第 3 章列出哪些提供、哪些只能經 `session` 與原因）；寫死的選擇改成選項。`session.Extension` 只是把它們裝進 Builder 的薄包裝，預設與 session 的行為（Step、結束的 Reason）不變；只有真的需要 `session` 的部分（State、Command、`BeforeRun`）留在包裝裡。Extension 套件仍可 import `session`（第 3 章的分層）。

**順序**：middleware 先註冊的在最外層；Gate 與其他 hook 依註冊順序執行。一個 Extension 只有一個位置，它所有的 hook 都依這個位置排序，所以「最先」「最後」這種絕對的要求會互相衝突（`otelsession` 要包住 `uncertain.Stop` 略過 call 的 WrapTool，`Stop` 其實只需要比寫入 Step 的 `AfterIteration` 早）。Extension 只說明相對的限制與原因，由組合根排出滿足全部限制的順序：

| 限制 | 原因 |
|---|---|
| 在 `AfterIteration` 回傳 `End` 的（`uncertain.Stop`、`limit.Limit`、`validate.Reply`）在那裡寫入 Step 的其他 Extension（`validate.Reply`、`codemode.Tool`、`steer.Queue`）之前 | 兩者之間 crash 會遺失 `End`（6.1） |
| `limit.Limit` 在 `AfterIteration` 記錄用量的 Extension 之前 | 用量算進下一次呼叫，Turn 不會在一次沒被告知是最後一次的呼叫之後結束（9.3） |
| 阻擋的 Gate（`policy.Gate`、`limit.Limit`）在要問人的 Gate（`approval.Gate`）之前 | 被擋的呼叫不必問 |
| `approval.Gate` 在只該看到已核准呼叫的 Gate 之前 | 暫停的呼叫到 `Resume` 才往後面的 Gate 走 |
| `otelsession.Tracing` 在它的 span 要涵蓋的 middleware 之前（通常是全部） | span 涵蓋預算讓模型呼叫失敗、逾時讓結果不明、`Stop` 略過的 call（9.6） |
| `analyzer.Analyzer` 在所有 `WrapModel` 之後 | 只有最內層看得到真正送出的 request（9.6） |
| `inject.Inject` 在 `OnInput` 改寫或處理訊息的 Extension 之後 | 注入依改寫後的訊息；排在後面處理掉訊息的 hook 擋不住注入（9.4） |
| 其他壓縮策略（`BeforeModel`）在 `compact.Compactor` 之前 | 後者看到前者寫入後的 State（9.5） |

滿足全部官方 Extension 的一種順序：`otelsession.Tracing`、`uncertain.Stop`、`limit.Limit`、`policy.Gate`、`approval.Gate`、`validate.Reply`、`codemode.Tool`、`steer.Queue`、其餘（模型、工具、section、`inject`、`compact`、`toolresult`、`todo`），最後 `analyzer.Analyzer`。應用程式自己的 Extension 依同樣的限制插入，例如改寫訊息的 `OnInput` 在 `inject` 之前。

### 9.1 模型：路由、重試、備援、代理

路由與代理就是實作 `ai.ChatModel`。重試與備援（`ai/retry`、`ai/fallback`）包住模型，在 `AddModel` 之前組合；Kernel 與 `WrapModel` 只看到一次呼叫。`provider.WithRetry` 在建構時包上 `retry`，四種模型都一樣；adapter 自己不重試（4.2），所以 `Policy` 就是全部的重試。

- 對話只在**第一個帶內容的 Chunk 交出之前**重來：內容一交出，Accumulator 與畫面都已看到，重來會讓回覆重複或前後不一。ctx 已結束或 overflow（交給 Kernel 壓縮）一律不重來。重試沿用同一個 ctx，冪等鍵不變。
- `retry` 依 `RetryAfter` 等待：早送只會再被拒。要求超過上限時**立即放棄**而不是截短：截短的等待注定失敗，放棄則讓外層的 fallback 換另一家。
- 隨機量（`Policy.Jitter`）只作用在退避上，讓同時失敗的 client 錯開；預設 `HalfJitter` 扣掉最多一半。`RetryAfter` 是服務的指示，照原值等待，只和加上隨機量後的退避比較長短。需要固定時程的應用（等價測試、與上游重試協調）用 `NoJitter`，不必為此放棄 `RetryAfter`。`Jitter` 的結果夾在 `[0, MaxDelay]`，所以任何等待都不超過 `MaxDelay`。
- `fallback` 的 `Info()` 取保守值（window 與輸出上限取最小、能力取交集、價格取最高），因為 Kernel 依它決定壓縮與 `MaxTokens`。

**經 LLM Proxy**：Agent 不持有 provider 金鑰時，模型由持有金鑰的服務提供。

- **分層**：協定在 `ai/proxy`，只用標準函式庫，proxy 服務只 import `ai` module 就能實作；`extension/llmproxy` 負責註冊模型與冪等鍵。冪等鍵需要 `agent.StepFrom`，而 `ai` 不能 import `agent`，所以 `ai/proxy` 只留一個 key 函式給上層填入。認證、路由、配額與計量屬於 proxy 自己。
- **協定直接傳 `ai` 型別**，thinking signature、tool call、實際的 provider 與用量都不會在轉換中遺失；錯誤碼在 client 端還原成 `ai` 的錯誤標記，retry 不必認得 proxy。provider、failover 與重試都在 proxy 內，client 只送邏輯模型，不要再包 `ai/retry`。
- **冪等鍵** = Scope + StepID：Agent 在 proxy 回答之後、記錄之前 crash 時，恢復後的呼叫帶同一個鍵，proxy 可以重播，不必重複呼叫 provider 或重複計量。Step ID 是內容定址的，開頭相同的兩段對話會共用，所以要用 Scope（例如對話 ID）分開；沒有 Scope 時不送鍵：寧可不重播，也不要重播錯的回答。輔助呼叫（例如 compaction 摘要）可能與 Agent 下一個呼叫接續同一個 Step，鍵在 Scope 與 StepID 之間加上 `Purpose`，proxy 才不會把摘要當成 Agent 的回答重播，或在摘要進行中拒絕 Agent 的呼叫；沒有 Purpose 時鍵不變，已記錄的呼叫照樣重播。同一 Purpose、接續同一個 Step 的兩個輔助呼叫同時進行時（Run 進行中、與自動壓縮同一個 head 的 `Compactor.Now`；工具以同一 Purpose 並行發出兩個 `AuxModel` 呼叫）共用一個鍵，proxy 會以其中一個的紀錄回答另一個，或在它進行中拒絕（`CodeInProgress`）：這種呼叫要用不同的 Purpose，或以 `Models.Key` 分開。
- **暫時性失敗**：帶錯誤 frame 的回覆由 proxy 的錯誤碼決定，不看 HTTP 狀態（配額的 429 不是暫時性）；沒有 frame 的回覆來自 proxy 前面的 gateway，與 provider 的失敗共用規則。

### 9.2 工具

- `agent/tool` 由參數型別以反射推斷 schema（Kernel 外），輸出的位元組固定，Loadout 不會因此變動。
- **晚綁定的工具**：工具集合在 `Open` 之後才知道時（遠端工具、MCP 重連），以 `SetToolFallback` 接住沒有註冊的名字。它照樣經過 Gate 與 `WrapTool`，錯誤文字由它決定。它沒有宣告，模型要從別處得知這些名字（section、其他工具的結果）。fallback 不是 `ReplaySafe` 時，恢復時開始過的呼叫記為結果不明（6.1）。
- **完整 JSON Schema**：需要 `$ref`、`format`、`if/then/else` 時，以 `SetArgsValidator` 取代內建的子集（4.3）。工具的 `Schema` 仍原樣送給模型。
- **`extension/mcp`**：請求送出後才逾時、取消或斷線時，server 可能已執行，結果記為不明（4.3）。
- **`extension/toolresult`**：`Truncator` 在 `WrapTool` 截斷過大的結果，記錄下來的就是截斷後的結果；完整的輸出由 `Save` 存到別處，模型只看到位置。開頭與結尾都保留，說明放在中間：工具把怎麼結束的寫在結尾（`bash` 的結束碼、工具自己的截斷說明），只留開頭會讓模型看不到失敗的原因。結尾最多占上限的四分之一，且只留完整的行；哪一端更重要只有工具自己知道，由它先截斷（例如 `bash` 保留結尾）。暫停的結果原樣通過。不經 session 時，turn executor 把 `Middleware` 交給 `agent.NewExecutor`；`Truncator` 的欄位就是選項，不另立 `Options` 型別。
- **`extension/web`**：讀取預設拒絕非公開位址（SSRF）。由遠端服務讀取的 Fetcher（`Parallel`）不從本機連線，所以不做這個檢查；代價是模型要讀的網址都會送給該服務。長頁面分段讀：抓到的整頁記在結果的 `Detail`，之後從 `State.ToolResults` 讀回，模型讀到的是同一份內容，跟著分支走，crash 與壓縮後仍在，也不需要另一個儲存；代價是 Store 的大小，由讀取上限控制。
- **先記錄開始、再排隊**：`SetMaxParallelTools`（直接使用 `agent` 時是 `Loop.MaxParallelTools`）的上限讓排隊中的呼叫還沒有 `ToolStarted`（第 8 章）。應用程式要讓排隊的呼叫也算開始（例如它自己的紀錄在排隊前就記下開始），就不設上限，改在 `WrapTool` 排隊：middleware 在 `ToolStarted` 寫入之後才執行。等名額時看 ctx，取消就回傳 `AbortedResult()`；Kernel 寫入前檢查 ctx 不依賴上限，取消後還沒寫入的 call 照樣不執行（10.1 第 4 項）。巢狀呼叫（`ExecuteTool`）也經過 `WrapTool`，佔著名額的外層呼叫等不到自己的巢狀呼叫會死鎖（第 8 章）；巢狀呼叫的 ctx 來自外層工具，所以在交給工具的 ctx 標記已佔名額，看到標記就不再排隊。代價在恢復：排隊中 crash 的 call 已有 `ToolStarted`，`ReplayNever` 的記為 ambiguous、不重跑（6.1）。`uncertain` 的 `Skipper`（`Stop`）也不再保證略過排隊中的 call：它從 `EventToolDone` 得知結果不明，那時 middleware 已放出名額。Kernel 不提供這個 middleware：它只用 `WrapTool` 就能寫（第 10 章的複雜度預算），而它讓 `ReplayNever` 的恢復變差，不該是現成的選項。

### 9.3 權限、審批、預算、遮罩

- **`extension/policy`**：`Decision` 的零值是拒絕，忘了寫決定時失敗在安全的一邊。只擋呼叫、不以 `SetTools` 隱藏被拒絕的工具：hook 拿不到已註冊的工具，對已不存在的工具 `SetTools` 會讓 Run 失敗；不想讓模型看到就不註冊。要問人的 Gate 註冊在它之後。不經 session 時，`Gate.Func` 檢查 pattern、回傳 `Install` 註冊的同一個 `GateFunc`（只看 call 的 spec，不讀 State），turn executor 以 `agent.NamedGate{Name: policy.Name}` 交給 `agent.NewExecutor`：暫停時記錄的 Gate 名字讓 `Resume` 找回暫停的那一層（6.2），它不暫停，所以名字只要與其他 Gate 不同。
- **`extension/approval`**：Gate 暫停需要審批的呼叫。「一律允許」記成 Custom Step，跟著分支走；它寫在 `Resume` 之前，兩者之間 crash 時，恢復後直接核准，不會再問一次。以 call ID 回答（例如 HTTP 請求）用 `RespondTo`：只接受等待審批的 call，決定不會送到別的 Extension 的暫停，「一律允許」記的是 call 實際的工具。
- **`extension/limit`**：到上限時**不直接中斷**：下一次模型呼叫是最後一次，預設保留工具宣告（7.1）、設 `ToolChoiceNone`，仍呼叫的工具由 Gate 阻擋，之後以 `End` 結束；直接結束等於白花已用的預算。`LastCall: LastCallRemoveTools` 改為不帶工具與工具選擇送出，給忽略或拒絕 `ToolChoiceNone` 的模型或上游；代價是那次呼叫失去含工具宣告的 cache 前綴，而且模型或上游要接受有 tool call 與 result、卻沒有工具宣告的歷史：Bedrock 的 adapter 把它們轉成文字，其他 adapter 原樣送出，有些 API 會拒絕。計數都是 Path 的投影（用量含 `Compaction` 與 Custom Step 記錄的，4.5；在 `AfterIteration` 記錄用量的 Extension 要註冊在它之後，否則 Turn 會在一次沒被告知是最後一次的呼叫之後結束），恢復或 `Resume` 重跑 Gate 時不重複計數。輔助呼叫（`AuxModel`，7.3）原樣放行：最後一次呼叫可能正需要壓縮才放得進 context；只有對話預算在 Turn 開始前已用完時，它與 Agent 的呼叫一樣失敗，這個 Turn 沒有呼叫可用，花了也是白花。不設定 Kernel 的斷路器：它是覆寫、最後設定者勝，會蓋掉應用程式的值。
  - 不經 session 時，turn executor 每個 Turn 用一個 `Budget`（`NewBudget(limit, 對話在 Turn 之前的用量)`）：它的計數是 executor 記錄的事實的投影，在 `Commit` 記錄成功後交給 `Record`（assistant 訊息算一次模型呼叫、tool result 算一次工具呼叫，加上各自的用量），對應 session 從 Path 計數；`ModelMiddleware`、`Gate`（以 `limit.Name` 註冊）、`Decide`（`AfterIteration` 回傳，`End` 要勝過其他繼續的決定）與 session 的判斷相同，`Limit.ToolMiddleware` 是同一個逾時 middleware。事實不帶的用量（executor 自己的輔助呼叫、工具在別處計費的，即 session 記在 `Compaction`、Custom Step 的）只有 executor 知道，由它以 `AddUsage` 補上，否則不計入。「這次呼叫是不是最後一次」在 `Record` assistant 訊息時依它之前的計數決定，同樣的事實重新記錄得到同樣的決定，之後 `AddUsage` 的用量只算進下一次呼叫，沒有 session 那條「記錄用量的 Extension 註冊在後」的限制。`Record` 沒看過的訊息中的 call（巢狀呼叫）放行，如同 session；輔助呼叫同樣以 `StepFrom(ctx).Purpose` 分辨。以 `Start` 的 `Batch` 或 `Iteration` 接續 Turn 時，`Budget` 要看過這個 Turn 的事實：暫停後沿用同一個；在另一個 process 接續時，依序把 Turn 已記錄的事實交給 `Record`、在原本的位置 `AddUsage`，重建出的 `Budget` 做出同樣的決定。沒看過 batch 的 assistant 訊息的 `Budget` 不限制那個 batch（Gate 放行它的 call），`Decide` 也不會結束它沒看過的那次呼叫的 Iteration。輔助呼叫與巢狀呼叫的 Gate 在工具執行中進行，所以 `Budget` 可以被同時呼叫。
- 預算從 Path 加總，跨 Turn、跨 crash 都正確；遮罩在 `WrapModel` 改寫請求，不寫入 Path。

### 9.4 系統提示與 RAG

固定指令用 section。檢索結果暫時的在 `WrapModel` 附加；耐久的以 `AppendCustom` 寫入 Path，之後的請求與恢復都看得到。`BeforeRun` 每個 Run 只執行一次，看不到 Run 中的 Steer、FollowUp；要每則訊息都附加時用 `OnInput`，它附帶的 Command 在訊息**之後**寫入。

官方的 `extension/inject` 就是這個做法，目前時間也由它附上（放進 section 會讓 cache 失效，7.1）。訊息與注入是兩個 Step，中間 crash 會遺失注入；訊息仍是 context 的最後一則時，下一次 `Run` 由 `BeforeRun` 補寫，Source 是確定性的話 Path 與不中斷時相同。

### 9.5 壓縮

摘要方式只是 `extension/compact` 的一個函式欄位，不另立摘要器型別。官方提供兩種：`compact.Model` 由模型摘要；`compact/structural` 不呼叫模型，各 Section 依訊息的形狀抽取條目（目標、偏好、檔案、commit、錯誤、對話紀錄），再與上一次摘要的同名 Section 合併。反覆壓縮時模型摘要的是摘要，細節逐次流失；structural 只依各 Section 的保留規則淘汰條目，結果確定、不花費用，代價是不理解內容，推理與原文不會留下。完全不同的策略（例如先以 `EditContext` 遮蔽舊的工具結果、不夠才摘要）自己在 `BeforeModel` 回傳 Command；與 `extension/compact` 一起註冊時，後者看到的是前者寫入後的 State。

### 9.6 觀察

Observer 的事件可能遺失；需要耐久的事件請從 Step 衍生（6.4）。

- **`extension/live`**：Observer 在 Kernel 發出事件的鎖內同步執行，所以 `Publish` 不得阻塞，送不出就丟棄並計數。文字 delta 合併、`EventToolUpdate` 只留最新的快照（4.3），其餘事件依原順序送出。`EventDone` 是 Run 唯一的結束事件（4.8），收到時送出所有等待中的 delta，不留下計時器。重新連線的 client 先從 Store 讀對話，再接即時事件。`Hub` 把一個 Run 的事件分送給多個 client：中途加入的拿到 Store 還沒有的部分當快照：上一個 `EventStepAppended` 之後的文字與 thinking（依 part 合併，之前的已在 Store），以及執行中各工具最新的 `EventToolUpdate`（`EventToolDone` 或 `EventDone` 清除，所以 `Bridge.Filter` 保留 `EventToolUpdate` 時也要保留 `EventToolDone`）；快照與註冊在同一個鎖內，事件不重複也不遺漏；送不出只丟那個 client 的；`Close` 的結束事件在每個 channel 保留一格，一定送達，`Final`、`Done` 也把它交給不訂閱的程式（例如等這個 Run 結束再開下一個），應用程式自己的結果放在它的 `Err`、`Reason`，不必另外保存。thinking 的 `EventTextDelta` 帶 `Redacted`（provider 的不透明資料，不是可以顯示的推理）與 `Part`（同一個回覆裡不同的 part），合併 delta 時不跨 part。
- **`extension/analyzer`**（本機診斷 context 組成與 prompt cache 前綴）註冊在所有 `WrapModel` 之後：只有最內層看得到真正送出的 request；它沒有其他 hook，所以這不限制別的。呼叫只與同一 `Scope`、同一 label 的上一次呼叫比較：輔助呼叫以 `Purpose` 為 label，不與 Agent 的呼叫比較；`Scope` 由應用程式給（例如對話 ID），因為 Step ID 以內容定址，開頭相同的兩個對話從 Path 分不出來，一個 Recorder 服務多個 Session 時各給自己的 `Scope`。provider 的 cache 依內容前綴、跨對話共用，所以另外在保留的紀錄中（最多 `Max` 筆）預測可用的 cache 前綴：同一 Model 與 `CacheKey`、在 cache 存活時間（`CacheTTL`，預設 5 分鐘，只是估計）內結束的呼叫中，工具宣告相同、開頭訊息相同最多的一個，不分 Scope；再與回報的 cache 讀取比較，說明命中、該中未中或無從命中。頁面與 JSON API 回傳整段對話，只聽 loopback 不夠：DNS rebinding 讓瀏覽器裡的網頁以自己的 host 名稱連到 127.0.0.1，所以檢查放在 `Handler` 裡，掛在哪裡都成立：Host 不是 loopback 名稱（`localhost`、`*.localhost`、`127.0.0.0/8`、`::1`）也不在 `AllowedHosts` 的請求一律 403。`Serve` 另外檢查 listener 實際綁定的位址，不是 loopback 就拒絕（`:9000` 綁在所有介面）；`Recorder.OpenLog` 先載入舊紀錄再接著寫入同一個檔案，重啟後仍與上一次比較，寫入錯誤在關閉時回報。
- **`extension/otelsession`**（OpenTelemetry）註冊在它的 span 要涵蓋的 middleware 之前（通常是全部），span 才涵蓋其他 middleware 的作為（例如 `uncertain.Stop` 略過的 call）。`error.type` 用 `ai` 的錯誤分類，跨 provider 一致；內容預設不記。只依賴 OTel API，SDK 由應用程式選。`Conversation`（應用程式給的對話 ID）記為 Run span 與模型 span 的 `gen_ai.conversation.id`；輔助呼叫的模型 span 帶 `agent.call.purpose`，壓縮摘要才不會被當成 Agent 的呼叫。這些屬性加在 `otelmodel` 交給內層的 ctx 裡的 span 上，`ai` module 不必知道 Session。
- Extension 代 Session 發出的模型呼叫（例如壓縮的摘要）經 `session.AuxModel` 同樣經過 `WrapModel`（7.3），觀察的 middleware 不必另外包住那個模型，以 `StepFrom(ctx).Purpose` 分辨它們。

### 9.7 暫停與恢復

長時間任務的工具送出任務後回傳 `Suspend`，任務完成時以 `Resume` 帶回結果；送出以 CallID 去重，工具就能是 `ReplaySafe`。`extension/askuser` 讓模型以問題暫停；**回答由工具驗證**：Payload 可能來自任何地方，所以檢查放在 Resume 後重新進入的工具裡，不合格就再次暫停。以 call ID 回答時（例如 HTTP 請求），`RespondTo` 只接受等待回答的 ask_user call：`Resume` 只檢查 call 是否等待中，不檢查是誰暫停的，回答可能被送到別的 Extension 的暫停（例如審批）。

### 9.8 子 Agent

工具內以 `session.Sub` 開啟子 Session：子 Store 是父 Store 的 `Child(CallID)`，有自己的 Path，crash 後能從中斷處接續，所以工具可以是 `ReplaySafe`。父 Session 的 Gate 與 WrapTool 自動套用在最外層，權限不會被子 Agent 繞過。只有這兩種：父 Session 的 `WrapModel` 與 `Observe`（模型呼叫的預算、遮罩、`otelsession` 的模型 span 與 Run 事件、analyzer）不作用在子 Agent 上，需要時由工具放進傳給 `Sub` 的 Extension。巢狀暫停目前不支援。

### 9.9 執行環境

工具只依賴介面，執行環境（本機、容器、SSH）注入到工具的建構子。官方的本機工具每個 package 只定義自己用到的 `Env` 介面；工具不限制路徑或指令，權限交給 Annotations 與 ToolGate。`Env` 可能已執行指令卻失敗時（例如連線在開始後中斷）要 wrap `ErrOutcomeUnknown`。`find`、`grep` 的 `Env` 一次交出整個搜尋，容器或遠端只要跑一次；本機實作是純 Go，不需安裝外部程式，測試不依賴主機。工具描述只談自己：工具可以單獨安裝，點名其他工具會在沒裝時誤導模型；執行環境的限制（例如沙箱沒有網路）由應用程式以 `bash.Tool.Note` 附加在描述後。`bash.Env` 只有一個 `Exec`，分開接收 stdout 與 stderr：分不開兩者的環境全部寫到 stdout，不必為此另立介面；兩個 writer 可能同時被寫入。

### 9.10 讓 Extension 被擴充

Extension 自己 export Go interface，其他套件實作它就能擴充，不需要框架的註冊機制。例如其他 Extension 實作 `rules.Provider` 就能提供規則，不需要 import `rules`。

### 9.11 Iteration 與結束前的 hook

`AfterIteration` 在下一次呼叫模型前附加資訊；`BeforeSettle` 做結束前檢查，必要時 `Continue`。需要計數的狀態放在 Path 上，crash 後不會歸零，換分支也正確。

- **`extension/todo`**：清單放在工具結果的 `Detail`，從 `State.ToolResults` 讀回（4.5）。
- **`extension/validate`**（截斷、空回覆）：**寫入順序是為了恢復**。提醒先寫：它投影成 user 訊息，恢復時 Kernel 直接呼叫模型（6.1）；漏掉的 `EditContext` 由 `BeforeRun` 補上，內容定址讓 Path 與不中斷時相同。若先寫 `EditContext`，Path 停在沒有 tool call 的 assistant 之後，恢復即結束 Turn。
  - 不經 session 時，turn executor 在 `AfterIteration` 以它 context 的訊息（以這次的回覆結尾）呼叫 `Reply.Decide`：`OmitReply` 時把回覆移出 context，有 `Prompt` 就原文加成 user 訊息，再回傳 `Decision.Control`。計數只看訊息：提醒以全文相同的 user 訊息辨認，空回覆要已移出，所以以同樣的紀錄重建 Turn 得到同樣的決定；session 的 `Install` 把同一個 `Decision` 對應成原本的 Command。截斷的處理不另立選項：`MaxContinues` 已經選擇，預設 0 就是直接以 `ReasonLength` 結束；把截斷當成失敗的上游，由 executor 把 `End` 的 Reason 對應成失敗。
- **`extension/steer`**：`Do(Send{ModeSteer | ModeFollowUp})` 送出後就無法撤回；Queue 把訊息留在自己手上，送出前都能撤回，由 hook 在安全點回傳，語意與 Kernel 的 Steer / FollowUp 相同。Queue 只在記憶體，Session 由應用程式傳入、Extension 不持有。`Drive` 重複 Flush 與 Run，直到 Run 結束後沒有等待的訊息；Run 以暫停、中止或模型錯誤結束時停下，因為再跑一次 Run 也答不了留下的訊息，只會空轉。
  - **結束與 `Push` 的競爭**：驅動者決定「結束還是再跑一次」時，剛好送來的訊息會停在沒有人會跑的 Queue 裡。互動程式的驅動者不結束：`Drive` 回傳後等 `Ready`。會結束的驅動者（伺服器）用 `steer.Runs`（9.13）：檢查與封住 Queue 在同一個鎖內，之後直接對那個 Queue `Push` 回傳 `ErrSealed`。封印不公開：正確使用它就是重寫一個 Runs，而對 Runs 的 Queue 呼叫會破壞它的判斷。
  - **耐久**：選用的 `Journal` 依序記錄每個變動（加入、修改、移除），重啟後以 `Restore` 依加入順序放回，所以 Journal 要保存順序（例如序號欄位）。它在 Queue 的鎖內呼叫，安全點的 hook 等著同一個鎖，所以 `Add` 應是本機的附加寫入（WAL、同一個資料庫的 outbox），不是網路往返。訊息從加入一直保留到出現在對話中為止，重送的訊息以 Send ID 去重，不會寫入兩次。它只讓訊息耐久，不讓多個 process 共用同一個 Queue：在某個 instance 送出的訊息只經由那個 instance 的 Queue 進入 Run。
  - **跨 process 中止**：取消只透過 `ctx`（第 5 章不變量 3），Kernel 也不為此開 goroutine。`WatchAbort` 在 Kernel 外定期詢問應用程式（例如讀資料庫裡另一個 instance 設的旗標），要中止時以 `session.AbortError` 取消傳給 `Run` 或 `Drive` 的 ctx，結果與 `Abort` 相同。

### 9.12 遮蔽歷史內容

`EditContext` 只改變之後的投影，原始內容仍留在 Store。真正刪除原始資料屬於應用層的資料治理。

### 9.13 驅動對話：`steer.Runs`

服務多個對話的應用程式（例如 HTTP 伺服器）都要同一套東西：每個對話同一時間一個 Run、一個 goroutine 以 `Drive` 驅動、一個 `live.Hub` 讓 client 跟上，執行中送來的訊息排進那個 Run，沒有 Run 就開始一個，加上停止、關閉與逾時。這些在每個應用程式手寫一次，都會遇到同樣的競爭（結束與送訊息、停止與開始），所以 `steer.Runs[K]` 在 Kernel 外提供它；Kernel 仍只在並行執行工具時開 goroutine、不持有 Session 的生命週期（第 10 章）。

- **一個 key 一個 Run**：`Push` 在 Run 接受訊息時排進它的 Queue；Run 正在開啟或結束時等它；沒有 Run 時開始一個，訊息以閒置的 `Send` 寫入（有 call 等待 `Resume` 時回傳 `ErrPending`，與 `Do` 相同）。登記在鎖內完成、`Open` 在鎖外，所以同時送來的訊息只開始一個 Run，其餘排進它。`Start` 以應用程式給的輸入（`Resume`、`Checkout` 後的 `Send`）開始 Run，Run 接受訊息時回傳 `ErrRunning`。
- **接不接受訊息就是 Queue 的封印**：Run 開啟中、結束中與 Run 之間 Queue 都封住；「沒有等待的訊息就封住」與 `Push` 在同一個鎖內，不會留下沒人跑的訊息。
- **Queue 跨 Run 保留**：Run 暫停時留下的訊息等下一個 Run（`Resume` 之後才送得進去），只屬於留下時的分支：下一個 Run 開在別的 head 時丟棄，應用程式換分支時以 `Drop` 丟棄。中止、模型錯誤與失敗的 Run 丟棄留下的訊息：它們是送給被中斷的那次工作的，留到之後的 Run 會在使用者沒預期的時候進入對話。
- **應用程式的事交給 hook**：`Open` 開 Session（同時取得跨 instance 的 lease，例如資料庫的租約；失敗就不開始），`Ended` 在下一個 Run 能開始之前釋放它，選用的 `WatchAbort` 讓另一個 instance 停止 Run，`MaxDuration` 以 `AbortError` 中止過長的 Run。`Stop` 中止並等它結束，`Close` 拒絕新的 Run、中止全部並等待。`Open` 與輸入的 ctx 也隨 Run 的停止取消，所以等待 lease 的 `Open` 不會拖住 `Stop`、`Close`。應用程式每個 Run 的狀態以 `*Run` 為 key：`Ended` 收到 `*Run`，而 `Current` 可能在新 Run 的 `Open` 完成前就回傳它。
- **開始失敗也結束 Run**：`Open` 或輸入失敗（例如有 call 等待 `Resume` 時的 `ErrPending`）、甚至 panic 時，Run 一樣解除登記、關閉 Hub，否則這個 key 會一直被佔住；panic 與 Tool、Compact 的一樣轉成錯誤，由 `Push`、`Start` 回傳。
- **Hub 的結束事件**是最後一個 `EventDone`，或 Reason 為 `steer.ReasonFailed`、帶錯誤的 `EventDone`（`Drive` 回報的失敗，例如 `*StoreError`，或 `Open`、輸入的錯誤），應用程式依它的 Reason 與 `Err` 對應自己的結果；已在開啟時訂閱的 client 因此看得到開始失敗。開始時失敗的 Run 不丟棄等待的訊息：Session 沒有跑，訊息仍屬於原本的分支。
- **Queue 由 Runs 擁有**：封印是 Runs 判斷「有沒有 Run 接受訊息」的依據，所以不公開；應用程式只能經由 `Runs.Push` 送訊息、列出、修改與撤回，不能 `Flush`。Runs 建立的 Queue 沒有 `Journal`，`Open` 也不能 `Restore`：分支檢查會把放回的訊息當成別的分支留下的而丟棄，而清除在 Runs 的全域鎖內進行，慢的 Journal 會拖住所有對話。
- 不做：保存 Head（目前位置仍由應用程式保存，第 10 章）、跨 instance 共用 Queue（9.11）、Runs 的訊息耐久（Journal）。

---

## 10. 刻意不做的事

| 不做 | 原因 / 替代方式 |
|---|---|
| Service Graph、DI 容器 | 在組合根以建構子注入 |
| 可自訂的 hook 類型與優先級 | hook 點固定為 9 個（4.7）；順序就是註冊順序 |
| 自訂 Command 種類 | Command 是封閉集合（4.6）；需要時用 `AppendCustom` |
| 可變的 Session handle 給 Extension | Extension 以回傳 Command 操作，由型別保證沒有重入、死鎖 |
| Manifest 與權限宣告 | 內嵌程式擋不住；授權應在真正執行副作用的服務上做 |
| 外部程序、WASM Extension | 用一個呼叫遠端的 Tool 或 Model 即可 |
| Kernel 內的 Host / Session 生命週期 | 狀態都在 Store；`Open` 很便宜，長壽資源由應用程式持有。每個對話一個 Run 的驅動在 Kernel 外、選用（`steer.Runs`，9.13） |
| 分支名稱、目前分支的持久化、開新對話 | 分支以樹的尾端表示，需要時由應用程式保存 Head；新對話用另一個 Store 命名空間 |
| UI、slash 指令、YAML 設定、多租戶、對外 I/O | 屬於應用層；應用程式的 `[]Extension` 就是設定，Command 的授權在呼叫 `Do` 前檢查 |
| 連網更新模型目錄 | 建構模型不做 I/O、結果可重現 |
| 可組合的 tool fallback 或參數驗證器（chain、依名字註冊多個） | 一個 Executor 各只有一個，後設定的覆蓋前者（4.7）；要分派就在那一個 `ToolFunc` 或 `ArgsValidator` 裡分派 |
| 決定 panic 是否結束 Turn 的 Executor 或 Loop 選項 | panic 轉成可辨認的錯誤（4.3），策略由 Extension（`AfterIteration` 看到 `IsPanicked` 時回傳 `End`）或呼叫者（`errors.Is(err, ErrModelPanicked)`）決定 |
| 取樣、結構化輸出的 Command 或 Step | 每次請求的選項由 `WrapModel` 逐次設定（7.3），恢復後同樣會設定；各家不一致的參數由 adapter 的選項帶 |
| 以 provider 的 API 計算 token | 以上一次回覆回報的用量為基準、只估算尾端；估少了由 overflow 觸發壓縮後重試。每次呼叫多一次網路往返與失敗點，且每個 wrapper 都得轉發 |
| 需要憑證鏈或資源生命週期的 provider 功能（Vertex AI、Gemini explicit cache） | 與「API 不讀環境變數、建構模型不做 I/O」相衝，或屬於應用程式的資源管理 |
| 不經 `session` 的 State、Command，或為 turn executor 新增 Step 種類 | turn executor 的紀錄屬於它自己的 `Commit` 與上游（第 3 章）；需要這些就用 `session`，紀錄在別處時用自訂 Store（6.5） |
| 承諾 10.1 以外的 Loop 行為 | 其他都是內部行為，可以隨 `session` 的需要改變 |

**複雜度預算**（Review 準則）：

- 能用 Model、Tool、Gate、middleware、hook、Observer 實現的功能，**不修改 Kernel**。
- 能用既有的 Command 加 Step 種類表達的功能，**不新增 Command 或 Step 種類**。
- 取代管線中固定一步的 Executor 選項（4.3 的 `Fallback`、`Validator`）**不算 hook 點**：每個 Executor 只有一個值，沒有順序也不組合，Extension 不多一個介入流程的位置；它們處理的 call 仍經過原本的 `ToolGate`、`WrapTool`、`Observe`。只有在既有 hook 點做不到時才加這類選項（見決策紀錄）。

### 10.1 Loop 合約

直接使用 `agent` 的程式（turn executor，第 3 章）除了型別與 godoc 寫明的合約（例如 `Hooks` 各方法何時被呼叫、`Outcome` 各欄位），只能依賴下列行為。兩者都沒寫的是內部行為，例如 Loop 在哪些點檢查 ctx（第 4、8 項以外）、第 12 項以外的事件時機、錯誤結果的文字。改變列出的任何一項都是不相容的 API 變更（semver 的 breaking change），要和這張表、固定它的測試一起改。測試在 `agent/agent_test.go` 與 `agent/contract_test.go`（以 `agent/agenttest` 的 `Recorder` 記錄事實）。

| # | 保證 | 固定它的測試 |
|---|---|---|
| 1 | **先記錄再前進**：assistant 訊息、`ToolStarted`、tool result、`Suspend` 都先交給 `Commit`，成功才前進。一個 Iteration 的順序：assistant；Gate 暫停的 `Suspend`；並行的一批先寫完所有 `ToolStarted` 再寫 result，逐一執行時每個 call 依序寫 `ToolStarted`、result；result（或工具暫停的 `Suspend`）依原始順序。`Commit` 回傳 error 時 `Run`、`RunBatch` 以它結束，不再呼叫 `Commit` | `TestLoop_Run`、`TestExecutor_RunBatch_index`、`TestExecutor_RunBatch_started`；失敗後停下：`TestLoop_Run_commitFailed`、`TestExecutor_RunBatch_commitFailed` |
| 2 | **`Commit` 的呼叫方式**：一次只有一個，都在執行 `Run`、`RunBatch` 的 goroutine 上，並行的工具也不例外。ctx 是 `Run` 的 ctx（batch 中是 `ToolContext` 衍生的），記錄取消之後的事實（aborted 的回覆與結果、取消前已在執行的工具的結果）時已取消：`Commit` 不能因此拒絕記錄（session 以 `context.WithoutCancel` 寫入） | 一次一個：`TestExecutor_RunBatch_index`（`-race`，`Commit` 不加鎖）；取消後仍呼叫：`TestLoop_Run_cancelledAtFinalChunk`；ctx 已取消：`TestLoop_Run_commitAfterCancel` |
| 3 | **`StepInfo`**：工具呼叫的 `StepFrom(ctx).StepID` 是 `Commit` 為它的 `ToolStarted` 回傳的 ID，已有 `ToolStarted`、恢復時重跑的 call 是 `BatchCall.StartedID`；模型呼叫的 `StepInfo` 不由 Loop 設定（4.3） | `TestLoop_Run`；`StartedID`：`TestExecutor_RunBatch_startedID` |
| 4 | **`ToolStarted` 依原始順序、寫入前檢查 ctx**：不論並行或逐一、有沒有 `MaxParallelTools`；檢查到取消的 call 與之後的不寫入、不執行、得 aborted 結果；寫入了 `ToolStarted` 的一定進入 WrapTool；等名額的 call 還沒有 `ToolStarted`（第 8 章） | `TestExecutor_RunBatch_started`、`TestExecutor_RunBatch_queued` |
| 5 | **Gate**：新的 call 先驗證參數，再依註冊順序執行 Gate，改寫的參數再驗證一次；一批的 Gate 一次一個 call、依原始順序，都在任何 `ToolStarted` 之前 | 註冊順序：`TestResumeFrom`；再驗證：`TestExecutor_RunBatch_fallback`、`TestExecutor_RunBatch_argsValidator`；一批的順序：`TestExecutor_RunBatch_gateOrder` |
| 6 | **空 schema 接受任何 JSON**：`Schema` 為空時合法的 JSON 都通過（空參數視為 `{}`）；`ValidateArgs` 解不開的是 invalid arguments，但不保證所有不合法的 JSON 都被拒絕（例如 `{}}` 會通過） | `TestValidateArgs_emptySchema`、`TestValidateArgs` |
| 7 | **結果的標記**：`IsAborted`、`IsAmbiguous`（`ResultFromError` 對 wrap `ErrOutcomeUnknown` 的 error 也標記）、`IsPanicked` 讀 `Detail` 的標記，`Fact.Detail` 帶著它。`RunBatch` 回傳的 `isAborted` 就是 `ctx.Err() != nil` | `TestIsAborted`、`TestIsAmbiguous`、`TestIsPanicked`、`TestExecutor_RunBatch_started`、`TestLoop_Run_cancelledAtFinalChunk` |
| 8 | **完整的回覆不因取消降級**：收到最終 chunk 的回覆照原 `stopReason` Commit、發出 `EventModelDone`，它的 tool call 各得 aborted 結果；沒有完整結束的以 `StopAborted` Commit（沒有內容時不 Commit），tool call 同樣各得 aborted 結果。取消後不再開始工具，也不執行 `AfterIteration` 與 `BeforeSettle`，以 `StatusAborted` 結束。Loop **不**為這些 call 補 aborted 結果：取消前已在 Gate 或工具暫停的，以及 ctx 在開始前就已取消的 `Start.Batch`、`Control.Batch`；`Outcome` 也不列出它們。第 5 章不變量 3 的「暫停中的也補上」是 session 在這之後做的（`abortUnfinishedCalls`），turn executor 要自己做（第 3 章） | `TestLoop_Run_cancelledAtFinalChunk`；沒有補上的 call：`TestLoop_Run_cancelLeavesCallsOpen` |
| 9 | **取消時的模型錯誤**：`StatusAborted` 的 `Outcome.Err` 是被取消中斷的模型呼叫結束時回傳的錯誤，原樣（串流直接停止時是 `ai.ErrIncomplete`），其他時間點的取消為 nil；它不交給 `Commit` | `TestLoop_Run_abortedErr` |
| 10 | **模型 panic**：未取消時以 `StatusFailed` 結束，`Outcome.Err` wrap `ErrModelPanicked`，文字是 `model panicked: <值>`；已收到的文字以 `StopError` Commit，`Fact.Err` 是同一個錯誤。取消時依第 8、9 項，`Outcome.Err` 同樣 wrap 它 | `TestLoop_Run_modelPanicked`；取消時：`TestLoop_Run_modelPanickedWhenCancelled` |
| 11 | **`Index`**：`Fact.Index` 與 `StepInfo.Index` 是 call 在 assistant 訊息的 tool call 中的位置，`ToolStarted`、result、`Suspend` 都帶；與 call ID 是否重複、執行順序、是否恢復無關；巢狀呼叫沿用外層的（4.3） | `TestExecutor_RunBatch_index`、`TestLoop_Run_cancelledAtFinalChunk` |
| 12 | **`EventTextDelta` 同步發出**：在交出該 chunk 的 `yield` 內、取下一個 chunk 之前呼叫 `Emit`；一次模型呼叫的所有 delta 都在它的 assistant `Commit` 與 `EventModelDone` 之前 | `TestLoop_Run_textDeltaSynchronous` |
| 13 | **Executor 選項**：零值的 `ExecutorOptions` 與 `NewExecutor` 相同；`Fallback` 只接住沒有註冊的名字（已註冊但不能呼叫的仍是 unknown tool），照常經過驗證、Gate、`ToolStarted`、WrapTool 與事件，恢復時依 `FallbackSpec.Replay`；`Validator` 取代 batch、巢狀、fallback 與 Gate 改寫後的內建驗證，它的 panic 是 invalid arguments（4.3） | `TestExecutor_RunBatch_fallback`、`TestExecutor_RunBatch_argsValidator` |

### 10.2 為什麼支援 turn executor，而不只讓 Store 可替換

另一個做法是只支援 `session`，紀錄在別處的服務實作自己的 Store（6.5）。對一類服務這是錯配：紀錄是後端持有的 journal，序號由後端指定、事件種類固定；跨 Turn 的歷史由 controller 持有、自己壓縮；服務不在本機從 crash 恢復。`session` 的核心價值（持有歷史、從 Path 恢復、分支、壓縮）在那裡不是用不到，就是與上游的權威衝突，Store 只剩把 Step 包成不透明信封的轉接。它們要的是 Loop 與 Executor，以及「先記錄再前進」，而這與「等外部 ACK 再前進」相同。`agent` 本來就不碰 Store、只靠 `Commit`（第 3 章），所以正式支援它的代價只是 10.1 的承諾與測試，`session` 不變。官方 Extension 的決定與 middleware 以不需要 `session` 的 Kernel 層元件提供給它（第 3 章列出），`session.Extension` 是包在外面的薄包裝，同樣不改變 `session`。

DeepSeek Harness 只做對話執行環境這個角色：日誌是唯一的事實來源，持久化是可替換的 seam（[research/deepseek-harness-session.md](research/deepseek-harness-session.md)），對應我們的 `session` + Store。它沒有 turn executor 的入口，外部 journal 只能寫成持久化的 provider，也就是 6.5 的路。

---

## 附錄：決策紀錄

各章已寫明理由的決策不在此重複。

| 決策 | 原因 |
|---|---|
| 新增 `session` 層，應用程式與 Extension 用同一組 Command | 「使用者能做的，Extension 也能做」由結構自然產生，而不是逐項開放 |
| 新增 `BeforeModel` hook（第 9 個） | 壓縮必須在每次呼叫模型前判斷，`BeforeRun`、`AfterIteration` 蓋不到所有呼叫；overflow 恢復也需要一個能寫入 Step 的時機。`WrapModel` 的轉換不寫入 Path，不能用 |
| 新增 `AfterIteration` / `BeforeSettle` 並可回傳 `Continue` / `End` | 「結束前檢查」「改檔後 lint」原本只能在應用程式中實作 |
| 模型層叫 `ai`，對話模型叫 `ChatModel`；四種模型各自一個介面 | 模型層也容納分類、圖片、embedding，`llm` 不再準確，`ai.Model` 會被讀成總稱；合併介面會逼實作替不支援的方法寫空殼 |
| 文件是一種 `Part` | 與圖片一樣跟著訊息走、需要重播與正規化，沿用同一套 transcript 修正與儲存 |
| 新增 `steer.Runs`（原本列為不做的 Host 生命週期） | 應用程式各自手寫同樣的登記、驅動 goroutine 與 Hub，也各自踩到結束與送訊息的競爭；它在 Kernel 外、只組合既有的 `Queue`、`Drive`、`Hub`，Kernel 只為並行工具開 goroutine、不持有 Session，都不變 |
| Executor 選項 `Fallback`、`Validator`（`SetToolFallback`、`SetArgsValidator`），不新增 hook 點 | 未知工具與參數錯誤在 Gate 與 `ToolStarted` 之前就決定，Gate、`WrapTool` 都看不到這些 call，無法以既有 hook 點實作。晚綁定的工具需要它們走正常管線，需要完整 JSON Schema 的應用原本只能讓 spec 不帶 schema、在工具內驗證。兩者只取代固定的一步（未知工具的結果、子集驗證），不是可疊加的 chain，預設不變。只有沒註冊的名字交給 fallback（而不是「沒註冊或不在作用中」），因為停用與 Exposure 的限制不能被它繞過 |
| 輔助模型呼叫經過 `WrapModel`（`AuxModel` + `Purpose`），不新增 hook 點 | 壓縮摘要等呼叫原本繞過 middleware：每個基礎設施 Extension 各自附上包裝、要應用程式手動疊，`WrapModel` 的 PII 遮罩不套用在送給摘要模型的對話，預算也擋不住。新 hook 點超出複雜度預算（第 10 章），且遮罩與預算必須能作用在這些呼叫上，不只是觀察；沿用同一條 chain，再以 `Purpose` 讓塑形 Agent context 的 middleware 放行 |
| 官方 Extension 匯出不需要 `session` 的 Kernel 層元件，`session.Extension` 只是薄包裝（第 3 章、第 9 章） | turn executor 不經 Builder，只以 `session.Extension` 提供的決定（結果不明、預算、截斷）它只能重寫一份，行為會分岔。元件只用 `agent` 的型別，不新增 hook 點、Command 或 Step 種類，session 的 Step 與結束的 Reason 不變；做的就是 `session` 的事的 Extension 不拆（第 3 章列出原因） |
| `ai/otelmodel`、`ai/aitest` 放在 `ai` 下 | 放置規則：只用 `ai` module 的服務（LLM Proxy）不裝框架也能追蹤與測試 |
| provider adapter 用官方 SDK（沒有官方 Go SDK 的協定例外） | 不自行維護 HTTP/SSE 協定；SDK 會讀環境變數時，adapter 明確給每個設定，金鑰不會交給別的 provider |
