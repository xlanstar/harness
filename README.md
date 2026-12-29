# harness

一個用 Go 寫的 Agent Framework，核心很小，其他功能都是 Extension。

- **Kernel 只做一件事**：執行 Agent Loop，在模型和工具之間來回，直到這一輪結束。
- **其他一切都是 Extension**：模型、工具、Prompt、壓縮、權限、觀測都可以替換或疊加。
- **狀態都寫在紀錄裡**：每一步都先寫入 Store 再往下走。crash、暫停、分支之後，都從紀錄精確恢復。

## 安裝

需要 Go 1.27.3 以上。

```sh
go get github.com/xlanstar/harness@latest
```

只需要模型層（例如 LLM Proxy 服務）時，可以只依賴獨立的 `ai` module：

```sh
go get github.com/xlanstar/harness/ai@latest
```

兩個 module 分開打 tag：根 module 用 `vX.Y.Z`，`ai` 用 `ai/vX.Y.Z`。

## 功能

### 四種模型

`ai` 定義四種與 provider 無關的模型介面。四者各自獨立，不互相擴充，因為合約不同：只有對話會串流、帶歷史與工具。

| 種類 | 介面 | 用途 | Provider |
|---|---|---|---|
| **對話** | `ai.ChatModel` | Agent Loop 的主模型：串流文字、thinking、tool call | Anthropic（含 Claude 訂閱帳號）、OpenAI、OpenAI Codex（ChatGPT 訂閱帳號）、Azure OpenAI、OpenRouter、Amazon Bedrock、Google Gemini、DeepSeek、OpenAI 相容伺服器（vLLM、llama.cpp、Ollama…） |
| **分類決策** | `ai.ClassifierModel` | 對一份 JSON 狀態（可附圖片）一次問多個問題：選擇題、評分題、是非題，答案都是機率與信心度。適合路由、審核、品質判斷 | OpenAI Decisions API（GPT-6 Luna）、TypeSafe System One（Jev）、OpenRouter 的決策模型、llama.cpp `/v1/systemone`；任何 Chat Completions 模型也能讀 logprobs 來分類 |
| **圖片** | `ai.ImageModel` | 依文字生成圖片，或附上參考圖片來編輯 | OpenAI Images API |
| **Embedding** | `ai.EmbeddingModel` | 把文字轉成向量，用於檢索與分群 | OpenAI Embeddings API |

四種模型共用的能力：

- **依名稱選模型**：`provider.FromEnv`、`ClassifierFromEnv`、`ImageFromEnv`、`EmbeddingFromEnv` 讓使用者在執行時選 provider 與模型，金鑰只從環境變數讀取。自己持有金鑰的程式（例如每個租戶一把）用 `provider.New`：金鑰與端點只取自參數，不讀環境變數。一次呼叫就是一次嘗試，SDK 自己的重試一律關閉；要重試就加上 `provider.WithRetry`（`ai/retry`）。
- **訂閱帳號**：Anthropic 與 OpenAI 都能用訂閱帳號的 OAuth token，消耗訂閱的額度而不是 API 計費。`ai/oauth` 提供共通的登入（authorization code + PKCE）、保存與自動 refresh，provider 只描述自己的 OAuth client。Claude（Pro、Max）：`claude setup-token` 產生的 token 放在 `CLAUDE_CODE_OAUTH_TOKEN`（或任何 Anthropic 金鑰變數）；沒有設定時，`provider.FromEnv("anthropic", …)` 讀 Claude Code 登入留下的 `~/.claude/.credentials.json`，快到期時自動 refresh 並寫回；請求以 Claude Code 的身分送出。ChatGPT（Plus、Pro…）：`openai-codex` provider（`ai/provider/openaicodex`）讀 `OPENAI_CODEX_TOKEN`，沒有設定時讀 Codex CLI 登入（`codex login`）留下的 `~/.codex/auth.json`，同樣自動 refresh。不想依賴 CLI 時，用 `oauth.Login` 搭配 `anthropic.OAuthConfig()` 或 `openaicodex.OAuthConfig()` 自己登入，存進對應的檔案。回報的成本是同樣用量在 API 的價格。
- **包裝器**：`ai/retry` 重試暫時性失敗（指數退避）；`ai/fallback` 依序改用下一個模型（例如另一家 provider）；`ai/otelmodel` 用 OpenTelemetry 記錄每次呼叫。對話模型只在回覆內容開始之前重試或切換，畫面上不會出現重複的內容。
- **統一的錯誤分類**：context 超限（`ErrContextOverflow`，Kernel 會壓縮後重試）、暫時性失敗（`ErrTransient`）、拒答（`ErrRefused`），用 `errors.Is` 判斷。
- **用量與成本**：每次呼叫回報實際回應的 provider 與 model、token 用量與美元成本；provider 回報實際收費時（OpenRouter）以它為準。
- **跨 provider 的對話**：同一段歷史可以中途換模型（`SetModel`）。thinking signature、tool call ID、圖片會依目標 API 正規化。
- **LLM Proxy**：`ai/proxy` 定義一份協定，讓 Agent 不持有任何 provider 金鑰，四種模型都由 proxy 提供。協定帶冪等鍵，crash 之後重送不會重複計費。
- **獨立 module**：只需要 LLM 的服務（例如 proxy）可以只依賴 `ai`，不會帶進框架的其他依賴。

### Kernel：Agent Loop 與 Session

- **耐久執行**：每個事實都先寫入 Store 再往下走。非冪等的工具在執行前先記錄 `ToolStarted`，crash 之後從最後一步接續，不會重跑已經產生效果的呼叫。
- **暫停與恢復**：工具可以暫停（例如等人審批、等使用者回答），暫停本身也是紀錄。程式可以先結束，之後再 `Resume`。
- **分支**：對話是一棵樹，`Checkout` 可以回到任何一步重問，新舊版本並存。
- **操作就是值**：送訊息、中止、切模型、改系統提示、開關工具、壓縮、遮蔽歷史內容，都是 `Command`。應用程式與 Extension 用同一組 Command，並在固定的安全點套用。
- **工作中插話**：`ModeSteer` 在目前這批工具結束後插入，`ModeFollowUp` 在 Agent 準備結束時插入。
- **工具執行**：參數依 JSON Schema 驗證；唯讀工具自動並行；ToolGate 可以阻擋、改寫參數或暫停；middleware 可以疊加。`agent/tool` 從 Go 函式的參數型別推斷 schema。
- **巢狀呼叫與子 Agent**：工具可以呼叫其他工具（`agent.ExecuteTool`），也可以開子 Session（`session.Sub`），兩者都同樣經過父 Session 的 Gate 與 middleware。
- **Store**：內建 `memstore`（記憶體）與 `filestore`（append-only JSON Lines、每筆 fsync），也可以自己實作 `session.Store`。
- **兩個入口**：自己持有對話歷史的應用程式用 `session`（紀錄在別處時實作自己的 Store）。歷史由上游持有、每個請求跑一個 Turn 的服務可以直接用 `agent.Loop`，以自己的 `Commit` 記錄每個事實（例如等外部 ACK 再前進），但沒有 State、Command、壓縮、分支與恢復。可以依賴的行為見 [design doc 10.1](docs/design.md#101-loop-合約)。測試時以 `agent/agenttest` 的 `Recorder` 當 `Commit`，依序檢查記錄的事實。完整的 turn executor 見 [`examples/servicehost`](examples/servicehost/)。

### 官方 Extension

官方 Extension 與自訂 Extension 用同一套 API，按需要挑選組合。

**觀測與診斷**

| Extension | 功能 |
|---|---|
| [`analyzer`](extension/analyzer/) | **Context 分析**：記錄每次模型呼叫並提供網頁介面，顯示 context 裡有什麼：<br>・依類別估算 token（工具宣告、system、user、assistant、thinking、tool call、tool result、圖片）<br>・與上一次 request 比較前綴，指出 prompt cache 在哪裡失效、原因是什麼（工具宣告改變、壓縮、訊息被改寫）<br>・cache 命中率、context window 使用率、成本、首個 chunk 與總耗時<br>・request 的 cache key，以及距同一 label 上一次呼叫結束的間隔（provider 的 cache 數分鐘後就過期）<br>・從所有保留的呼叫（含其他對話）預測可用的 cache 前綴，與回報的 cache 讀取比較：命中、有前綴卻未命中、沒有前綴，或來源不明的命中<br>・每個系統提示 section 的 token 數、新增或變動，以及它在 request 中的位置<br>記錄可以存成 JSON Lines 再載回，重啟之後仍能和上一次比較 |
| [`otelsession`](extension/otelsession/) | OpenTelemetry trace：模型呼叫、工具執行、子 Agent 各有 span，依 GenAI semantic conventions |
| [`live`](extension/live/) | 把事件轉送到 UI、SSE、websocket；先合併零碎的串流 delta 再送出。中途加入的 client 從進行中的回覆、thinking 與工具進度接續 |

**Context 管理**

| Extension | 功能 |
|---|---|
| [`compact`](extension/compact/) | 自動壓縮長對話：決定時機與切點，用模型產生摘要；context 超限時壓縮後重試。[`structural`](extension/compact/structural/) 不呼叫模型，確定性地抽取目標、檔案、commit、錯誤等段落，可自訂 Section |
| [`toolresult`](extension/toolresult/) | 截斷過大的工具結果，並告訴模型完整輸出在哪裡 |
| [`rules`](extension/rules/) | 把應用程式與各 Extension 的規則合併成一個系統提示 section |
| [`skill`](extension/skill/) | Skill 漸進揭露：系統提示只列名稱與描述，需要時才載入完整內容；來源可以是 embed.FS、目錄或資料庫 |
| [`inject`](extension/inject/) | 在每則訊息後附加 context（目前時間、記憶、工作區狀態），附加在尾端，不破壞 prompt cache |

**工具**

| Extension | 功能 |
|---|---|
| [`read`](extension/read/)、[`ls`](extension/ls/)、[`find`](extension/find/)、[`grep`](extension/grep/)、[`write`](extension/write/)、[`edit`](extension/edit/)、[`bash`](extension/bash/) | Coding Agent 的檔案與 shell 工具（參考 pi）。`find`、`grep` 以純 Go 實作並遵守 `.gitignore`；執行環境可以換成容器或遠端 |
| [`web`](extension/web/) | `web_search`（Parallel、Brave、Tavily、Exa、Serper、Perplexity、Jina、SearXNG、DuckDuckGo，可依序備援）與 `web_fetch`（HTML 轉 Markdown、長頁分段、阻擋內網位址以防 SSRF；也可改由 Parallel Extract 讀取 JS 頁面與 PDF） |
| [`mcp`](extension/mcp/) | 接上 Model Context Protocol server 的工具（stdio、Streamable HTTP、SSE） |
| [`codemode`](extension/codemode/) | 讓模型寫 JavaScript 呼叫其他工具：串接、並行、過濾大量結果，只把輸出交給模型 |
| [`todo`](extension/todo/) | 長任務的待辦清單，還有未完成項目時提醒模型繼續 |
| [`askuser`](extension/askuser/) | 模型向使用者提問並暫停等待回答，程式重啟後仍能接續 |

**安全與控制**

| Extension | 功能 |
|---|---|
| [`approval`](extension/approval/) | 工具呼叫先暫停，等人核准；可以在終端機回答，也可以從 HTTP 請求回答 |
| [`policy`](extension/policy/) | 依規則允許或拒絕工具（名稱 glob、Annotations），巢狀呼叫與子 Agent 也適用 |
| [`limit`](extension/limit/) | 限制一個 Turn 的模型呼叫次數、工具呼叫次數、token、成本與工具執行時間；達到上限時讓模型用現有資訊收尾 |
| [`validate`](extension/validate/) | 回覆因輸出上限被截斷時自動接續，回覆為空時重試 |
| [`uncertain`](extension/uncertain/) | 工具結果不明（例如送出後逾時）時立即結束 Turn，避免重複產生效果 |

**互動與模型來源**

| Extension | 功能 |
|---|---|
| [`steer`](extension/steer/) | 使用者在 Agent 工作中插話，訊息排隊期間可以查看、修改、撤回；排隊的訊息可以耐久保存，Run 也可以從另一個 process 中止；伺服器以 `Runs` 驅動每個對話（一個 Run、一個 goroutine、一個 `live.Hub`） |
| [`llmproxy`](extension/llmproxy/) | 從 LLM Proxy 的目錄註冊模型，並自動帶冪等鍵 |


## 文件地圖

| 想知道 | 看這裡 |
|---|---|
| 完整設計、不變量與決策理由 | [docs/design.md](docs/design.md) |
| 可以直接執行的範例 App | [examples/](examples/)（從 `hello`、`chat` 開始） |

## 程式碼地圖

| 目錄 | 內容 |
|---|---|
| [`ai/`](ai/) | 模型層（獨立 module）：訊息格式、`ChatModel` 介面、各家 provider |
| [`agent/`](agent/) | Kernel：Loop、Tool、Gate、事件 |
| [`session/`](session/) | Kernel：Step、Store、Command、Session |
| [`extension/`](extension/) | 官方 Extension：mcp、skill、compact、bash、approval… |
| [`examples/`](examples/) | 完整的 Agent App，每個都是單一 `main.go` |
