# Pi：pi-tui、pi-telemetry 與 evals

> 研究對象：earendil-works/pi @ babe30a（pi-coding-agent 1.4.0）。本文件只描述 Pi，不屬於本框架設計；本框架見 [design.md](../design.md)。
> 系列索引：[pi-overview.md](pi-overview.md)

這份文件整理 Pi 三個「圍繞核心」的 package：負責終端畫面的 `@earendil-works/pi-tui`，提供不綁廠商遙測契約的 `@earendil-works/pi-telemetry`，以及做行為評測的 `packages/evals`。三者都不碰 agent loop，但都體現 Pi 的同一套取向：契約要小，實作可以替換，用可測量的計數守住效能與成本。

---

## 1. 全景

| Package | 責任 | 誰依賴它 | 主要來源 |
|---|---|---|---|
| `pi-tui` | 元件模型、差異渲染、輸入解析、焦點、overlay、keybinding 註冊表、原生剪貼簿與修飾鍵 | `pi-coding-agent`（interactive mode、extension UI） | `packages/tui/src/tui.ts`、`tui-main-screen.ts`、`tui-alt-screen.ts`、`keybindings.ts`、`terminal.ts` |
| `pi-telemetry` | span／metric／propagation 契約、no-op 與 in-memory 參考實作、typed schema、adapter conformance | `pi-ai`、`chord`、`pi-durable` | `packages/telemetry/src/{index,memory,metrics,noop,render}.ts`、`src/testing/` |
| `evals` | 用 `vitest-evals` 跑真模型的行為評測，比較「有文件／沒文件」兩組 | 不被依賴（開發工具） | `packages/evals/src/{cli,docker,plan,report,harness}.ts` |

```mermaid
flowchart LR
  subgraph coding-agent
    IM[InteractiveMode] --> TR[createInteractiveTui]
    EXT[Extension ctx.ui] --> IM
  end
  TR --> TUI[pi-tui TUI 介面]
  TUI --> MS[TuiMainScreen]
  TUI --> AS[TuiAltScreen]
  MS & AS --> TERM[Terminal / ProcessTerminal]
  TERM --> NATIVE[native/*.node]
  AI[pi-ai observeModelRequest] --> TEL[pi-telemetry 契約]
  CHORD[chord Context.telemetry] --> TEL
  DUR[pi-durable schema] --> TEL
  TEL --> MEM[InMemoryTelemetryContext]
  TEL --> SQL[chord/telemetry-sqlite]
```

---

## 2. pi-tui 的元件模型

### 2.1 Component 契約：「給寬度，回傳行陣列」

`packages/tui/src/tui.ts` 的 `Component` 只有一個必要的繪製方法：`render(width): string[]`，另外有 `invalidate()`，以及選用的 `handleInput`、`handleMouse`、`capturesViewportInput`、`wantsKeyRelease`。沒有 virtual DOM，也沒有 retained 的 cell buffer。元件直接輸出帶 ANSI 的字串行。

**問題**：若讓元件自己寫終端，捲動、overlay 與差異比對都沒辦法統一處理。
**解法**：元件只能回傳「行」，由 TUI 決定寫到哪裡。這帶來幾條不變量：

| 不變量 | 理由／後果 |
|---|---|
| 每一行的可見寬度 ≤ `width` | Main screen 遇到超寬的行會寫 `pi-tui-crash.log`、`stop()` 後丟出例外（`tui-main-screen.ts`）；Alt screen 則用 `sliceByColumn` 截斷，不中斷（`tui-alt-screen.ts` `doRender`）。寬度要用 `visibleWidth()`、`truncateToWidth()` 量 cell，不能用字串長度 |
| 每行結尾一律附加 SGR reset 與 OSC 8 reset（`applyLineResets`） | 樣式不會跨行。元件需要逐行重套樣式，換來的好處是差異比對可以只重寫單一行 |
| `invalidate()` 必須清空快取 | 主題切換時會呼叫 `ui.invalidate()`。若把帶色碼的字串存在狀態裡，色碼就會殘留（`packages/coding-agent/docs/tui.md`） |
| 元件自行依 `(width, content)` 快取 | TUI 每一幀都會呼叫 `render`，快取責任在元件身上（README 的 `CachedComponent` 範例；`Markdown` 內建快取） |

游標也走同一條管線。`Focusable` 元件在游標位置輸出零寬的 APC 標記 `CURSOR_MARKER`（`\x1b_pi:c\x07`）。TUI 每一幀掃描並移除這個標記，再把硬體游標移到該處，讓 IME 候選窗出現在正確位置；畫面上看到的則是 `renderFakeCursor()` 畫的反白假游標。容器若包著 `Input` 或 `Editor`，必須把 `focused` 傳給子元件，否則中日韓輸入法的候選窗位置會錯。

### 2.2 一個 `TUI` 介面，兩種 renderer

`TUI`（`tui.ts`）負責元件樹、焦點、overlay、輸入監聽、render 排程與終端色彩查詢。`TuiBase` 實作共用部分，子類只需實作 `doRender()`：

| | `TuiMainScreen`（regular） | `TuiAltScreen`（fullscreen） |
|---|---|---|
| 畫面所在 | 主緩衝區，保留終端 scrollback | `\x1b[?1049h` 備用緩衝區，固定高度 viewport |
| 捲動由誰負責 | 終端 | 應用程式（`ScrollView`、wheel 加速、PageUp、OSC 133 prompt 跳轉、搜尋） |
| 滑鼠 | 不攔截（終端要用來選取與捲動） | SGR mouse，hit-test、drag capture、選取後以 OSC 52 複製、OSC 8 連結點擊 |
| 版面 | 單一文件，由上往下接 | `setLayoutRoot()`，搭配 `VStack`／`HStack` 的 basis／grow／shrink 與 `ScrollView` |
| 差異單位 | 行（與上一幀的整份文件比） | viewport 的列（逐列以 `CSI row;1H` 定位重寫） |
| 結束時 | 畫面留在原處 | 回到主緩衝區並輸出完整的最終文件 |

`VStack`、`HStack` 與 `ScrollView` 的約束式版面刻意只在 alt screen 生效（README 說明，main screen 的 scrollback 屬於終端）。layout 幾何每一幀重建，元件實例則保留，所以元件內的行快取仍然有效。直接對 layout 元件呼叫 `render(width)` 會得到不受高度限制的完整文件，離開 fullscreen 時印出的就是這份。

---

## 3. 渲染管線：差異渲染與同步輸出

```
requestRender() ──nextTick──► scheduleRender（距上次 ≥16ms 才畫；之間的請求合併）
handleInput 後 ─────────────► requestImmediateRender（取消節流計時器，下一個 tick 就畫）
                                   │
doRender():  render(width) → resolveFakeCursors → compositeOverlays
             → extractCursorPosition → applyLineResets → 與 previousLines 比較
             → BoundedTerminalWriter（1 MiB 分塊）包在 \x1b[?2026h … \x1b[?2026l 中
```

**Main screen 的策略**（`tui-main-screen.ts` `doRender`）：

| 情況 | 動作 |
|---|---|
| 第一次 render | 直接輸出全部行，不清畫面 |
| 寬度改變 | 全部重繪（重新換行），清掉 scrollback（`\x1b[3J`） |
| 高度改變 | 全部重繪；Termux 例外，因為它的軟鍵盤每次開關都會改高度，若重繪，整段歷史會重播一次 |
| 第一個變動行在上一幀 viewport 之上 | 全部重繪。已經捲進 scrollback 的內容沒辦法用游標移動改寫 |
| `clearOnShrink` 開啟、內容變短且沒有 overlay | 全部重繪（預設關閉，避免慢速終端重繪太多次） |
| 其他 | 移到第一個變動行，只重寫 `firstChanged..lastChanged`，多出的舊行逐行清除 |

「只重寫變動區段」的動機寫在程式註解裡：spinner 動畫只改一行，不必把後面的內容全部重寫一遍。Kitty 圖片佔用多列，變動範圍會擴大到整張圖；若預清除會造成捲動，就退回全部重繪。`fullRedraws` 計數器對外公開，`packages/coding-agent/test/edit-tool-no-full-redraw.test.ts` 用它斷言「edit 工具的結果落定時不觸發全部重繪」，等於把效能退化寫成測試。

**Synchronized output**：兩種 renderer 的每次寫出都包在 CSI `?2026h`／`?2026l` 之間。支援這個模式的終端會把整批更新當成一次原子的畫面替換，所以不會閃爍。輸出經過 `BoundedTerminalWriter` 分成 1 MiB 的塊，而且不切開 surrogate pair，避免一次完整重繪組出超過 V8 上限的字串。

**Alt screen** 合成的步驟更多：搜尋高亮 → 「跳到最新訊息」指示 → overlay → 選取反白 → flash。合成後逐列與 `previousScreen` 比較，尺寸改變才全部重繪。WezTerm 搭配 Kitty 圖片時，若之後寫入的列碰到圖片所在的 cell，圖片會被抹掉，所以圖片放到最後畫。iTerm2 的協定不能刪除或裁切 placement，因此 alt screen 在 iTerm2 上一律改用文字佔位。

除錯用的環境變數有 `PI_TUI_WRITE_LOG`（記錄原始 ANSI 串流）、`PI_TUI_DEBUG_REDRAW=1`（記錄每次全部重繪的原因）與 `PI_TUI_DEBUG=1`。

---

## 4. 輸入、焦點與 overlay

### 4.1 輸入管線

```
stdin(raw) → StdinBuffer（拼回被拆開的 escape 序列；bracketed paste 包成一整段）
  → ProcessTerminal：吞掉 Kitty 協定協商、OSC 7501 program status 回覆；
                     Apple Terminal／Windows 的 "\r" + 原生 Shift 狀態 → Shift+Enter
  → TuiBase.handleTerminalInput：
      ① 吞掉終端色彩查詢與 light/dark 通知的回覆
      ② inputListeners 依序執行：可以 consume，也可以改寫 data（extension 的 onTerminalInput 走這裡）
      ③ cell size 回覆、Shift+Ctrl+D 除錯鍵
      ④ overlay 焦點修正（見 4.2）
      ⑤ 過濾 key release（除非元件設了 wantsKeyRelease）→ focused.handleInput(data)
      ⑥ requestImmediateRender()
```

`StdinBuffer`（改寫自 OpenTUI）要解決的問題是：一個 SGR 滑鼠序列可能分成 `\x1b`、`[<35`、`;20;5m` 三次 `data` 事件到達。逐段處理的話，`\x1b` 會被誤判成 Escape 鍵。單獨一個 ESC 預設等 10ms，未完成的序列最多等 50ms。啟動時，`ProcessTerminal` 先送出 Kitty keyboard protocol 查詢（flags 1|2|4），後面接一個 DA1 查詢當哨兵：DA1 回覆比 Kitty 回覆先到，就表示終端不支援 Kitty，改用 `modifyOtherKeys`，所以不需要等啟動逾時。

焦點刻意簡化：TUI 只記一個 `focusedComponent`，按鍵不冒泡，也沒有 capture 階段。元件要把不處理的鍵轉給誰，由元件自己決定。例如 `CustomEditor` 先處理 app 動作，剩下的再呼叫 `super.handleInput`。

### 4.2 Overlay 堆疊與焦點還原

`showOverlay(component, options)` 把一筆紀錄推進 `overlayStack`，並記下當時的焦點（`preFocus`）。除非指定 `nonCapturing`，否則焦點會移到 overlay。位置的決定順序是：絕對 `row`／`col` > 百分比 > `anchor`，`margin` 最後把結果夾在畫面內；`visible(w,h)` 每一幀求值，讓 overlay 可以依終端大小顯示或隱藏。

困難在於「暫時把焦點交給別人」。**例子**：一個長駐的 overlay 有焦點時，程式彈出一個暫時的選單取走焦點；選單關閉後，焦點應該回到 overlay，而不是 overlay 底下的編輯器。`TuiBase` 用一個小型狀態機 `overlayFocusRestore` 處理：`inactive`／`eligible`／`blocked{blockedBy, resume}`。每次有輸入，若焦點不在 overlay，就依這個狀態把焦點收回 overlay，或交給 `unfocus({target})` 指定的對象；若 overlay 因 resize 或 `visible()` 而不可見，焦點會改到最上層可見的 overlay 或 `preFocus`。移除 overlay 時，指向它的 `preFocus` 鏈會被接到它自己的 `preFocus`（`retargetOverlayPreFocus`），避免焦點落到已經卸載的元件上。

---

## 5. Keybindings：可設定的規則

**模型**：每個快捷鍵都是具名動作（`tui.editor.cursorUp`、`app.session.new`…），定義為 `{ defaultKeys, description }`。`pi-tui` 的 `Keybindings` interface 是空殼註冊表，下游以 TypeScript declaration merging 擴充：

```ts
// packages/coding-agent/src/core/keybindings.ts
declare module "@earendil-works/pi-tui" { interface Keybindings extends AppKeybindings {} }
```

如此一來，`keybindings.matches(data, "app.model.select")` 在編譯期就會檢查動作名稱，`pi-tui` 也不必認識 app 層的動作。

| 規則 | 實作位置 |
|---|---|
| 使用者設定是**逐動作取代**，不是附加；空陣列 `[]` 表示停用 | `KeybindingsManager.rebuild()`：`userKeys === undefined ? default : user` |
| 衝突只在「使用者自己指定的鍵」之間計算，與預設值重疊不算衝突 | `userClaims` → `getConflicts()` |
| 未知的動作 id 直接忽略；值不合 schema 的項目丟棄 | `toKeybindingsConfig`（TypeBox `Compile`） |
| 舊名稱自動遷移（`cursorUp` → `tui.editor.cursorUp`），新名稱優先 | `KEYBINDING_NAME_MIGRATIONS` |
| 依平台給預設值（Windows／WSL 的 undo、search、prompt 跳轉不同；Windows 沒有 `app.suspend`） | `useWindowsKeybindings()` |
| `/reload` 重讀 `<agent-dir>/keybindings.json` | `KeybindingsManager.reload()` |

**同一個鍵的優先序**不集中在設定裡，而是寫在消費端的程式碼中（`docs/keybindings.md`、`custom-editor.ts`）：extension shortcut 先於一切；autocomplete 開著時，`tui.select.page*` 先於 app 動作；明確綁定的 history 動作先於 app 動作（因此可以把 Ctrl+P 從切換模型改成瀏覽歷史）；fullscreen 的 `tui.altScreen.*` 先於編輯器，但焦點在 overlay 或 `capturesViewportInput` 的清單上時，捲動鍵會改給它們。

取捨：`getKeybindings()`／`setKeybindings()` 是模組層級的全域單例，`TuiAltScreen` 直接從這裡讀；主題 `theme` 也是 module-level 的 Proxy。對 CLI 來說這樣很方便，但同一個 process 裡無法同時存在兩套設定。

---

## 6. Native 部分

`packages/tui/native/{darwin,linux,win32}` 是很小的 N-API 模組（C／Objective-C），預先編好 x64 與 arm64 版本。`native-platform.ts` 用 `createRequire` 載入，載入失敗就回傳 `undefined`，由呼叫端退回純 JS 或命令列做法。

| 平台 | 提供 | 為什麼需要原生 |
|---|---|---|
| darwin（AppKit） | 修飾鍵狀態、非同步讀取剪貼簿的文字、圖片與檔案路徑 | Apple Terminal 的 Shift+Enter 也只送 `\r`，要問系統 Shift 是否按著才分得出來；Finder 複製的檔案只有原生 API 拿得到路徑 |
| linux（X11 `libxcb`） | 非同步讀取剪貼簿的文字與圖片，等待有上限 | 只在有 `DISPLAY` 時載入，模組延遲到第一次讀取才開啟 display。Wayland 用 `wl-paste`；寫入一律走命令列或 OSC 52，以保住 clipboard ownership |
| win32（`kernel32`／`user32`） | `enableVirtualTerminalInput`、修飾鍵狀態、剪貼簿讀寫 | `setRawMode` 會重設 console mode，必須事後開啟 VT input，Shift+Tab 這類組合鍵才保得住修飾鍵；Shift+Enter 的判斷方式同 darwin |

coding-agent 的 `app.clipboard.pasteImage`（`utils/clipboard*.ts`）是剪貼簿的主要使用者。模組載入結果會快取，display 是否可用則不快取，因為斷線的 display 可能恢復。

---

## 7. 效能取捨一覽

| 選擇 | 得到 | 代價 |
|---|---|---|
| 字串行作為唯一的繪製結果 | 元件容易寫，差異比對只要比字串是否相等 | 每幀都要對整棵樹呼叫 `render`，快取全靠元件自己 |
| 以「第一個／最後一個變動行」為範圍，而非逐 cell 比對 | 實作簡單，spinner 這類單行更新便宜 | 變動行在 scrollback 中就只能全部重繪 |
| 16ms 節流，但輸入走 immediate render | 串流 token 時不會塞爆終端；打字延遲低（註解：Windows 上 `setTimeout(0)` 可能拖到 16ms） | 兩條排程路徑，必須互相取消 |
| Main screen 遇到超寬行直接 crash | 元件寫錯立刻被發現，附完整的行 dump | 使用者看到的是崩潰；alt screen 改為截斷 |
| 色彩轉換不快取（OKLCH 較貴） | 色彩模組沒有狀態 | 要求元件把顏色預先轉成 `rgbColor` 再重用 |

---

## 8. coding-agent interactive mode 如何使用 pi-tui

**一棵元件樹，可以換 renderer。** `packages/coding-agent/src/modes/interactive/tui-renderer.ts` 的 `createInteractiveTui()` 是組合根：依 `tuiMode` 建立 `TuiMainScreen` 或 `TuiAltScreen`，並注入主題化的搜尋樣式、OSC 8 開瀏覽器、剪貼簿等 callback。`InteractiveMode.switchTuiMode()`（`interactive-mode.ts`）在執行期切換 regular 與 fullscreen：記下 children、焦點與 main-screen 的 render state（`captureRenderState()`），停止舊 renderer 時用 `preserveScreen` 保留畫面，接著把同一批元件掛到新 renderer 上，再 `invalidate()` 並還原焦點。有 overlay 時拒絕切換。元件持有的 `ui` 是 `createInteractiveTuiReference()` 產生的 Proxy，每次呼叫都轉給「目前的」renderer，所以元件不需要知道 renderer 換過。

**版面**：`chat-viewport.ts` 的 `createChatViewport()` 組出 fullscreen 的版面根：

```
VStack
├─ ScrollView(document, follow:"end", primary)   basis 0, grow 1    ← transcript
└─ VStack (dock, basis auto)
   ├─ pendingMessages ├─ status ├─ widgetsAbove? ├─ editor(minSize 3) ├─ widgetsBelow? └─ footer
```

Regular mode 用同樣的容器，依序 `addChild`。

**事件 → 元件**：`InteractiveMode.subscribeToAgent()` 訂閱 `AgentSession` 的事件。`message_start`（assistant）建立 `AssistantMessageComponent`；`message_update` 更新內容，並為串流中的 tool call 預先建立 `ToolExecutionComponent`；`tool_execution_start`／`update`／`end` 更新同一個元件（以 `toolCallId` 對應，巢狀呼叫看 `parentToolCallId`，畫在父列內）。每個分支結束時呼叫 `ui.requestRender()`，多次請求由 TUI 合併。TUI 只是 session 事件的消費者，不持有對話狀態。

**主題**：`theme/theme-controller.ts` 啟動時用 OSC 10／11／4 加 DA1 哨兵查詢終端色彩（最多等 100ms，晚到的回覆仍會套用），並訂閱 light/dark 切換通知（`?2031`）。內建的 `system` 主題從終端的 16 色取色相，再調整亮度以滿足 WCAG 4.5:1 對比（`docs/themes.md`）。主題變動 → `ui.invalidate()` → 所有元件快取失效。主題 JSON 是嚴格 schema，支援 hex、OKLCH、OKHSL、256 色索引、變數與「終端預設色」`""`。

---

## 9. Extension 如何貢獻 UI

`ExtensionUIContext`（`packages/coding-agent/src/core/extensions/types.ts`）由各 mode 各自實作：interactive 畫在 TUI 上；RPC 把多數呼叫轉成 `extension_ui_request` 交給 host，但 `custom()` 直接回傳 `undefined`（`modes/rpc/rpc-mode.ts`）；runner 的預設 UI 也是空實作。所以 extension 必須先檢查 `ctx.mode === "tui"`。

| 需求 | 介面 | 說明 |
|---|---|---|
| 選擇／確認／輸入／多行編輯 | `select`、`confirm`、`input`、`editor` | 不用寫元件；RPC mode 也能用 |
| 不阻塞的回饋 | `notify`、`setStatus(key, text)`、`setWorkingMessage`／`setWorkingIndicator` | status 以 key 合併，顯示在 footer |
| 編輯器旁的常駐內容 | `setWidget(key, lines \| factory, {placement})` | 放在 `aboveEditor`／`belowEditor` |
| 取代 header、footer、編輯器 | `setHeader`、`setFooter(factory(tui, theme, footerData))`、`setEditorComponent` | 編輯器應繼承 `CustomEditor`，不處理的鍵交給 `super.handleInput`，app 快捷鍵才不會失效 |
| 暫時的全畫面或 overlay | `custom(factory(tui, theme, keybindings, done), {overlay, overlayOptions, onHandle, blocked})` | 呼叫 `done(result)` 時 resolve 並 dispose；不要自己 `hide()` |
| 工具或訊息的呈現 | `ToolDefinition.renderCall`／`renderResult`、`registerMessageRenderer`、`registerEntryRenderer` | 回傳 `Component` |
| 原始輸入、補全、快捷鍵 | `onTerminalInput`（掛到 TUI 的 inputListeners）、`addAutocompleteProvider(wrap)`、`registerShortcut` | 補全 provider 以 decorator 方式疊加 |

設計重點：extension 拿到的是注入進來的 `tui`、`theme` 與 `keybindings`，文件明說「不要在 extension 內再建一個 terminal renderer」。這讓主題切換、keybinding 設定與 renderer 切換都能自動套用到 extension 元件。`blocked: {kind: "question" | "permission" | "auth"}` 透過 OSC 7501 讓支援的終端顯示「pi 正在等你」。這是 UI 層的狀態，不是 session 狀態。

---

## 10. pi-telemetry

### 10.1 問題與立場

**問題**：pi-ai、chord、durable 都需要 trace 與 metric，但若直接依賴 OpenTelemetry，瀏覽器、worker、Bun 與只想在測試裡數計數的人都得跟著帶進整套 SDK，也會引入 OTel 的 ambient context（Node 上是 `AsyncLocalStorage`）。
**立場**（`packages/telemetry/README.md`）：只定義 vendor-neutral 的契約，不提供 exporter，不保存全域 current span，不依賴任何後端。父 span 一律以參數**明確傳遞**。

### 10.2 契約

```ts
interface TelemetryContext { metrics?; propagation?;
  startSpan<T>(opts, cb: (span: TelemetrySpan) => T | Promise<T>): Promise<T> }
interface TelemetrySpan extends TelemetryContext { addLink; addEvent; setAttributes; setStatus }
```

| 規則（adapter 必須遵守） | 理由 |
|---|---|
| 沒有公開的 `end()`；callback 的值或 promise 落定時 span 才結束 | 不會漏關 span，也沒有「end 之後再寫」的競態 |
| callback 同步呼叫且只呼叫一次；回傳值與 rejection 原樣保留（同步 throw 轉成 rejected promise） | 加上遙測不改變程式語意 |
| 正常完成記 `ok`，throw 記 error，除非已明確 `setStatus`；多次 `setStatus` 以最後一次為準 | 「預期中的失敗」可以用回傳值表達 |
| `setAttributes` 合併，`undefined` 忽略；落定後的呼叫一律無效 | 晚到的 callback 不會污染已匯出的資料 |
| `metrics`／`propagation` 能力在 root、子 span、extracted parent 上是同一個物件 | 下游只要拿到 span 就能記 metric，不必另外設定 |
| 輸入信任型別；adapter 不必驗證，也不必吞掉後端錯誤 | 熱路徑零成本；正確性靠 typed schema |

所以 host 持有 adapter（`TelemetryContext`），往下傳的只有 `TelemetrySpan`。pi-ai 的 request options 只有 `telemetry?: TelemetrySpan`（`packages/ai/src/types.ts`），metric adapter 從 `span.metrics` 取得。跨 process 時只傳 `TelemetryCarrier`（不透明的 JSON string map），並強調「trace metadata 只用於診斷，不能當授權依據」，也不能存進 session 或 snapshot 當作應用狀態。

### 10.3 參考實作、儲存與 conformance

- `NOOP_TELEMETRY_CONTEXT`：一個共用、frozen 的惰性 span，不讀也不保存任何輸入。所有 API 的預設參數都是它，「沒設定遙測」因此不需要任何 `if`。
- `InMemoryTelemetryContext`（`memory.ts`）：參考 adapter。span ID 是遞增的數字，snapshot 不含時間戳、與原物件分離，所以測試可以直接 `deepEqual`。它自帶 carrier codec（recorder UUID 加 counter），可以跨 process 往返；也實作 `TelemetryStore`（`findTraces`、`getTrace`、`findMetrics`）。儲存沒有上限，只適合測試與本機診斷。
- `@earendil-works/pi-telemetry/render` 的 `renderTrace()` 把 stored span 印成純文字樹；放在獨立 subpath，不進入 root 的依賴圖。
- `@earendil-works/pi-telemetry/testing` 的 `createTelemetryAdapterConformance(fixtureFactory)` 產生與 test runner 無關的 `{group, name, run}` 案例：capabilities、callback lifecycle、status、attributes／events、settlement 後無效、巢狀與並行的 parentage、links。fixture 若提供 `propagation` 與 `getMetrics()`，還會加測 JSON 往返、多跳傳遞與量測順序。第三方要寫 OTel 或 Sentry adapter，跑這組案例就能確認語意與參考實作一致。`TelemetryStore` 另有測試內部的 `telemetry/test/store-conformance.ts`（不對外匯出），in-memory store 與 chord 的 SQLite／Durable Object SQLite store 都 import 同一份來驗證（`packages/chord/test/telemetry-sqlite-store.test.ts`）。

### 10.4 Typed schema

低階 API 的名稱與屬性刻意開放，以保持 adapter 通用；領域 package 另外用 `defineTelemetrySchema({...} as const)` 宣告封閉的 vocabulary。schema 是可序列化的純資料，定義函式本身是 identity。`createTypedSpanStarter(ctx, [schemas])` 為每個 span 名稱各產生一個 overload，在**編譯期**拒絕未知名稱、缺少的 required 屬性、封閉集合以外的值與未宣告的 event；callback 會拿到綁好父 span 的 child starter。

- `startAttributes` 與 `endAttributes` 的差別只在「何時知道」：前者建立 span 時就要給（逐項宣告 required），後者在執行中以 `setAttributes` 補上，一律 optional，因為提早失敗或取消時可能拿不到。
- Metric 定義的屬性不能宣告 `cardinality: 'high'`。cardinality 政策由 instrumentation 負責，不交給後端的啟發式判斷。
- 屬性型別只限純量與純量陣列，並可標記 `sensitive`。prompt、completion、工具參數與檔案內容預設都不記。

### 10.5 各 package 的實際用法

| Package | 用法 |
|---|---|
| `pi-ai` | `AI_TELEMETRY_SCHEMA`（`packages/ai/src/telemetry.ts`）：span `pi.ai.request`／`pi.ai.poll`，event `pi.ai.first_chunk` 與 `pi.ai.block`（只記區塊種類、index 與字元數，**不記內容**）；metric 有 request 與首 chunk 的 duration histogram，以及 `pi.ai.tokens`、`pi.ai.cost` counter。`observeModelRequest()` 用一個 promise 讓 span 保持開啟，直到串流的 `onResult` 才落定，把 callback 式的 span 接上串流。錯誤訊息截斷到 500 字元，`aborted` 仍記 `ok`；instruments 以 `WeakMap` 依 adapter 快取 |
| `chord` | `Context` 必定帶 `telemetry: TelemetrySpan`（預設 no-op），以 `withTelemetry`、`traceIn` 衍生；`chord/telemetry-sqlite` 提供有緩衝的持久化 adapter 與 `TelemetryStore` 查詢；內部以 `context.telemetry.metrics?.counter("chord.data.validations")` 等計數 |
| `pi-durable` | `DURABLE_TELEMETRY_SCHEMA`：`pi.durable.submit`、`pi.durable.phase`（event `checkpoint`、`replay`）及 phase duration、active tasks 等 metric |
| `pi-agent-core` | **目前不使用**。agent CHANGELOG 記載 harness 與「telemetry schemas」已移到 pi-durable；telemetry README 仍提到 `AGENT_TELEMETRY_SCHEMAS`，但原始碼裡找不到，屬於過時的文件 |
| `pi-coding-agent` | 不依賴 pi-telemetry，原始碼中也找不到把 `TelemetrySpan` 傳給 pi-ai 的地方。它的 `PI_TELEMETRY`／`enableInstallTelemetry` 是另一回事：匿名的安裝／更新回報與 provider attribution header（`core/telemetry.ts`） |

### 10.6 In-memory adapter 當作成本守衛

chord 把 metric 當成**演算法成本計數器**。`packages/chord/test/next/support.ts` 的 `counted(work)` 建立一個新的 `InMemoryTelemetryContext`，在 span 內以 `withTelemetry(span, BACKGROUND_CONTEXT)` 執行 `work`，再從 `getMetrics()` 加總 `chord.data.walks`／`validations`／`compilations`。測試直接斷言數字，例如「讀取目前版本的 JSON cell 時 `validations` 為 0；從舊版遷移只驗證 1 次」（`test/next/store/json-column.test.ts`）、「每個 contract 編譯一次，每次 get 驗證一次」（`test/next/data/params.test.ts`）。`metered()` 則利用「已落定的 span 仍可透過 adapter 記 metric」這條契約，讓整個測試共用同一個計數 context。

**為什麼這樣設計**：計時型 benchmark 在 CI 上會抖動，計數不會。同一組 production 程式碼裡的 counter 同時供應正式環境的 metrics 與測試裡的複雜度守衛，不需要另外加 test hook；no-op 時成本只有一次可選鏈呼叫。pi-ai 的 `test/telemetry.test.ts` 用同樣方式斷言 `pi.ai.cost`、`pi.ai.tokens` 的量測值。

---

## 11. packages/evals：行為評測

`packages/evals/README.md` 定位為「Pi coding agent 的行為評測」，建立在 `vitest-evals` 上，**會呼叫真實模型**（需要 `PI_PROVIDER`、`PI_MODEL`）。

| 類型 | 檔名 | 做法 |
|---|---|---|
| Host eval | `evals/smoke.eval.ts`、`documentation-audit.eval.ts` | 一般的 vitest-evals suite；smoke 斷言答案與 `usage.totalTokens > 0` |
| Documentation-lift eval | `*.docs.eval.ts` | 每個 case 都在 `without_docs` 與 `with_docs` 兩個容器裡各跑一次，以兩者的差距衡量「文件對 agent 的幫助」 |

Documentation-lift 的實驗設計很嚴謹：

1. 先把目前 workspace 的 package 打包成 tarball，再建出兩個 image。`without_docs` 移除 README、CHANGELOG、`docs/`、`examples/`，以及 system prompt 中的文件導引段落；internal 依賴的文件與原始碼兩邊都移除，免得成為另一條資訊來源。
2. 兩個 image 必須探索出相同的 case 集合；`(case, variant, model, runNumber)` 在執行前全部規劃好（`plan.ts`），每個 arm 用全新的容器、home 與 session 目錄，並以降權的 UID 執行，讓 eval 定義與 judge 無法被 agent 讀到。
3. 預設只開放 `read`／`write`／`edit`／`grep`／`find`／`ls`，不給 shell 與 web。重複執行時依 runNumber 交替順序，降低順序偏差。
4. 報告（`report.ts`）只在兩個 arm 都恰好產出一個分數時，才把這一對算進 pass-rate lift；有任何一對被擋下，就不公布總體數字，行程以非零碼結束。缺少的用量資料記為「不可得」，不當成 0。報告也會標出飽和、負差距與不穩定。
5. `judgeThreshold: null`：低分是資料，不是基礎設施失敗；vitest assertion 只用來檢查 suite 本身的不變量。

`evals/tui.docs.eval.ts` 結合了本文前兩部分：要求 agent 依文件寫一個 extension，把 footer 的 context 用量換成進度條，接著用 `RecordingTerminal` 掛上真的 `InteractiveMode`，從渲染輸出中擷取 footer，以 Levenshtein 相似度評分。這裡 evals 說的「telemetry」是 session 的 usage（tokens、cost、tool calls），不是 pi-telemetry。

---

## 對照本框架

- **UI 的位置**：Pi 把 TUI 做成一級 package，extension 透過 `ctx.ui` 貢獻元件；本框架第 10 章明列「UI、slash 指令、快捷鍵屬於應用層」，Kernel 只送出事件，examples 用 `golang.org/x/term` 自行處理 raw mode 與行編輯。Pi 的 `ExtensionUIContext` 依 mode 各自實作（RPC 的 `custom()` 直接回傳 undefined），本框架則用 Observer 加 `extension/live` 把事件推到任何前端，並以可恢復的 `Suspend`／`Resume` 取代「在 hook 裡同步等 `ctx.ui.confirm`」。這是決策紀錄裡已經寫明、從 Pi 改過來的部分。
- **事件到畫面的合併**：Pi 讓 TUI 在 render 端合併（`requestRender` 合併請求加 16ms 節流，輸入改走 immediate）；本框架的 `live.Bridge` 在傳輸端合併（delta 40ms／2 KiB 視窗，`EventToolUpdate` 只留最新的快照）。目的都是讓高頻串流不壓垮消費端；Pi 的「輸入優先於節流」若之後要做 Go 端 TUI，值得照搬。
- **遙測契約**：Pi 自訂 vendor-neutral 的 `TelemetryContext`，明確傳遞 span，不用 `AsyncLocalStorage`；本框架的 `ai/otelmodel` 與 `extension/otelsession` 直接依賴 OTel API，經 `context.Context` 傳遞（Go 的 ctx 本來就是明確參數，所以「不依賴 ambient context」這一點兩邊等價）。本框架用 GenAI semconv 命名，Pi 用自有的 `pi.ai.*` vocabulary，交給 adapter 轉換。
- **內容與 cardinality 政策**：兩邊都預設不記 prompt、completion 與工具 I/O。Pi 把政策寫進 schema（`sensitive`、`cardinality`，metric 禁止 high），並在編譯期檢查；本框架靠 `RecordContent` 開關與 `MaxContentBytes` 截斷，屬性 key 是 package 內的常數，沒有 schema 檢查。
- **仍值得借鑑 1：adapter conformance**。本框架的 otelsession 測試手寫一個 fake `TracerProvider`。若之後支援非 OTel 後端或自訂 Recorder，可以仿照 `createTelemetryAdapterConformance` 提供一組 runner 無關的語意測試（callback 單次進入、落定後無效、status 以最後一次為準）。
- **仍值得借鑑 2：以計數當成本守衛**。chord 以 in-memory metrics 斷言「驗證幾次、編譯幾次」，Pi TUI 以 `fullRedraws` 斷言不觸發全部重繪。本框架的 analyzer 已記錄 token 與 cache 命中，但測試多半檢查行為；Kernel 的關鍵成本（例如 fold(Path) 次數、Store Append 次數、Loadout 重算次數）可以用同樣方式加上計數斷言，比 benchmark 穩定。
- **仍值得借鑑 3：documentation-lift eval**。本框架的測試規則禁止呼叫真實 API（`aitest` 與 `sessiontest`），這是單元測試層的正確選擇；Pi 另外有一層離線、需要明確啟動的行為評測，並以成對、隔離的實驗衡量文件或 prompt 的效果。若要評估 skill 或 rules 文案的成效，可以參考它「blocked pair 不公布總體數字」與「缺值不當成 0」的統計紀律。
- **與 DeepSeek Harness 的對比**：dsh 把 telemetry 當成 capability event（`telemetry/*`），在組合階段由 telemetry switch 開關（[deepseek-harness-composition.md](deepseek-harness-composition.md)）；Pi 則是函式參數上的 span，加上 package 自帶的 schema。本框架比較接近 Pi，屬於 middleware 或 Extension 的可選安裝，不寫入 Path。
