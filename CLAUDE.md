# sie — terminal text editor in Go

`sie` is a modeless terminal text editor (micro/nano-like). Hard requirements:

- **Multiplatform**: Linux, Windows, macOS (amd64 + arm64).
- **Single static binary**, **no C**: every build uses `CGO_ENABLED=0`; every dependency must be pure Go.
- **Hexagonal architecture** (ports & adapters): the core never knows about the terminal, the OS or the filesystem.

This file is the source of truth for humans and agents. If code and this file disagree, fix one of them in the same change.

## Scope

**v0 goals**: single buffer, open/edit/save, undo/redo, selection (keyboard + mouse), multiple cursors (Alt+click), rectangular selection (Alt+drag, column mode), clipboard, find/replace, go to line, menu bar, command prompt, status line, horizontal scroll, LF/CRLF preserved, UTF-8 with grapheme-correct cursor movement.

**Non-goals for v0** (future work, don't build them yet): tabs/splits/multiple buffers, syntax highlighting, LSP, plugins, modal (vim) editing, F-key fallbacks for Ctrl+Alt bindings.

## Architecture

```
cmd/sie/                        composition root (cobra CLI: `sie [file]`, `sie version`, `sie config`, `sie mcp`): loads settings, wires adapters to ports. Only place that knows concrete adapters.
internal/buildinfo/             version, commit, commit/build time, Go version (ldflags first, then embedded VCS info)
internal/core/domain/           pure logic, stdlib only (+ github.com/rivo/uniseg)
  buffer/   piece table over a Source (memory or file), sparse line index, UTF-8/grapheme-aware positions, line-ending detection (LF/CRLF preserved)
  history/  undo/redo as reversible piece-table edits, grouped per command / typing burst
  editor/   Document, Cursor, Selection, Viewport math, search
internal/core/app/              application layer (tcell-free, os-free)
  commands/ generic command registry (Command[E], Arg[E]), inline "name args" parsing
  ui/       prompt Input (grapheme-aware line editing), fuzzy Score
  editor.go Editor (implements EditorService): Dispatch + echo + history, editor-focus keys
  builtin.go the unique list of built-in commands
  menu.go / prompt.go / view.go  menus, prompt modes + completions, layout, hit-testing, ViewModel
internal/core/ports/            interfaces only
  driving:  EditorService (HandleKey, HandleMouse, HandlePaste, Resize, Dispatch, View, Done, Poll)
  driven:   FileStore (Open, WriteFrom, Exists, List; Open returns a File: ReaderAt + Len + Close), RecentFiles, Validator, Clipboard, Keymap, Highlighter (async: Highlight job → Result)   (settings are read once by cmd/sie and passed as plain app.Config values, so no config port)
  driving (control API): Remote (state, text, structured edits, find, validate, run, attach/detach; implemented by app.Editor, used by adapters/ipc)
  values:   KeyEvent, MouseEvent, ViewModel{Runs, Tints, Cursor, Animate}, Style, Token/TokenClass, HighlightJob/Result
internal/adapters/
  tui/        Terminal (owns the tcell screen; New, SetClipboard, Run), event loop, key/mouse/paste normalization, painter + Theme
  keymap/     default modeless keymap (later: loaded from config)
  recent/     recent files in ~/.sie/recent.json (re-read and merged on every Add, atomic writes, 30 entries)
  validate/   Validator: JSON (encoding/json), YAML (goccy/go-yaml), TOML (go-toml/v2), XML (encoding/xml)
  syntax/     chroma highlighter: background worker (newest job wins), chroma token types → core TokenClass
  fs/         os-based FileStore (atomic streaming save: temp file + rename, preserves permissions; Open gives a chunk-cached, change-detecting file view)
  clipboard/  OSC52 (via Terminal.SetClipboard) + native: Win32 API on Windows, pbcopy / wl-copy / xclip / xsel elsewhere (optional)
  ipc/        control API: unix socket per instance (~/.sie/sock/<pid>.sock), newline-delimited JSON-RPC 2.0, plus the `sie mcp` bridge (MCP over stdio → sockets). Imports only ports.
  config/     viper: /etc/sie/config.yaml merged with ~/.sie/config.yaml (user wins per key), SIE_* env vars, --config overrides
```

### Dependency rules (non-negotiable)

- `domain` imports only stdlib and `rivo/uniseg`. Never `app`, `ports`, `adapters`, `os`, `tcell`.
- `app` imports `domain` and `ports` only.
- `ports` contains interfaces and the plain value types they need (`KeyEvent`, `MouseEvent`, `ViewModel`, …). No logic.
- `adapters` import `ports` (and `domain`/`app` value types). **Adapters never import each other.**
- Only `cmd/sie` imports concrete adapters.
- Enforced by `internal/archtest` (part of `go test ./...`, no external tools) and by `depguard` in `.golangci.yml`. When the rules change, update both and this section.

### Where does this code go?

| You are writing… | Put it in |
|---|---|
| Text storage, positions, line endings, undo | `internal/core/domain/{buffer,history}` |
| Cursor/selection movement, viewport/scroll math, search | `internal/core/domain/editor` |
| A new user-facing action | a `Command` in `internal/core/app/commands` (+ keymap/menu entries if needed) |
| Menu/prompt/focus behavior, fuzzy matching, what is shown | `internal/core/app/ui` |
| Anything that touches tcell, colors, terminal quirks | `internal/adapters/tui` |
| Key → command bindings | `internal/adapters/keymap` |
| Disk, clipboard, config paths, OS-specific code | the matching adapter in `internal/adapters/` |
| Wiring | `cmd/sie/main.go` |

## TUI model

```
┌ File  Edit  Selection  Search  View  Help ──────────────┐  menu bar             (1 row)
│  12 │ func main() {                                     │
│  13 │     fmt.Println("hi")█                            │  editor               (all remaining rows)
│  14 │ }                                                 │
│ > Save file                                    Ctrl+S   │  command/prompt line  (1 row, gray bar)
│ sie v0.2.1 - main.go [modified] Ln 13, Col 23 UTF-8 LF  │  status line          (1 row)
└─────────────────────────────────────────────────────────┘
```

### Command registry: one unique list

- Every user-facing action is a `Command{ID, Title, Aliases, Category, Args, Run}` registered **exactly once** in `internal/core/app/commands`. IDs are namespaced: `file.save`, `selection.trimSpaces`, `edit.undo`.
- Keymap (key → ID), menu layout (menu → ordered IDs and separators) and the prompt all refer **to IDs only**. Menu items get their title and shortcut hint from the registry and keymap. Nothing is duplicated.
- Every invocation goes through one `Dispatch(id, args)`, whatever its source: shortcut, menu or prompt.
- Dispatch **echoes** the canonical line into the prompt area (`> Save file   Ctrl+S`) and appends it to prompt history (↑ recalls). This teaches users the shortcuts.
- Adapters never contain command logic. They translate input into a `Dispatch` call or a focus-handler event.
- **Editing primitives are not commands**: arrows (Ctrl = by word, Shift = select), Home/End (Ctrl = document), PgUp/PgDn, Backspace/Del, Enter, Tab, Esc and typed text are handled directly in editor focus and are not echoed. Everything else is a registered command.
- Inline parsing (`Registry.ParseInline`): the longest matching name wins, and a whole-name match counts, so `replace all a b` is Replace all, not Replace with the arguments `all a b`.
- **On/off options** set `Command.Checked` (it reports whether the option is on); they are not separate show and hide commands.
  - Title them after the thing they enable ("Empty cells", "Invisible characters"), and keep old phrasings as aliases.
  - Every menu item and prompt completion has a 2-cell tick column: `✓ ` (U+2713, width Neutral) when the option is on, otherwise blank, so labels line up.
  - The echo carries the same column: `> ✓ Empty cells — shown`, `>   Empty cells — hidden`.
- Echo format: `> Title args — result note`, with the shortcut right-aligned. Errors show as `Title args: error`. `Silent` commands (`ui.prompt`, `ui.menu`) are neither echoed nor listed in the prompt.
- **Every command has a shortcut** (`TestEveryCommandHasAShortcut` in `cmd/sie`): a single key for the common ones, otherwise a **Ctrl+P chord** (see below). Some commands have no menu entry, e.g. `edit.deleteToLineEnd` ("Delete to end of line", aliases "delete till end of line" and "kill line"). To reach a command by another phrase, add an alias; never register a second command for the same action.
- Menus are app data (`app.Menu{Title, Items []commandID}`, `"-"` is a separator). `app.New` rejects menus that reference unknown IDs. Commands that take arguments show `…` in menus.
- Unbound rune keys are typed only with no modifiers, Shift only, or Ctrl+Alt together (AltGr on Windows). Plain Alt+letter is ignored.

### Syntax highlighting

- **Engine:** chroma (`internal/adapters/syntax`, the only package allowed to import it, enforced by archtest). It supports every chroma language. Go, JSON and YAML are tested.
- **Detection:** by file name (`Highlighter.Detect`), redone on open and Save as. `go.mod`, `go.sum` and `go.work` stay plain, because chroma would call them AMPL. "Set language…" (`view.setLanguage`, aliases `language`, `syntax`, `filetype`) overrides detection; `plain` turns coloring off for this document, and the override survives Save as. The status line shows the language (`Go`, `Plain`, or `Go (too large)`).
- **Asynchronous:** after every input event the app calls `syncHighlight`. If the document version changed, it sends a `HighlightJob` with a copy of the text. The worker tokenizes only the newest pending job, stores the result and calls `Terminal.Wake`. The loop then draws, and every draw calls `EditorService.Poll` first, which collects the result.
  - Job IDs are `epoch<<40 | document version`. The epoch changes when the document or language changes, so late results for an older document are discarded.
- **Between results:** the kept tokens are mapped through `Document.ChangesSince` (a change log covering edits, undo and redo). Tokens before an edit stay, tokens after it shift, and tokens touched by it are dropped and drawn plain until the next result. Typing latency doesn't depend on file size; colors settle about one scan later (about 50 ms for 130 KB of Go).
- **Limits and toggle:** documents over `syntax_max_size` (default `2MB`) are never sent to the highlighter. "Syntax highlighting" (`view.toggleSyntax`, ✓ option, config `syntax_highlighting`, default on) turns it off.
- **Classes and precedence:** keyword, string, number, comment, constant, key, type, builtin and meta, mapped in `syntax.classify`. Precedence: whitespace markers > selection > live-search match > control/invalid glyphs > syntax class.

### File dialog (Open, Save as)

- Arguments with `Kind: commands.ArgPath` make the prompt a file browser (`app/files.go`). Any future command that takes a path gets it for free.
- The input is a path. The text after the last separator filters the listed directory by prefix, ignoring case. `/` is accepted on every OS, and dotfiles are always listed. The popup shows up to 12 rows: `../` first (except at the root), then directories, then files. An exact name match is listed first, and a listing error shows as an unselectable line.
- **Keys:**
  - Tab completes the longest common prefix, or the single match (a directory gets a trailing separator).
  - ↑/↓ or a click highlights an entry. Nothing is highlighted at first.
  - Enter acts on the highlighted entry: a directory is entered, a file is chosen. With no highlight, Enter takes the typed text (entering it if it's a directory), so a partial name creates a new file rather than opening the first match.
  - Backspace right after a separator goes up one directory.
  - A single click acts.
- **Paths:**
  - Browsing starts in the current file's directory.
  - Paths are shown relative to `Config.WorkDir` when inside it, else as `~/…` (`Config.HomeDir`), else absolute.
  - `~` is expanded in `cmdOpen`/`cmdSaveAs`, so it also works inline: `open ~/notes.txt`.
  - The core only uses `path/filepath`. Listing goes through `FileStore.List`, and `cmd/sie` supplies the working and home directories (`os.Getwd`, `os.UserHomeDir`).

### Live search

- The Find prompt (`search.find`, Ctrl+F) searches as you type (`app/livefind.go`). `askArgs` calls `startLive`, which saves the selection and scroll; `promptChanged` calls `liveSearch`, which restores them and selects the first match from there (wrapping, `smartCase`, like Find), then `follow()`s it.
- No match: the cursor stays where it started and the prompt line shows `not found`.
- Other matches on the visible lines (up to 500) are drawn with `StyleMatch` (underline + bold, so syntax colors stay), below selection in precedence.
- Any close (Esc, Enter, click, prompt toggle) goes through `promptState.onClose` = `endLive`, which restores the cursor and scroll. Enter then runs the normal Find from there, so it lands on the same match.
- Replace… does not search live.

### Open recent

- `file.openRecent` ("Open recent…", **Ctrl+E**, aliases `recent` and `recent files`) uses `commands.ArgRecent`. The prompt lists the recent files most recent first: the current file and files that no longer exist are hidden. Typing fuzzy-filters by the displayed path (`ui.Score`), and the best match is highlighted, so Enter opens it. Tab copies the highlighted path, and a click opens it.
- Inline (`recent todo`) opens the best fuzzy match.
- Every successful open of an existing file and every save records the file (`recordRecent`, absolute path). Failures to record are ignored, because the list must never get in the way of editing.

### Validate and Close file

- **Validate** (`edit.validate`, **Ctrl+T**, Edit menu, aliases `check` and `lint`):
  - It checks the document as its language: the detected one, or the one chosen with "Set language…". The `ports.Validator` reports the first problem with a 1-based line and a character column (`Col 0` means line only, `Line 0` means position unknown).
  - When valid, the echo shows `> Validate — ✓ valid YAML`.
  - On a problem, the cursor jumps there and the prompt line shows the error `Validate: line 3, col 7: <message>`.
  - Unsupported languages show the list of supported ones.
  - Positions are verified per parser: encoding/json byte offsets and XML/TOML byte columns are converted to characters, and goccy gives line:col directly. go-toml reports duplicate keys without a position, so the adapter points at the key's second assignment.
- **Validate on save** (`validate_on_save`, default on; ✓ option `view.toggleValidateOnSave` in the View menu):
  - Every Save and Save as goes through `saveValidated`. It validates as the language the file will have after saving: a hand-picked language wins, else the one detected from the target path.
  - A valid or unsupported file is written directly, and so is a file the validator can't check.
  - An invalid file is not written. A `choose` prompt asks `Fails validation (<problem>)  [v]alidate  [s]ave anyway  Esc`:
    - `v` shows the problem exactly like Ctrl+T, with the cursor moved onto it.
    - `s` writes the file.
    - Esc or any other key cancels.
  - It asks on every save; there's no exemption after "save anyway".
- **Choice prompt:** `Editor.choose(question, choice{key, label, run}...)` is the generic one-key question (modeChoice). The question is truncated so the answers stay visible.
- **Close file** (`file.close`, **Ctrl+W**) leaves an empty untitled buffer and asks first if there are unsaved changes.
- archtest: goccy/go-yaml and go-toml may only be imported by `adapters/validate`.

### Prompt line and status line

- The prompt line is always a gray bar (`StylePromptBar`, palette bright black with white text), whether idle, showing a message or focused.
- When there is no message it shows the idle text `write a command…`, with the prompt shortcut right-aligned (`StylePromptIdle`).
- An echo, info or error stays until the next key, click or paste in editor focus (`clearMessage` in `HandleKey`/`HandleMouse`/`HandlePaste`), then the line goes back to idle. Redraws and resizes don't clear it, and there are no timers for messages (the click ripple and the indent guide are the only animations, see below).
- The status line starts with `sie <version> - `, where the version is `buildinfo.Info.Display()`: the release tag (`v0.2.1`) for tagged builds, otherwise `dev-<commit7>[+dirty]`. The left part is truncated with `…` so it never overlaps the right part.

### Prompt

- **Fuzzy matching** (`ui.Score`) over titles and aliases. With empty input the list shows the 5 most recent invocations (with their args), then all commands by title. A completion popup is drawn just above the prompt line, over the editor, and shows the top matches with their shortcuts. Enter runs the highlighted match.
- **Arguments**: typed inline (`goto 42`, `find foo`), or asked step by step (`Line:`) when missing. Invoking from a shortcut or menu without arguments leads to the same step-by-step prompts.
- The prompt also handles confirmations (unsaved changes on quit, overwrite on save).

### Focus state machine (app layer, unit-testable)

`Editor ⇄ Menu(open menu, highlighted item) ⇄ Prompt(input, completions, highlighted, arg step)`. Esc always returns to Editor.

### Runtime loop (tui adapter)

1. `tcell.PollEvent` runs in its own goroutine and feeds a channel. **A single main goroutine owns all state**, so there are no locks in the core. That goroutine also selects on timers and async results.
2. Each tcell event is normalized to `ports.KeyEvent` / `ports.MouseEvent` and passed to `EditorService`. tcell types never cross into the core.
3. Pending events are drained before each render. A bracketed paste becomes a single `Insert`, which is one undo step.
4. The app builds the **ViewModel**: a list of positioned text `Run`s with a semantic `Style`, plus the cursor. Every layout decision is made in the app (`view.go`): gutter, horizontal clipping of wide glyphs, the selection, the dropdown, completions and right-aligned hints. The painter clears the screen, draws the runs grapheme by grapheme (uniseg widths), places the cursor and calls `Show()`; tcell diffs the frame. App tests render the ViewModel to a text grid, with no terminal needed.
   - **Mouse hit-testing is in the app as well** (`HandleMouse` gets raw cells). It uses the same geometry helpers as the view, so drawn and clickable areas can't drift apart.
5. Viewport, scroll and column↔screen-x math live in the core. The adapter only reports `Resize(w, h)`.
6. `defer screen.Fini()` plus `recover()` always restore the terminal, even on panic.

### Double and triple click

- `ports.MouseEvent.Clicks` is 1, 2 or 3 on a left press (0 otherwise). The tui `mouseTracker` counts presses on the same cell within 400 ms (using tcell's event time), and a fourth press starts over, so the core has no clock.
- In the text area a plain double click selects the run of same-class characters (`Document.WordRange`, the classes of word movement), and a triple click selects the line with its line break (`Document.LineRange`). Dragging afterwards extends by whole words or lines (`Editor.dragUnit`). Shift, Alt and column mode keep their own behavior.

### Click ripple

- `view.toggleClickRipple` ("Click ripple", ✓ option in the View menu, aliases `ripple`, `click effect`, `click highlight`, config `click_ripple`, default off). A left press in the text area (also Alt+click and column mode, never drags, menus or the prompt) starts a wave: three concentric elliptical rings (a column counts half a row, since cells are twice as tall as wide) spread to about 4 rows over 500 ms and fade. At most 3 waves live at once, and a wave finishes whatever happens to the text.
- **Core:** `Config.Now` is the clock (nil means `time.Now`), and tests inject a fake one. `ripple.go` turns age and distance into a level 1-3 per cell (`rippleLevel`), clipped to the text rows. `View` adds them as `ViewModel.Tints` and sets `ViewModel.Animate` while any wave is alive. `Poll` drops finished waves.
- **Adapter:** the painter draws the runs, then `tint` re-puts each tinted cell with a background from `rippleRamp` (RGB, so tcell picks the nearest color on small palettes), keeping its text, foreground and attributes. The loop selects on events and a frame timer (33 ms) that exists only while `Animate` is true, so an idle editor wakes for nothing.

### Wrap lines

- `view.toggleWrap` ("Wrap lines", ✓ option in the View menu, **Ctrl+P Z**, aliases `wrap`, `word wrap`, `soft wrap`, `line wrap`, config `wrap`, default off). Long lines continue on the next screen row instead of scrolling sideways; the status line shows `WRAP`.
- **Domain:** `editor.Segments(glyphs, cols)` (`domain/editor/wrap.go`) splits a laid-out line into rows: after the last space or tab that fits, else before the glyph that overflows; wide glyphs are never split. A line that fills its last row exactly gets an empty extra row for the end-of-line cursor. `Document.WrapPos`, `OffsetAtRow`, `WrapRows` and `MoveRows` convert between offsets and (line, row, cell). `Viewport.Top` stays a line and `Viewport.Skip` is the wrapped row of it shown first (`FollowWrap`, `ScrollRows`); `Left` is 0.
- **App:** `drawText` walks screen rows (line number only on a line's first row; continuation rows show `↳` in the gutter); Up/Down, Alt+Up/Down and PgUp/PgDn move by screen row (`MoveRows`, preferred cell kept), Home/End stay logical. Clicks map through `rowAt` + `OffsetAtRow`. The wheel scrolls rows.
- **Not while wrapping:** the indent guide is hidden, and Alt+drag rectangles are ignored (Alt+click still adds a cursor). Turning on Column selection turns wrap off, and wrap refuses to turn on during column mode.

### Split view

- `view.toggleSplit` ("Split view", ✓ option in the View menu, **Ctrl+P X**, aliases `split`, `horizontal split`, `two panes`, config `split`, default off) shows two stacked panes onto the **same document**: one cursor and selection, in the focused pane. `view.focusOtherPane` ("Switch pane", **Ctrl+P 2**) moves the cursor's pane to the other half; a click or the wheel also works on the pane under the pointer.
- **Model:** a pane is only a `editor.Viewport`. `Editor.view` is always the *focused* pane's viewport, `Editor.other` the other one, `focusBottom` tells which half is focused, and `swapPanes` exchanges them. `regions` describes the focused pane in `textTop/textRows/rulerY` (so the ripple, guide, live search and hit-testing code is unchanged) and the other in `regions.other`, with `dividerY` between. Sizes are fixed: the upper pane gets `rows/2`, the lower the rest. Each pane has its own ruler and scroll position.
- **Drawing:** `drawOtherPane` swaps the viewports for a moment and reuses `drawRuler`/`drawText`; the divider is `StyleDivider`. The terminal cursor is only drawn in the focused pane. `layout` clamps the other pane's `Top` after edits.
- **Small screens:** below `minSplitRows` (9 text rows) the split is not drawn; the setting is kept. Wrap is global; both panes reset their `Left`/`Skip` when it changes.
- **Not done:** movable dividers, more than two panes, own cursors per pane, mapping the other pane's `Top` through edits (it is clamped only).

### Column ruler

- `view.toggleColumnRuler` ("Column ruler", ✓ option in the View menu, **Ctrl+P O**, aliases `ruler`, `columns`, `column numbers`, config `column_ruler`, default on). The first text row shows the column numbers (`drawRuler`): dots, and the number of every tenth column starting at that column. Columns are 1-based screen cells and follow `view.Left`, so the numbers move when the text scrolls sideways. `StyleRuler`.
- The ruler is part of the layout: `regions.rulerY` is 1 and `textTop` 2 while it shows, so hit-testing, ripple, guide and completions all follow. It is hidden while wrapping (`Left` is always 0) and when there are fewer than `minRulerRows` (4) text rows.
- While wrapping, the continuation rows of a line show a faint `↳` (`wrapMark`, `StyleWrapMark`) in the last gutter cell, and no line number.

### Indent guide

- `view.toggleIndentGuide` ("Indent guide", ✓ option in the View menu, aliases `alignment guide`, `indent flash`, config `indent_guide`, default off). When an edit moves the cursor line's *top* (the screen column of its first glyph that is not a space or tab, `editor.IndentCol`), a vertical guide is shown at that column over all text rows for 300 ms, to see how the line aligns with the others (Python, YAML).
- **Trigger** (`trackIndent`, run after every input event next to `syncHighlight`): the document version changed, the cursor line has a top before and after, and the column differs. Moving the cursor and editing blank lines never fire it, and Enter's auto-indent fires only if the indent really changed. Undo and redo count.
- **Drawing** (`drawGuide`, after the text and the ripple): a line whose top is at the guide column shows that glyph in reverse (`StyleGuideMatch`), other text at that column is only tinted (Tint level 4, gray background), and every other cell (short or blank lines, leading whitespace, rows past the end) shows `|` in `StyleGuide`. The guide uses `Animate` like the ripple and disappears in `Poll`.

### Multiple cursors

- **Alt+click** in the text area adds a cursor (`Document.AddCursor`); the new one becomes the primary cursor (terminal cursor, viewport follows), the old primary is kept as a secondary one. Alt+click on an existing cursor removes it.
- `Document` holds the primary `sel` plus `extra []Selection` (sorted, never overlapping; `mergeCursors` drops collisions, the primary wins). `SetSelection` removes the secondary cursors, so clicks, find, go to line, select all… go back to one cursor.
- `forEachCursor` runs a single-cursor operation once per cursor, from the last in the document to the first; `replace` shifts the other cursors (`mapReplace`). Multi-cursor: `Insert` (typing, Tab, paste), `InsertEach`, `InsertNewline`, `Backspace`, `DeleteForward`, `DeleteSelection`, `Move`, `MovePage`. Other operations act on the primary selection only.
- Undo: the history state is every cursor (`cursors`), so undo/redo restores them all. One run is one undo step (typing bursts still coalesce); `History.Amend` sets the final state after the run.
- App: Esc removes the secondary cursors first (a second Esc collapses the selection). `Dispatch` removes them before every non-silent command without `Command.MultiCursor` (set on Copy, Cut, Paste, Undo, Redo and the column-mode toggle).
- View: secondary selections are drawn as selections, each secondary cursor as one `StyleCursorSecondary` cell (also at a line end); the status line shows `(N cursors)`.
- Terminals: Alt+click needs Option-as-Meta on macOS; some Linux desktops grab Alt+click to move windows.

### Rectangular (column) selection

- A rectangle is **one `Selection` per line** on top of the multi-cursor code, so editing and undo need no new logic. `Document.SelectRect(aLine, aVCol, hLine, hVCol)` (`domain/editor/rect.go`) builds it from two corners given as line and screen column (`Layout`/`OffsetAtCol` rules: a glyph is inside when its first column is in `[left, right)`; a line shorter than the left edge gets an empty cursor at its end). The head line's selection is the primary one, and its cursor is on the dragged side. The block is read from the buffer once, because asking for each line's offset is quadratic.
- `rectState` keeps the corners in **virtual** columns (they may lie past a short line's end) together with the selections it produced. `ExtendRect(dLine, dVCol)` moves the head corner and reselects. The rectangle is *active* only while the document's selections are exactly the ones it produced (`activeRect`), so any other selection change or edit ends it with no explicit clearing.
- **Gestures** (app, `rect.go`): **Alt+drag** (the press is only recorded in `Editor.rectDrag`; a release without movement is the old Alt+click toggle), and **Column selection** (`selection.toggleColumnMode`, ✓ option, **Ctrl+U**, session only, status line shows `COLUMN`): a plain drag draws a rectangle and Shift+←/→/↑/↓ call `ExtendRect`. Alt+Shift+arrows stay word/jump selection.
- **Clipboard:** with several cursors, Copy/Cut put `SelectedTexts()` (document order, empty selections kept as empty lines) joined with `\n` on the clipboard, and say "nothing selected" if all are empty. Paste with N cursors splits the text into lines (a trailing line break first counts as an empty last line, then as a terminator); if there are N lines, `InsertEach` puts line *i* on the *i*-th cursor in document order (`forEachCursor` exposes the rank), else the whole text goes to every cursor. Copy, Cut and the toggle are `MultiCursor` commands.
- **Cost:** `forEachCursor` snaps the other cursors once at the end of a run (not after every edit). Selecting any height is instant; typing into a 5,000-line rectangle takes about 0.5 s (piece table, O(pieces) per edit), 20,000 lines about 8 s.

### MCP server (control API)

Lets an agent (Claude Code) work on the live buffer, unsaved changes included. It complements the agent's file tools, it does not replace them.

- **Instance side** (`adapters/ipc`, started by `cmd/sie/control.go` when `mcp` is true, default; env `SIE_MCP`): `ipc.Listen` creates `~/.sie/sock` (0700, must be ours, refuses a looser mode), sweeps sockets nobody listens on, and opens `<pid>.sock` with 0600 (umask set around `net.Listen`). SIGTERM/SIGHUP remove the socket, then the signal is re-sent. **Unix only:** everything socket-related is excluded from Windows builds with `//go:build !windows` (`adapters/ipc` except `doc.go`, `cmd/sie/control_unix.go`, `mcp_unix.go`, `mcp_e2e_test.go`), so Windows always builds, tests and releases. There `startControl` is a no-op (`control_windows.go`) and `sie mcp` only says it is unavailable (`mcp_windows.go`); the platform-neutral core (`ports.Remote`, `app/remote.go`, the `mcp.detach` command and menu entry, the `mcp` setting) stays and just has no client. A named pipe with an ACL would replace these tags. Any new socket code must carry the tag.
- **Threading:** the listener never touches the editor. Each request becomes a job for `tui.Terminal.Submit`, which queues it and wakes the loop; `loop()` in `ipc/server.go` waits for the answer with `CallTimeout` (10 s) and then abandons the job (a CAS flag keeps an abandoned job from editing later). Jobs run in `draw()` before `Poll`. `Submit` before `Run` is queued and runs on the first frame.
- **Protocol:** JSON-RPC 2.0, one message per line, one connection per client; methods in `ipc/protocol.go`. Editor errors are `-32000` with a stable `data.code` (`ports.Code*`: `not_authorized`, `denied`, `busy`, `stale_revision`, `out_of_range`, `too_large`, `invalid_params`, `failed`). `hello` and `info` need no session; everything else does.
- **Authorization** (`app/remote.go`): `Remote.Attach` shows the choice prompt `<client> wants to control this buffer` ([y]es [n]o [a]lways) through `choose`; `a` is remembered until `mcp.detach`. The client name comes from the handshake and is stripped of control characters. One session at a time (`busy` otherwise, also while the user is in a prompt or menu). The attach question times out after 60 s (`CancelAttach`); a dismissed question is a denial (`settleAttach`, run from `afterInput`). A client that disconnects detaches. While attached the status line shows `● MCP`. `mcp.detach` ("Detach MCP", **Ctrl+P D**, Help menu) ends the session and forgets *always*.
- **Editing:** coordinates are 1-based lines and grapheme columns (`Document.OffsetAtGrapheme`/`GraphemePos`), ranges end exclusive, `(lines+1, 1)` is the end of the buffer. Edits carry the expected revision (`Document.Version()`); a mismatch is `stale_revision` and changes nothing. One call is one undo step (`BeginUndoGroup`). Edits never save. `Text` returns LF-normalized lines, at most 2000 per call, always a range for large (on-disk) files (`too_large`).
- **Invalid UTF-8:** valid text travels as is. Otherwise the result has `escaped: true`: an invalid byte is `\xNN`, a backslash is `\\`; writes take `escaped: true` for the same form (`escapeInvalid`/`unescapeText`).
- **run_command** goes through `Registry.ParseInline` and `Dispatch` (echoed and kept in history, so the user sees it). Refused: commands whose ID starts with `file.`, `ui.` or `mcp.` and `search.replace` (`remoteDenied`), commands with missing arguments, and anything that ends up opening a prompt (it is closed and reported). So the agent cannot save, open, quit or answer questions. `save` is deliberately not a tool.
- **`sie mcp`** (`ipc/mcp.go`, `mcp_tools.go`): MCP over stdio, hand-written (no SDK). It discovers instances (`ipc.Discover`, removes stale sockets), attaches to the one used last (or `pid`) and maps tools onto socket methods with the same arguments. It calls `attach` itself on the first tool call, and never re-attaches after the user detached.
- **Tests:** `ipc/server_test.go` (fake Remote: permissions, stale sockets, auth, timeouts, protocol errors), `app/remote_test.go`, `tui` Submit test, and `cmd/sie/mcp_e2e_test.go` (real editor + socket + bridge, the loop played by a goroutine, no pty).
- **Not done yet:** Windows named pipe (see above), change notifications, `sie --remote`.

### Default keymap (v0)

| Key | Command | Key | Command |
|---|---|---|---|
| Ctrl+N | New | Ctrl+F | Find |
| Ctrl+O | Open | Ctrl+R | Replace |
| Ctrl+E | Open recent | Ctrl+W | Close file |
| Ctrl+T | Validate | Ctrl+U | Column selection (toggle) |
| Ctrl+S | Save | Ctrl+G | Go to line |
| Ctrl+Q | Quit | Ctrl+D | Duplicate line |
| Ctrl+Z / Ctrl+Y | Undo / Redo | Ctrl+K | Delete line |
| Ctrl+X / C / V (also Cmd+X / C / V) | Cut / Copy / Paste | Ctrl+L | Select line |
| Ctrl+/ | Toggle comment (also Ctrl+P M) | | |
| Ctrl+A | Select all | Ctrl+R | Replace… (interactive) |
| **Ctrl+Alt+P** | Focus prompt | **Ctrl+Alt+M** | Open menus (also: mouse click) |
| Esc | Back to editor (closes menu, prompt or popup) | | |

**Navigation** (editing primitives in `app.navigate`, not commands, not echoed). **Shift** with any of them extends the selection.

| Key | Moves | Key | Moves |
|---|---|---|---|
| ←/→ | character | ↑/↓ | line |
| Ctrl+←/→, Alt+←/→, Alt+B/F | word (Alt+B/F is what macOS Terminal sends for Option+←/→) | Alt+↑/↓ | `jump_lines` lines (config, default 5) |
| Cmd+←/→, Home/End | line start (smart: indent first) / end | Cmd+↑/↓, Ctrl+Home/End | document start/end |
| PgUp/PgDn | one screen | | |

**Cmd** (`ports.ModSuper`) only arrives from terminals that speak the kitty keyboard protocol. tcell enables it automatically on xterm-like terminals (`CSI > 1 u`), and reports Super as `tcell.ModMeta`, which `tui` maps to `ModSuper`, never to Alt. Cmd+letter never types text.

**Chords** (`keymap.Chord`, `ports.Keymap.IsPrefix/Chord/Shortcut`): **Ctrl+P**, then a plain letter (holding Ctrl through the second key also works). The prefix is held in `Editor.chordPrefix`; the prompt line shows `Ctrl+P …` while waiting, Esc cancels, and an unbound second key shows `Ctrl+P X is not bound`. A mouse press or paste also cancels. A chord prefix cannot also be a single-key binding. Hints read `Ctrl+P A`.

| Chord | Command | Chord | Command |
|---|---|---|---|
| Ctrl+P A | Save as | Ctrl+P I | Invisible characters |
| Ctrl+P K | Delete to end of line | Ctrl+P E | Empty cells |
| Ctrl+P L | Trim leading spaces | Ctrl+P C | Click ripple |
| Ctrl+P T | Trim trailing spaces | Ctrl+P G | Indent guide |
| Ctrl+P P | Align to previous line | Ctrl+P S | Syntax highlighting |
| Ctrl+P N | Align to next line | Ctrl+P Y | Set language… |
| Ctrl+P F / B | Find next / previous | Ctrl+P W | Validate on save |
| Ctrl+P R | Replace all… | Ctrl+P H | About |
| Ctrl+P U / J | Move line up / down | Ctrl+P M | Toggle comment |
| Ctrl+P V / Q | Select next / previous occurrence | Ctrl+P Z | Wrap lines |
| Ctrl+P O | Column ruler | Ctrl+P D | Detach MCP |
| Ctrl+P X | Split view | Ctrl+P 2 | Switch pane |

**Indent and word delete** (editing primitives in `editorKey`, not commands, not echoed; domain code in `domain/editor/lineops.go`):
- **Tab** inserts `\t`; with a selection spanning lines (`Document.SelectsLines`, one selection only) it indents every non-blank touched line (`Indent`), one undo step.
- **Shift+Tab** (`Outdent`; tui delivers it as `KeyTab`+`ModShift`): with a multi-line selection it removes one indent level from each line. Otherwise, per cursor, it deletes the tab or spaces directly left of the cursor (spaces up to the previous tab stop), and if there are none it removes one indent level from the cursor's line (a leading `\t`, or up to tab-width spaces).
- **Alt+Backspace / Alt+Delete** delete the previous / next word (`DeleteWordBack`/`DeleteWordForward`, word classes of word movement). Plain Backspace stays a single-grapheme delete.

**Move line up/down** (`edit.moveLineUp`/`edit.moveLineDown`): swaps the lines touched by the selection with the neighbor above/below, keeping the selection on them; one undo step; the line ending between them is preserved.

**Select next/previous occurrence** (`selection.selectNext`/`selectPrevious`, `MultiCursor`): with an empty selection it selects the word under the cursor; otherwise it adds a cursor on the next (previous) case-sensitive match of the primary selection's text, wrapping, skipping text already selected. The new one becomes primary. Chord-only, because Ctrl+Alt+letter is reserved for `ui.*` commands and Ctrl+N/Ctrl+P are taken.

**Toggle comment** (`edit.toggleComment`, **Ctrl+/**, chord Ctrl+P M): adds the language's line-comment prefix plus a space to the non-blank lines touched by the selection (at their common indent), or removes it when all of them carry it; one undo step. The prefix comes from `app/comment.go` (`commentPrefix`, by highlighter language name); no language, or a language without line comments (JSON, HTML), is an error. Ctrl+/ arrives as byte 0x1F (`tcell.KeyUS`, the same as Ctrl+_ and Ctrl+7, which is Ctrl+Shift+7 on an Italian layout), which `tui.normalizeKey` maps to `Ctrl+/`; kitty-protocol terminals send `/` with Ctrl. macOS Terminal.app may send nothing usable, hence the chord.

**Align to previous/next line** (`selection.alignPrevious`/`alignNext`): the lines touched by the selection get the raw leading spaces/tabs of the nearest non-blank line above/below (error `no previous line`/`no next line` if none); blank lines are left alone. **Trim leading spaces** works like trim trailing (selection, else the whole document). Each is one undo step.

**Interactive replace** (`search.replace`, "Replace…", Ctrl+R, aliases "find and replace" and "query replace"):
- It asks for the search text and the replacement, starts at the selection or cursor, wraps once, and stops before the starting point.
- Each match is selected, and the prompt line asks `y/n/a/q`.
- The whole session is one undo step (`Document.BeginUndoGroup`/`EndUndoGroup`).
- Closing the prompt in any way (Esc, q, a click, the prompt toggle) ends the session through `promptState.onClose`.
- `search.replaceAll` ("Replace all…") is the chord Ctrl+P R.

**Convention: Ctrl+Alt+letter is reserved for editor-level functions** (prompt, menu, future ones). There are deliberately no F-key fallbacks.

### Terminal key facts (read before touching the keymap)

- tcell (v2.13) delivers Ctrl+letter in two forms: as control-byte keys `KeySOH..KeySUB` (legacy input) or as `KeyCtrlA..KeyCtrlZ` (numbered from 65; extended key reporting). `tui.normalizeKey` maps both to `ports.Ctrl(letter)`. Ctrl+M/J/I/H are folded to Enter/Enter/Tab/Backspace so every terminal behaves the same way.
- Bracketed paste arrives as `EventPaste` start, key events, `EventPaste` end. The adapter collects these into a single `HandlePaste`.

- Ctrl+Alt+X arrives as ESC + Ctrl byte, which tcell decodes as `KeyCtrlX` with `ModAlt`.
- **Ctrl+Alt+M is the same byte sequence as Alt+Enter**, so never bind Alt+Enter to anything else.
- macOS: Alt reaches the terminal only with "Use Option as Meta" enabled (Terminal.app / iTerm2). The README must say so.
- Windows: Ctrl+Alt equals AltGr and may type a character on some layouts (e.g. German AltGr+M gives `µ`).
- Linux desktops grab some Ctrl+Alt combinations (T, L, Del, F-keys, arrows). Check new Ctrl+Alt bindings against them.
- Never bind Ctrl+M (Enter), Ctrl+I (Tab) or Ctrl+[ (Esc). Avoid Ctrl+H (Backspace on some terminals), Ctrl+J (LF) and Ctrl+Shift combinations.
- Raw mode disables XON/XOFF, so Ctrl+S and Ctrl+Q are usable.
- Free Ctrl keys for future commands: **B** (it is the tmux prefix, so avoid it). Ctrl+P is the chord prefix.
- Cmd+X/C/V are bound to Cut/Copy/Paste after the Ctrl keys (so hints stay Ctrl). They only arrive from kitty-protocol terminals that don't consume Cmd+C themselves (Ghostty/cmux: `keybind = performable:super+c=copy_to_clipboard`). Over SSH copy is OSC52 only; the terminal must allow it (`clipboard-write = allow`). See the README Clipboard notes.
- Alt+B and Alt+F are taken by word moves (readline/macOS Terminal). Plain Alt+letter otherwise does nothing.

### Large files

- **Threshold:** files over `large_file_size` (config, default `32MB`, `Config.LargeFileSize`) are not read into memory. `Editor.load` calls `FileStore.Open`; a small file is read whole and closed, a large one becomes a `File` that backs the document (`Editor.file`, closed when the document is replaced). A 1 GB file opens in about 0.2 s with a few MB of heap.
- **Buffer:** the piece table's read-only original is a `buffer.Source` (`io.ReaderAt` + `Len`), either a byte slice or a file. `buffer.NewFromSource` scans it once for a **sparse line index** (the newline count before every 64 KB). `LineStart` and `LineOf` binary-search it and count within one stride, so they don't depend on file size. Each original piece caches the newline count before its start (`piece.origNL`), so a lookup reads one stride.
- **Read failures:** the buffer API has no error on most reads, so a failed read of the original returns zero bytes and sets a sticky `Buffer.Err()` (`Document.Err()`). `Editor.checkFile` runs after every input event; when `Err` is set it asks `File changed on disk (or unreadable)  [r]eload  [q]uit` and asks again on any other key. Saving fails safe, because `WriteTo` returns the error before the target is replaced.
- **File adapter:** `fs.Store.Open` returns a view with an LRU chunk cache (256 KB chunks, at most 32). Reads of 256 KB or more skip the cache. Whenever it goes to the disk it checks `os.Stat(path)` against the size, mtime and identity from open time and fails with `fs.ErrChangedOnDisk`. That also catches a file replaced by rename, which an open descriptor alone would not notice. On Windows the file is opened with `FILE_SHARE_DELETE` (`open_windows.go`), so our own rename-over-it save works.
- **Saving:** `FileStore.WriteFrom(path, io.WriterTo)` streams the document (`Document.WriteTo`: BOM, then `Buffer.WriteTo` in 1 MB chunks) into the temp file, reading the old file while it does. Afterwards `Editor.reopen` opens the new file and `Document.Rebase`s onto it (one piece again; undo and selection are kept), then closes the old view. This also lets a document that grew past the threshold by pasting give back its memory.
- **Search:** `Find`, `FindNext` and `ReplaceAll` scan in 1 MB windows that overlap by `len(query)-1` bytes, never copying the document. Replace-all applies its matches one by one, so it is slow with very many matches.
- **Undo budget:** the history keeps at most 256 MB of text (`Options.UndoBudget`) and drops the oldest steps first. A single change above the budget is applied without copying the removed text (`Buffer.Discard`), the history is cleared and the app says so (`Document.TakeUndoLost`).
- **Off above the threshold:** validation (Ctrl+T refuses; saving skips it and notes `not validated: file too large`), Copy/Cut of more than 64 MB (`maxCopySize`; an error), the find prompt pre-fill from long selections. Syntax coloring has its own limit (`syntax_max_size`).
- **Known limits:** very long lines (minified files) are still scanned whole by layout and movement. Operations that touch every line (trim trailing spaces) are linear in the file. Sorting out an edit session on a file that changed on disk is "reload or quit", not a merge.
- **Try it:** `SIE_BIG_MB=1024 go test ./cmd/sie -run TestEditBigFile -v` generates a file of that size and times open, goto, typing, paging, find, save and delete-all (default 48 MB, 4 MB with `-short`).

## Text model

- Text is stored as UTF-8 bytes in a piece table: original source (read-only: memory or file, see Large files) + add buffer + piece list (`domain/buffer`). Each piece caches its `\n` count, which drives `LineStart`/`LineOf`. The flat piece slice is O(pieces) per operation; swap in a balanced tree behind the same API if profiling demands it.
- Only `\n` terminates a line. In CRLF files the `\r` is part of the line's bytes; `Line()` strips it, and the cursor layer treats `\r\n` as one grapheme (uniseg does too).
- The BOM is not stored in the buffer: `SplitBOM` on load, and the document remembers it and re-adds it on save.
- `domain/editor.Document` owns buffer, history, the single `Selection{Anchor, Head}`, line ending, BOM and tab width.
  - **Cursor invariant:** a selection end is never inside a grapheme cluster or between `\r` and `\n`. `SetSelection` snaps backward. Edits snap forward, because an insert can fuse clusters, e.g. "x" typed before a combining mark. `FuzzDocument` checks this.
  - Inserted text has its line breaks normalized to the document's line ending. Enter auto-indents.
  - Undo keys: typing single graphemes coalesces into one step, and so do backspace runs and delete runs. Pastes, newlines, line operations and replace-all are each one step. Any `Move`/`SetSelection` seals the group.
  - `Layout(line, tabWidth)` is the single source of screen geometry: it returns glyphs with column, width and kind (text/tab/control/invalid), and the painter must use it. `Glyph.Display` draws spaces and tabs as blanks. Whitespace and empty-cell markers are view options decided in `app/view.go`:
    - **Invisible characters** (`view.toggleInvisibles`, config `show_invisibles`, default off): a space shows as a faint `␣`, and a tab shows a faint `»` in its first cell, the rest blank. Style: `StyleWhitespace`.
    - **Empty cells** (`view.toggleEmptyCells`, config `show_empty_cells`, default on): every text-area cell holding no character (past the end of the line, and rows below the last line) shows a faint `·`. Style: `StyleEmptyCell`. The gutter stays blank. A selected line break keeps its one selected cell, and the dots start after it.
    - The default theme draws both as bright black + dim. Markers must be one cell wide; prefer East Asian width Neutral, or Latin-1 for font coverage.
    - Control characters (`^X`, 2 cells), zero-width characters (`¤`) and invalid UTF-8 (U+FFFD) are always visible, whatever the toggles.
  - Movement and layout scan the whole line (O(line length)), which is fine for v0. Very long lines (minified files) are a known future optimization.
  - Case-insensitive search uses simple folding over `len(query)` bytes, so matches whose folded form has a different byte length are missed.
- Undo (`domain/history`) stores reversible `Edit{Off, Removed, Inserted}` groups with caller state (cursor and selection). The caller groups typing with a coalescing key and calls `Seal()` on cursor moves. `Modified()` is derived from the saved position in the undo stack.
- Positions in the domain are byte offsets. The cursor moves by **grapheme cluster** (uniseg). Layout uses **display width**: CJK and emoji take 2 cells, combining marks take 0, and tabs expand to the configured width.
- Line endings are detected on load (LF / CRLF) and preserved on save. Mixed files keep the majority style for new lines.
- A UTF-8 BOM is preserved if present. Invalid UTF-8 must never corrupt the file: bytes round-trip unchanged.

## Commands

```sh
go build ./...
go test ./...
go test -race ./...
go test -run='^$' -fuzz=FuzzPieceTable -fuzztime=30s ./internal/core/domain/buffer
go test -run='^$' -fuzz=FuzzDocument -fuzztime=30s ./internal/core/domain/editor
go vet ./...
golangci-lint run

# release build of one target (build info: see internal/buildinfo)
P=github.com/avero-it/sie/internal/buildinfo
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X $P.version=v0.1.0 -X $P.date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o sie ./cmd/sie

# cross-compile matrix — must all pass, cgo off
for os in linux windows darwin; do for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -o /dev/null ./cmd/sie || echo "FAIL $os/$arch"
done; done

# no cgo anywhere in the dependency graph (must print nothing)
CGO_ENABLED=0 go list -deps -f '{{if .CgoFiles}}{{.ImportPath}}{{end}}' ./...
```

## CI and releases

- **`.github/workflows/ci.yml`** runs on pushes to `main`, on pull requests, and before every release:
  - vet and tests on Linux, macOS and Windows (`-race` except on Windows);
  - gofmt;
  - `go mod tidy` and `go mod vendor` must produce no diff;
  - `go mod verify`;
  - the six-target `CGO_ENABLED=0` build;
  - the no-cgo check.
- **Runner selection** (`.github/workflows/pick-runner.yml`, rules in `scripts/pick-runner.sh`, tested by `scripts/test-pick-runner.sh` in the `checks` job): the Linux jobs of CI (`test` on Ubuntu, `checks`) and the Release job run on `fromJSON(needs.pick.outputs.linux)`. The answer is `"ubuntu-latest"` unless a local runner (labels `self-hosted, linux, sie-local`) has refreshed the repository variable `LOCAL_RUNNER_SEEN` (epoch seconds) in the last 180 s, the event is trusted (push, `workflow_dispatch`, same-repo pull request) and neither `LOCAL_RUNNER_DISABLED=true` nor `runner: hosted` (Release `workflow_dispatch` input, to redo a release on GitHub's runners) says otherwise. An unset or malformed variable means hosted, so **today everything runs hosted: no local runner is set up yet**. macOS, Windows and `apt.yml` always stay hosted. The pick is not a security boundary for fork pull requests (a PR can edit workflows); once local runners exist, also require approval for outside collaborators and keep them ephemeral.
- **`.github/workflows/release.yml`** runs on a pushed `v*` tag, or by hand (`workflow_dispatch`, with an existing tag, e.g. `gh workflow run release.yml -f tag=v0.5.1`). It runs CI, then GoReleaser **v2.18.2** with `.goreleaser.yaml`.
  - GoReleaser builds six static binaries with `-trimpath -mod=vendor`. buildinfo is set through ldflags: `version={{.Tag}}`, `commit`, `date`.
  - It produces `tar.gz` archives (`zip` on Windows) containing the binary, README and LICENSE, plus `checksums.txt`, a changelog from git, and the GitHub release.
  - The tag's sources are checked out in `src`, while the config and LICENSE come from the workflow's own ref in `cfg` (`--config $GITHUB_WORKSPACE/cfg/.goreleaser.yaml`, and an absolute `LICENSE_DIR`, since GoReleaser can't archive `../` paths). That way older tags, which have neither, still build with a clean tree.
- **Package managers**, published by GoReleaser on every release:
  - **Homebrew:** a cask in `avero-it/homebrew-tap` (`Casks/sie.rb`, macOS and Linux). A `postflight` hook removes the macOS quarantine flag, since the binaries are unsigned.
  - **Scoop:** a manifest in `avero-it/scoop-bucket` (`sie.json`).
  - **Linux packages:** `.deb`, `.rpm` and `.apk` (nfpm, `/usr/bin/sie` plus the LICENSE), attached to the release and covered by `checksums.txt`.
  - **The token:** writing to the tap and bucket needs the repository secret **`TAP_GITHUB_TOKEN`** in avero-it/sie: a fine-grained PAT, resource owner `avero-it`, access to only those two repos, Contents read and write. Without it, `skip_upload` turns those two steps off and the release still succeeds. When it expires, create a new one the same way and update the secret.
- **apt repository** (`.github/workflows/apt.yml`, `scripts/build-apt-repo.sh`): a signed repo at `https://avero-it.github.io/sie` (GitHub Pages, source "GitHub Actions"), suite `stable`, component `main`, amd64 and arm64.
  - It is a **separate workflow**, because releases are immutable and a failure there must never force a new version. It runs after a successful Release (`workflow_run`), on pushes to `main` that touch `website/` (see below), and by hand: `gh workflow run apt.yml`.
  - Every run first waits (up to 25 min) until the release of the tag on its commit has its `.deb`, so a push-triggered run can't publish a stale repo. Each run downloads the `.deb` of **every** release, rebuilds the whole repo (apt-ftparchive, signed with the secret **`APT_GPG_PRIVATE_KEY`**), installs `sie` from it as a smoke test, then deploys. A Pages deploy replaces the whole site, so nothing is incremental.
  - Without the secret the workflow only prints a notice. Key: RSA 4096, no passphrase, no expiry, uid `sie apt repository`. To rotate it, generate a new key, update the secret, rerun the workflow; users must fetch the new `sie.gpg` again.
  - `.rpm` and `.apk` are only release downloads (no repository).
- **Website** (`website/`, `scripts/build-website.sh`): the project page at `https://avero-it.github.io/sie/`, served from the same Pages site as the apt repo (only one deploy can exist, and it replaces the whole site, so the page is built into the same `site/` directory by `apt.yml`, after `build-apt-repo.sh`, which no longer writes an `index.html`).
  - Plain hand-written `index.html`, `style.css`, `sie-screen.js` and `demos.js` (no framework, no CDN, no build step). `scripts/build-website.sh <out> <tag>` copies them and replaces `__VERSION__` with the latest release tag (`gh release view`); the tag must look like `v1.2.3`. Preview locally: `scripts/build-website.sh /some/dir v0.9.0 && python3 -m http.server -d /some/dir`.
  - **Demos:** the hero and every feature row (`<div class="term" data-demo="id">`) play a scripted session on a fake sie screen. `sie-screen.js` is the engine (a text grid drawn from a state object; `s.gutter` and `s.base` widen the line-number gutter and offset the numbers for the Large files demo, plus the page manager: an `IntersectionObserver` starts a demo when it is scrolled into view and stops it when it leaves, `document.hidden` pauses all, `prefers-reduced-motion` draws one still frame). `demos.js` holds the scenarios, each `{cols, rows, run(d), still(d)}`; `d.sleep` is cancellable, so a scenario is plain async code.
  - **Engine features that mirror the app:** the column ruler (`s.ruler`, default on, hidden while `s.wrap`; the engine adds one row to every non-shell demo so the text keeps the height the scenario was written for), horizontal scroll (`s.left`), wrap (`s.wrap`, `wrapParts` copies `editor.Segments`, `↳` on continuation rows, `WRAP` in the status line) and the live search (`d.find(q)` underlines the other matches with smart case, `d.input(label, text, note)` shows `not found`). The Live search and Column ruler and wrapping features have their own demos (`search`, `wrap`). For the AI agent demo (`agent`, the third feature, `id="agent"`, linked from the nav and the hero): `s.mcp` puts `● MCP` in the status line, `d.info(text)` shows a message without the `> ` of an echo, and `d.choice(question, answers)` builds the one-key question like `modeChoice` (the question is cut so the answers stay visible).
  - **Scenario text must match the app.** Every prompt, echo, status line and error shown comes from sie itself (captured by running the real app code with the validate and syntax adapters); the ripple and indent-guide math copy `internal/core/app/{ripple,guide}.go`. When a command's text or behavior changes, update the scenario. The `<pre>` inside each `.screen` is the no-JS fallback: a pasted copy of that demo's `still()` frame, so refresh it when a `still()` or the engine changes: `node scripts/website-stills.js` lists stale fallbacks (exit 1) and `--write` rewrites them in `index.html` by running the real `sie-screen.js` and `demos.js` against a stub page.
  - **Changelog** (`changelog.html`): built by `scripts/build-changelog.sh <out>` from `website/changelog.template.html`, as a step of `apt.yml` (so it updates itself after every Release; the checkout uses `fetch-depth: 0`). Each *published* GitHub release gets a section listing the commit subjects in `git log --no-merges <previous published release>..<tag>`, so the commits of a tag that was never published (v0.10.0) appear under the next release, and the oldest release says "First release". Nothing to edit by hand, but the entries are commit subjects: write them to be read. Rebuild any time with `gh workflow run apt.yml`. Local preview: `scripts/build-website.sh out v0.10.1 && scripts/build-changelog.sh out` (needs `gh` logged in). `*.template.html` files are not copied to the site by `build-website.sh`.
  - Install commands, keymap and config keys on the page are copies of the README sections: change both together. Without the GPG secret nothing deploys (the gate), as for the apt repo.
- **First package-manager release:** v0.6.2. v0.6.0 predates the `TAP_GITHUB_TOKEN` secret, and v0.6.1 failed on the tap step (see below), so the tap and bucket start at v0.6.2. Releases are immutable: a published tag can't be re-run, a fix needs a new version. Never put two release tags on one commit: GoReleaser picks the highest and fails if that release already exists.
- **GoReleaser templates:** in `repository.token` and `skip_upload` use `.Env.NAME` (`envOrDefault` is not defined there). Archive and nfpm `src` paths do support `envOrDefault`.
- **To release:** `git tag -a vX.Y.Z -m … && git push origin vX.Y.Z`. To try the release locally: `goreleaser release --snapshot --clean` (output in `dist/`, which is git-ignored).
- **Pins:** actions are pinned to exact versions at least two weeks old (checkout v7.0.1, setup-go v7.0.0, goreleaser-action v7.2.3). Bump them deliberately.
- `.gitattributes` forces LF checkouts, so the Windows runners see the same bytes (gofmt, fuzz corpora).

## Conventions

- Go 1.26, standard `gofmt`/`goimports`. Packages are small and named for what they hold, not `utils`.
- Interfaces live in `ports` (consumer side), are small, and are only introduced when there is a second implementation or a test fake.
- Errors are wrapped with `%w` and carry context. No panics in `domain` or `app`. Invalid input returns errors.
- No global mutable state. Everything is constructed in `cmd/sie` and passed in.
- `context.Context` only at app/adapter boundaries (I/O), never in the domain.
- Tests are table-driven. Use `testing/fstest` or in-memory fakes for ports. Fuzz the piece table against a naive `[]byte` model. Use `tcell.SimulationScreen` golden tests for rendering (`-update` flag regenerates goldens).
- **Dependencies are vendored.** `vendor/` is committed, and the go command builds from it automatically, so builds need no network. After any change to `go.mod` (`go get`, version bumps), run `go mod tidy && go mod vendor` and commit `vendor/` in the same commit. `go mod verify` checks the module cache against `go.sum`. Never edit files under `vendor/`. archtest and gofmt checks skip it (`gofmt -l $(git ls-files '*.go' | grep -v '^vendor/')`).
- **New dependencies need justification** in the PR/commit message: pure Go, maintained, and not trivially replaceable by the stdlib. Current allow-list: `github.com/gdamore/tcell/v2` v2.13.10 (adapters/tui only; `cmd/sie` gets the screen through `tui.New`), `github.com/rivo/uniseg`, `golang.org/x/sys` (adapters only, for the Windows clipboard; already a tcell dependency), `github.com/spf13/viper` v1.21.0 (adapters/config only; requested for config files), `github.com/spf13/cobra` v1.10.2 (cmd/sie only; requested for the CLI), `github.com/alecthomas/chroma/v2` v2.27.0 (adapters/syntax only; requested for syntax highlighting; adds about 4 MB, since all lexers are embedded), `github.com/goccy/go-yaml` v1.19.2 (adapters/validate only; YAML errors with line and column), `github.com/pelletier/go-toml/v2` (adapters/validate; already a viper dependency). archtest enforces where tcell, viper, cobra and chroma may be imported. Pin exact versions that are at least two weeks old.

## Definition of done

1. `go vet`, `golangci-lint run` and `go test -race ./...` pass.
2. The cross-compile matrix passes, and the cgo check prints nothing.
3. Dependency rules hold (no forbidden imports in `internal/core`).
4. New commands are registered once and reachable from the prompt; bindings and menu entries reference the ID.
5. CLAUDE.md is updated if architecture, keymap or conventions changed.

## Subagents (`.claude/agents/`)

| Agent | Use it for |
|---|---|
| `architect` | Reviewing a change or design for boundary violations, port design, command-registry rules, new dependencies. Read-only. |
| `core-engineer` | Anything under `internal/core/**`: piece table, undo, cursor, viewport, command registry, focus/menu/prompt models, fuzzy matcher. |
| `tui-engineer` | `internal/adapters/tui` and `internal/adapters/keymap`: event loop, painting, mouse hit-testing, terminal quirks, golden tests. |
| `platform-qa` | Cross-compilation, cgo checks, fs/clipboard/config adapters, file edge cases (CRLF, BOM, large files, permissions), CI and release. |
