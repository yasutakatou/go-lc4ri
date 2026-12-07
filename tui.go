package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// tui is the interactive split screen: an always-editable Markdown editor on
// top and a live OS terminal on the bottom. F2 switches focus between them.
type tui struct {
	app    *tview.Application
	pages  *tview.Pages
	body   *tview.Flex
	editor *markedEditor
	term   *TermView
	status *tview.TextView

	file       string
	cfg        Config
	keys       map[string]keySpec // resolved from cfg.Keybindings; see keybindings.go
	dir        string
	profile    string
	dirty      bool
	focusTerm  bool
	termWeight int
	overlay    string

	// quiet suppresses status-bar refreshes while the cursor is being driven
	// programmatically (applyDoc / moveCursorToRow synthesize one key event per
	// row, and each would otherwise re-scan the whole document).
	quiet bool

	// F5 starts an Engine-driven run of the block from the cursor to the next
	// boundary. Shell commands are delegated to the visible terminal and their
	// output — plus directive markers (write:, assert:, …) — is streamed back
	// into a single ```output block placed at the boundary.
	capMu   sync.Mutex
	running bool        // an F5 / Run-All run is in progress
	sess    *runSession // the active run's output-block target
	eng     *Engine     // the engine driving the active run (for cancel)
	aborted bool        // set by cancelRun so finishCommand labels it "[cancelled]"
	capIdle time.Duration
	cwd     string // shell cwd carried across runs (seeded from the runbook dir)

	// Per-command terminal capture (one command of the run at a time).
	capActive    bool
	capID        string
	capBegin     string
	capEnd       string
	capAcc       strings.Builder // accumulated, ANSI-stripped shell output
	capStarted   bool            // begin marker seen
	capScheduled bool            // a render is already queued (coalescing)
	capDone      chan ExecResult // signalled when the command's end marker arrives
	idleTimer    *time.Timer     // inactivity timeout for the current command
	capSeq       int             // unique id source

	// Git integration (tui_git.go). git holds the effective settings —
	// config.json, overlaid by GO_LC4RI_GIT_* variables, overlaid by the
	// in-app form; gitFile / gitEnv remember the first two so "Save" never
	// copies an environment-only secret into the file.
	git     GitConfig
	gitFile GitConfig
	gitEnv  map[string]string
	gitAuth *gitAuth // caches GitHub App installation tokens
	gitInit bool
	gitBusy bool // a pull / push is in flight (guarded by capMu)
}

// runSession is the document state for one F5 run: the lines surrounding the
// output block, the cursor anchor row, and the finalized output accumulated so
// far (headers + completed command output + directive markers).
type runSession struct {
	pre, post []string
	row       int
	committed strings.Builder // guarded by tui.capMu
}

// reMarkerTail parses the exit status (and optional working directory) appended
// to a command's end marker line, e.g. "EC=0;PWD=/home/user".
var reMarkerTail = regexp.MustCompile(`^EC=(-?\d+)(?:;PWD=(.*))?$`)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b[=>]`)

// dropSentinelLines removes any captured line carrying the wrapper sentinel
// (the echoed begin/end markers and the `__lc4ri_ec=…; printf …` closing line).
// Bracketed paste normally keeps these out of the stream entirely; this is the
// fallback for shells that ignore bracketed paste and echo the wrapper inline,
// so a stray wrapper line never leaks into the ```output block.
func dropSentinelLines(s string) string {
	if !strings.Contains(s, termHideSentinel) {
		return s
	}
	lines := strings.Split(s, "\n")
	kept := lines[:0]
	for _, ln := range lines {
		if strings.Contains(ln, termHideSentinel) {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.Join(kept, "\n")
}

// stripCapture removes ANSI control sequences and normalises line endings.
func stripCapture(s string) string {
	s = ansiRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

const (
	editorWeight  = 3
	minTermWeight = 1
	maxTermWeight = 20
	// statusHeight is 2 rows: a context line ("what F5 runs from here") above
	// the shortcut reminder. The context line is what makes the document →
	// terminal → output flow discoverable without reading the manual.
	statusHeight = 2
)

// markedEditor is the Markdown editor with one extra behaviour: after the
// underlying TextArea draws, any visible line beginning with doneMarker — two
// leading spaces, the flag an executed block's first line carries — is
// recoloured in executedStyle, so finished steps are unmistakable on the
// cramped TUI screen. TextArea has no per-line styling
// API, so we overlay the colour directly on the screen cells. Wrapping is off
// (see build), so each screen row maps 1:1 to a document line at rowOffset+row.
type markedEditor struct {
	*tview.TextArea
}

func (m *markedEditor) Draw(screen tcell.Screen) {
	m.TextArea.Draw(screen)

	x, y, width, height := m.GetInnerRect()
	if width <= 0 || height <= 0 {
		return
	}
	rowOffset, _ := m.GetOffset()
	lines := strings.Split(m.GetText(), "\n")
	for row := 0; row < height; row++ {
		li := rowOffset + row
		if li < 0 || li >= len(lines) {
			continue
		}
		if !strings.HasPrefix(lines[li], doneMarker) {
			continue
		}
		for col := 0; col < width; col++ {
			mainc, combc, _, _ := screen.GetContent(x+col, y+row)
			screen.SetContent(x+col, y+row, mainc, combc, executedStyle)
		}
	}
}

// runTUI loads the document (creating an empty buffer if it does not yet exist)
// and starts the interactive application.
func runTUI(file, profile string) int {
	abs, err := filepath.Abs(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "code-lc4ri:", err)
		return 2
	}
	data, err := os.ReadFile(abs)
	if err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "code-lc4ri:", err)
		return 2
	}
	content := strings.ReplaceAll(string(data), "\r\n", "\n")

	cfg := LoadConfig()
	keys, err := resolveKeybindings(cfg.Keybindings)
	if err != nil {
		fmt.Fprintln(os.Stderr, "code-lc4ri: config:", err)
		return 2
	}

	t := &tui{
		app:        tview.NewApplication(),
		file:       abs,
		cfg:        cfg,
		keys:       keys,
		dir:        filepath.Dir(abs),
		profile:    profile,
		termWeight: 2,
	}
	if err := t.build(content); err != nil {
		fmt.Fprintln(os.Stderr, "code-lc4ri: terminal:", err)
		return 1
	}

	runErr := t.app.Run()
	t.term.Close()
	if runErr != nil {
		fmt.Fprintln(os.Stderr, "code-lc4ri:", runErr)
		return 1
	}
	return 0
}

// shellOverride returns the configured shell name, or "" for the OS default.
func (t *tui) shellOverride() string {
	if t.cfg.Shell != nil {
		return *t.cfg.Shell
	}
	return ""
}

// build wires up the editor, the terminal and the status bar.
func (t *tui) build(content string) error {
	if t.cwd == "" {
		t.cwd = t.dir // commands start in the runbook's directory
	}
	if t.keys == nil { // defensive: run with the built-in bindings
		t.keys, _ = resolveKeybindings(nil)
	}
	t.initGit()
	t.editor = &markedEditor{TextArea: tview.NewTextArea()}
	t.editor.SetWrap(false)
	t.editor.SetText(content, false)
	t.editor.SetBorder(true).SetTitle(t.docTitle())
	t.editor.SetChangedFunc(func() {
		if !t.dirty {
			t.dirty = true
			t.editor.SetTitle(t.docTitle())
		}
	})
	t.editor.SetFocusFunc(func() {
		t.focusTerm = false
		t.refreshStatus()
	})
	// Keep the status bar's "what will run here" line in sync with the cursor.
	t.editor.SetMovedFunc(func() { t.refreshStatus() })

	tv, err := NewTermView(t.app, t.dir, t.shellOverride())
	if err != nil {
		return err
	}
	t.term = tv
	t.term.SetTitle(" ② Terminal — " + tv.label + " · commands run here (" + t.keyLabel(actFocus) + ": focus) ")
	t.term.onExit = func() { t.app.Stop() } // closing the shell exits the app
	t.term.onData = t.onTermData
	t.term.SetFocusFunc(func() {
		t.focusTerm = true
		t.refreshStatus()
	})
	t.term.Start()

	// Two rows: what F5 would do right now, then the shortcut reminder. Wrapping
	// is off so a long line is clipped instead of stealing the row below it.
	t.status = tview.NewTextView().SetDynamicColors(true).SetWrap(false)

	t.body = tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(t.editor, 0, editorWeight, true).
		AddItem(t.term, 0, t.termWeight, false).
		AddItem(t.status, statusHeight, 0, false)

	t.pages = tview.NewPages().AddPage("main", t.body, true, true)
	t.app.SetRoot(t.pages, true).EnableMouse(true)
	t.app.SetInputCapture(t.onKey)
	t.app.SetFocus(t.editor)
	t.refreshStatus()
	return nil
}

// docTitle labels the top pane with its role and the two keys that matter
// there, so the split screen explains itself without opening the help.
func (t *tui) docTitle() string {
	mark := ""
	if t.dirty {
		mark = "*"
	}
	return " ① Runbook — " + mark + filepath.Base(t.file) +
		" · " + t.keyLabel(actRun) + ": run the block at the cursor · " + t.keyLabel(actSave) + ": save "
}

// onKey handles the global shortcuts, resolved from cfg.Keybindings (see
// keybindings.go). Everything it does not consume falls through to the
// focused widget (the editor or the terminal).
func (t *tui) onKey(ev *tcell.EventKey) *tcell.EventKey {
	if t.overlay != "" {
		// The help overlay is dismissed with Esc / the configured help key.
		// Interactive overlays (prompt / confirm) own their own keys and
		// dismiss themselves, so let their events through untouched.
		if t.overlay == "help" {
			if ev.Key() == tcell.KeyEsc || t.keys[actHelp].matches(ev) {
				t.closeOverlay()
				return nil
			}
			// Let the help text scroll when it is taller than the screen.
			switch ev.Key() {
			case tcell.KeyUp, tcell.KeyDown, tcell.KeyPgUp, tcell.KeyPgDn, tcell.KeyHome, tcell.KeyEnd:
				return ev
			}
			return nil
		}
		// A git error panel is read-only: Esc or Enter dismisses it.
		if t.overlay == "gitresult" {
			if ev.Key() == tcell.KeyEsc || ev.Key() == tcell.KeyEnter {
				t.closeOverlay()
				return nil
			}
			return ev
		}
		// The Markdown preview is read-only: everything except the toggle-back
		// keys passes through so the TextView's own scrolling (arrows, PgUp/Dn,
		// Home/End) keeps working.
		if t.overlay == "preview" {
			if ev.Key() == tcell.KeyEsc || t.keys[actPreview].matches(ev) {
				t.closeOverlay()
				return nil
			}
			return ev
		}
		return ev
	}

	switch {
	case t.keys[actQuit].matches(ev):
		t.app.Stop()
		return nil
	case t.keys[actHelp].matches(ev):
		t.showHelp()
		return nil
	case t.keys[actPreview].matches(ev):
		t.showPreview()
		return nil
	case t.keys[actSave].matches(ev):
		t.save()
		return nil
	case t.keys[actRun].matches(ev):
		t.runFromEditor()
		return nil
	case t.keys[actRunAll].matches(ev):
		t.runAll()
		return nil
	case t.keys[actCancel].matches(ev):
		t.cancelRun()
		return nil
	case t.keys[actGitPull].matches(ev):
		t.gitPull()
		return nil
	case t.keys[actGitPush].matches(ev):
		t.gitPush()
		return nil
	case t.keys[actGitSettings].matches(ev):
		t.showGitSettings()
		return nil
	case ev.Key() == tcell.KeyCtrlR:
		// Fixed convenience alias for "run", independent of whatever key the
		// run action itself is bound to. Consumed only while the editor is
		// focused so the embedded shell keeps Ctrl-R (reverse history search)
		// for itself.
		if !t.focusTerm {
			t.runFromEditor()
			return nil
		}
	case ev.Key() == tcell.KeyEnter:
		// Fixed convenience alias: Ctrl-Enter also runs, for terminals that
		// report the modifier (iTerm2, kitty, …). A plain Enter has no
		// modifier and falls through to the editor as a newline; on terminals
		// that can't distinguish the two this simply never fires.
		if ev.Modifiers()&tcell.ModCtrl != 0 && !t.focusTerm {
			t.runFromEditor()
			return nil
		}
	case t.keys[actResizeShrink].matches(ev):
		// shrink terminal / widen Markdown
		t.resizeTerm(-1)
		return nil
	case t.keys[actResizeGrow].matches(ev):
		// grow terminal
		t.resizeTerm(1)
		return nil
	case t.keys[actFocus].matches(ev):
		// Focus switch. (Tab is intentionally left for the focused pane: the
		// terminal needs it for shell completion, the editor for indentation.)
		t.toggleFocus()
		return nil
	case t.keys[actNextStep].matches(ev):
		// Jump to the next / previous runnable step, so reaching a command never
		// means scrolling line by line through the prose around it. Consumed only
		// while the editor is focused — the shell keeps these keys (Ctrl-N /
		// Ctrl-P are history navigation) for itself.
		if !t.focusTerm {
			t.jumpStep(+1)
			return nil
		}
	case t.keys[actPrevStep].matches(ev):
		if !t.focusTerm {
			t.jumpStep(-1)
			return nil
		}
	case ev.Key() == tcell.KeyUp:
		// Fixed fallback for terminals that deliver Ctrl+Arrow. On macOS these
		// are usually swallowed by Mission Control / App Exposé, so the
		// resizeShrink/resizeGrow bindings are the reliable ones.
		if ev.Modifiers()&tcell.ModCtrl != 0 {
			t.resizeTerm(-1)
			return nil
		}
	case ev.Key() == tcell.KeyDown:
		if ev.Modifiers()&tcell.ModCtrl != 0 {
			t.resizeTerm(1)
			return nil
		}
	}
	return ev
}

// toggleFocus moves focus between the editor and the terminal.
func (t *tui) toggleFocus() {
	if t.focusTerm {
		t.app.SetFocus(t.editor)
	} else {
		t.app.SetFocus(t.term)
	}
}

// cursorRow returns the row the next run would start at (the selection start,
// or the cursor when nothing is selected) — the same anchor runFromEditor uses.
func (t *tui) cursorRow() int {
	row, _, _, _ := t.editor.GetCursor()
	if row < 0 {
		return 0
	}
	return row
}

// moveCursorToRow drives the cursor to `row` and anchors the view a couple of
// lines above it. The cursor is moved with synthesized arrow keys rather than a
// byte-offset Select: a cold Select to a far offset mis-maps until the TextArea
// has built its line layout, whereas single-row moves build it as they go (the
// same reason applyDoc works this way).
func (t *tui) moveCursorToRow(row int) {
	if row < 0 {
		row = 0
	}
	from := t.cursorRow()
	key := tcell.KeyDown
	n := row - from
	if n < 0 {
		key, n = tcell.KeyUp, -n
	}
	ih := t.editor.InputHandler()
	noop := func(tview.Primitive) {}
	t.quiet = true
	for i := 0; i < n; i++ {
		ih(tcell.NewEventKey(key, 0, tcell.ModNone), noop)
	}
	t.quiet = false

	top := row - 2
	if top < 0 {
		top = 0
	}
	t.editor.SetOffset(top, 0)
}

// jumpStep moves the cursor to the next (dir > 0) or previous (dir < 0)
// runnable step. Reaching a command this way costs one keystroke instead of a
// scroll through everything between here and there.
func (t *tui) jumpStep(dir int) {
	lines := strings.Split(t.editor.GetText(), "\n")
	from := t.cursorRow()
	var (
		row int
		ok  bool
	)
	if dir > 0 {
		row, ok = NextStepRow(lines, from, DefaultIndentSpaces)
	} else {
		row, ok = PrevStepRow(lines, from, DefaultIndentSpaces)
	}
	if !ok {
		where := "after"
		if dir < 0 {
			where = "before"
		}
		t.flash("[grey]no runnable step " + where + " this line[-]")
		return
	}
	t.app.SetFocus(t.editor)
	t.moveCursorToRow(row)
	t.refreshStatus()
}

// resizeTerm grows (delta>0) or shrinks (delta<0) the terminal pane.
func (t *tui) resizeTerm(delta int) {
	t.termWeight += delta
	if t.termWeight < minTermWeight {
		t.termWeight = minTermWeight
	}
	if t.termWeight > maxTermWeight {
		t.termWeight = maxTermWeight
	}
	t.body.ResizeItem(t.term, 0, t.termWeight)
	t.refreshStatus()
}

// save writes the editor buffer to disk.
func (t *tui) save() {
	if err := t.writeDoc(); err != nil {
		t.flash("[red]save failed: " + tview.Escape(err.Error()) + "[-]")
		return
	}
	t.flash("[green]saved " + tview.Escape(t.file) + "[-]")
}

// writeDoc writes the editor buffer to disk and clears the unsaved flag,
// without touching the status bar.
func (t *tui) writeDoc() error {
	if err := os.WriteFile(t.file, []byte(t.editor.GetText()), 0o644); err != nil {
		return err
	}
	t.dirty = false
	t.editor.SetTitle(t.docTitle())
	return nil
}

// runFromEditor runs the block of commands from the cursor down to the next
// boundary (a horizon rule, blank line or output fence), driving the same LC4RI
// engine the headless runner uses — so every directive (write:, prompt:,
// assert:, [retry], [parallel], include:, # env:, numbered variables, fenced
// bash / yaml blocks) is honoured. Shell commands run in the visible terminal
// and their output, together with directive markers, streams back into a single
// ```output block placed at the boundary. Focus stays on the cursor's line.
func (t *tui) runFromEditor() {
	t.capMu.Lock()
	busy := t.running
	t.capMu.Unlock()
	if busy {
		t.flash("[yellow]a command is still running…[-]")
		return
	}

	// cmd.exe can't be bracketed for capture — just send the line interactively.
	if t.term.Kind() == "cmd" {
		if line := strings.TrimSpace(cleanCommandLine(t.editorChunk())); line != "" {
			t.term.SendString(line + "\r")
			t.app.SetFocus(t.term)
		}
		return
	}

	lines := strings.Split(t.editor.GetText(), "\n")
	row, _, _, _ := t.editor.GetCursor() // start row (selection start, or cursor)
	if row < 0 {
		row = 0
	}
	if row >= len(lines) {
		row = len(lines) - 1
	}

	// The block's first line may carry a done-marker from a previous run; clear
	// it so the parser and boundary detection see the real command. (Only first
	// lines are ever marked, and blocks are boundary-separated, so a single strip
	// here is enough — markers on other, already-run blocks are left untouched.)
	if mi := firstNonBlank(lines, row, len(lines)); mi >= 0 {
		lines[mi] = stripDoneMarker(lines[mi])
	}

	// The output block goes at the block boundary; drop any stale block there.
	insertAt := FindBlockBoundary(lines, row, DefaultIndentSpaces)

	// Refuse a run that would do nothing rather than marking the line green and
	// growing an empty ```output block — the single most confusing failure mode
	// for a newcomer, hit by putting the cursor in prose or *inside* a fenced
	// block instead of on its opening ``` line.
	if !HasRunnableStep(lines, row, insertAt, DefaultIndentSpaces) {
		t.flash(t.noStepHint())
		return
	}
	lines, insertAt = removeOutputBlockAt(lines, insertAt)
	pre := append([]string{}, lines[:insertAt]...)
	post := append([]string{}, lines[insertAt:]...)

	// Flag the block's first line as executed so progress is visible in the
	// narrow TUI. The engine still runs the unmarked `lines`; only the displayed
	// document (via pre) carries the marker.
	if mi := firstNonBlank(pre, row, len(pre)); mi >= 0 {
		pre[mi] = addDoneMarker(pre[mi])
	}

	sess := &runSession{pre: pre, post: post, row: row}
	idle := time.Duration(t.cfg.Timeout) * time.Millisecond
	if idle <= 0 {
		idle = 10 * time.Second
	}

	t.capMu.Lock()
	t.running = true
	t.sess = sess
	t.capIdle = idle
	t.aborted = false
	t.capMu.Unlock()

	// Reflect the block removal immediately and keep focus on the command line.
	t.app.SetFocus(t.editor)
	t.applyDoc(pre, nil, post, row)
	t.refreshStatus()

	go t.runEngine(lines, row, sess, true)
}

// runAll executes the entire document top to bottom (like the headless runner),
// streaming every command's output into a single ```output block appended at
// the end. Previously-captured output blocks and executed-line markers are
// cleared first so the run starts from a clean runbook.
func (t *tui) runAll() {
	t.capMu.Lock()
	busy := t.running
	t.capMu.Unlock()
	if busy {
		t.flash("[yellow]a command is still running…[-]")
		return
	}
	if t.term.Kind() == "cmd" {
		t.flash("[yellow]Run All is unavailable on cmd.exe[-]")
		return
	}

	clean := stripRunArtifacts(strings.Split(t.editor.GetText(), "\n"))
	if !HasRunnableStep(clean, 0, -1, DefaultIndentSpaces) {
		t.flash(t.noStepHint())
		return
	}
	// Drop trailing blank lines, then leave exactly one before the output block.
	for len(clean) > 0 && strings.TrimSpace(clean[len(clean)-1]) == "" {
		clean = clean[:len(clean)-1]
	}
	pre := append([]string{}, clean...)
	pre = append(pre, "") // blank separator before the ```output block

	sess := &runSession{pre: pre, post: nil, row: len(pre)}
	idle := time.Duration(t.cfg.Timeout) * time.Millisecond
	if idle <= 0 {
		idle = 10 * time.Second
	}

	t.capMu.Lock()
	t.running = true
	t.sess = sess
	t.capIdle = idle
	t.aborted = false
	t.capMu.Unlock()

	t.app.SetFocus(t.editor)
	t.applyDoc(pre, nil, nil, sess.row)
	t.refreshStatus()

	go t.runEngine(clean, 0, sess, false)
}

// cancelRun stops the active run: it flags the engine so the AND-chain and any
// retries stop advancing, interrupts the command currently running in the
// visible shell with Ctrl-C, and unblocks the capture that would otherwise wait
// for an end marker the interrupted command will never print.
func (t *tui) cancelRun() {
	t.capMu.Lock()
	if !t.running {
		t.capMu.Unlock()
		t.flash("[grey]nothing is running[-]")
		return
	}
	eng := t.eng
	active := t.capActive
	begin := t.capBegin
	t.aborted = true
	t.capMu.Unlock()

	if eng != nil {
		eng.Cancel()
	}
	t.term.SendString("\x03") // Ctrl-C to the live shell
	if active {
		t.finishCommand(begin, true)
	}
	t.flash("[yellow]run cancelled[-]")
}

// stripRunArtifacts returns the document with every ```output block removed and
// every executed-line marker cleared, i.e. the clean runbook a fresh run sees.
func stripRunArtifacts(lines []string) []string {
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		if m := reFenceOpen.FindStringSubmatch(lines[i]); m != nil {
			info := strings.TrimSpace(lines[i][len(m[1])+len(m[2]):])
			if fenceLang(info) == "output" {
				if fb, ok := CollectFencedBlock(lines, i); ok {
					i += fb.Consumed - 1
					continue
				}
			}
		}
		out = append(out, stripDoneMarker(lines[i]))
	}
	return out
}

// runEngine executes the block on a background goroutine. Output and directive
// markers are pushed into the session via the Engine's hooks; shell commands are
// delegated to the visible terminal through execInTerminal. stopAtBoundary is
// true for a run-from-cursor (F5) and false for Run-All (F9), which runs the
// whole document top to bottom.
func (t *tui) runEngine(lines []string, startIdx int, sess *runSession, stopAtBoundary bool) {
	t.capMu.Lock()
	seed := t.cwd
	t.capMu.Unlock()
	if seed == "" {
		seed = t.dir
	}
	eng := NewEngine(t.cfg, seed)
	t.capMu.Lock()
	t.eng = eng
	t.capMu.Unlock()
	opts := RunOptions{
		Profile:     t.profile,
		ExecCommand: t.execInTerminal,
		OnCommand:   func(cmd string) { t.sessHeader(sess, cmd) },
		OnOutput:    func(chunk string) { t.sessInfo(sess, strings.TrimRight(chunk, "\n")) },
		OnInfo:      func(text string) { t.sessInfo(sess, text) },
		Prompt:      t.askPrompt,
		ConfirmRun:  t.askConfirm,
		GitPush:     t.gitPushFromRun,
	}
	res := eng.RunWith(lines, startIdx, stopAtBoundary, opts)

	t.capMu.Lock()
	t.running = false
	t.eng = nil
	t.cwd = eng.Cwd // carry the working directory into the next run
	t.capMu.Unlock()
	t.app.QueueUpdateDraw(func() {
		t.renderDoc()
		if !res.RanAny {
			// The pre-flight check in runFromEditor makes this rare (a block of
			// nothing but "# env:" lines, say) — but never leave a run that did
			// nothing looking like one that succeeded.
			t.undoDoneMarker(sess)
			t.flash(t.noStepHint())
			return
		}
		// The cursor deliberately stays on the block that just ran: its
		// output has to be read before moving on. The nextStep key jumps to
		// the following step once you are ready for it.
		t.refreshStatus()
	})
}

// noStepHint is the message shown when a run would execute nothing: it names
// the three forms that are runnable and the key that jumps to the nearest one.
func (t *tui) noStepHint() string {
	// Kept under 80 columns: the shortcut row below already names the
	// jump-to-next-step key, so the message spends its width on the three
	// forms that are runnable.
	return "[yellow]nothing to run here[-] [grey]— a step is[-] [white]- command[-][grey],[-] [white]1. command[-]" +
		"[grey] or a[-] [white]```bash[-] [grey]block[-]"
}

// undoDoneMarker clears the executed flag runFromEditor optimistically placed on
// the block's first line, for a run that turned out to execute nothing.
func (t *tui) undoDoneMarker(sess *runSession) {
	if sess == nil {
		return
	}
	mi := firstNonBlank(sess.pre, sess.row, len(sess.pre))
	if mi < 0 || !strings.HasPrefix(sess.pre[mi], doneMarker) {
		return
	}
	sess.pre[mi] = stripDoneMarker(sess.pre[mi])
	t.applyDoc(sess.pre, nil, sess.post, sess.row)
}

// execInTerminal implements RunOptions.ExecCommand: it brackets cmd with marker
// lines, sends it to the live shell and blocks until the end marker (carrying
// the exit code) arrives, streaming the command's output back into the document
// meanwhile. It runs on the engine goroutine, not the UI thread.
func (t *tui) execInTerminal(cmd string) ExecResult {
	kind := t.term.Kind()

	t.capMu.Lock()
	id := fmt.Sprintf("%d", t.capSeq)
	t.capSeq++
	t.capMu.Unlock()

	wrapped, begin, end, ok := wrapCommand(kind, cmd, id)
	if !ok {
		t.term.SendString(cmd + "\r")
		return ExecResult{}
	}

	ch := make(chan ExecResult, 1)
	t.capMu.Lock()
	idle := t.capIdle
	t.capActive = true
	t.capID = begin
	t.capBegin = begin
	t.capEnd = end
	t.capAcc.Reset()
	t.capStarted = false
	t.capScheduled = false
	t.capDone = ch
	t.idleTimer = time.AfterFunc(idle, func() {
		t.app.QueueUpdateDraw(func() { t.finishCommand(begin, true) })
	})
	t.capMu.Unlock()

	// Send the wrapped command as a bracketed paste (ESC [200~ … ESC [201~) so
	// the shell takes the whole multi-line buffer as one unit and runs it on the
	// trailing Enter — instead of accepting and echoing it line by line. That
	// keeps the shell's per-line prompt + input echo (including the closing
	// `__lc4ri_ec=…; printf …` wrapper) out of the captured stream, so only the
	// real command output lands between the begin/end markers. Modern posix
	// shells and PowerShell (PSReadLine) honour bracketed paste; the markers are
	// ignored harmlessly otherwise, and dropSentinelLines is the fallback net.
	t.term.SendString("\x1b[200~" + wrapped + "\x1b[201~\r")
	return <-ch
}

// onTermData receives every chunk of raw shell output. While a command capture
// is active it strips the begin marker, resets the inactivity timer and either
// finalizes (end marker seen) or schedules a coalesced live render.
func (t *tui) onTermData(p []byte) {
	t.capMu.Lock()
	if !t.capActive {
		t.capMu.Unlock()
		return
	}
	t.capAcc.WriteString(stripCapture(string(p)))
	if t.idleTimer != nil {
		t.idleTimer.Reset(t.capIdle)
	}

	if !t.capStarted {
		acc := t.capAcc.String()
		if i := strings.Index(acc, t.capBegin); i >= 0 {
			t.capStarted = true
			rest := strings.TrimPrefix(acc[i+len(t.capBegin):], "\n")
			t.capAcc.Reset()
			t.capAcc.WriteString(rest)
		}
	}
	// Only finalize once the whole end-marker line has arrived (it ends with a
	// newline), so the trailing EC=…;PWD=… payload is complete before we parse it.
	done := false
	if t.capStarted {
		s := t.capAcc.String()
		if i := strings.Index(s, t.capEnd); i >= 0 && strings.IndexByte(s[i:], '\n') >= 0 {
			done = true
		}
	}
	schedule := !t.capScheduled
	if schedule {
		t.capScheduled = true
	}
	id := t.capID
	t.capMu.Unlock()

	if done {
		t.app.QueueUpdateDraw(func() { t.finishCommand(id, false) })
		return
	}
	if schedule {
		t.app.QueueUpdateDraw(func() { t.renderDoc() })
	}
}

// finishCommand ends the current command's capture: it extracts the output and
// exit code, appends the output to the session, renders, and signals the
// waiting execInTerminal. Runs on the UI thread.
func (t *tui) finishCommand(id string, timedOut bool) {
	t.capMu.Lock()
	if !t.capActive || t.capID != id {
		t.capMu.Unlock()
		return
	}
	if t.idleTimer != nil {
		t.idleTimer.Stop()
		t.idleTimer = nil
	}
	acc := t.capAcc.String()
	out, code, cwd := acc, 0, ""
	if i := strings.Index(acc, t.capEnd); i >= 0 {
		out = acc[:i]
		tail := acc[i+len(t.capEnd):]
		if nl := strings.IndexByte(tail, '\n'); nl >= 0 {
			tail = tail[:nl]
		}
		if m := reMarkerTail.FindStringSubmatch(tail); m != nil {
			code, _ = strconv.Atoi(m[1])
			cwd = m[2]
		}
	} else if !t.capStarted {
		// Begin marker may still be buffered if nothing streamed; drop it.
		if i := strings.Index(out, t.capBegin); i >= 0 {
			out = out[i+len(t.capBegin):]
		}
	}
	if timedOut {
		code = -1
	}
	out = dropSentinelLines(out)
	out = strings.TrimRight(out, "\n")
	if t.sess != nil {
		t.sess.committed.WriteString(out)
		if out != "" {
			t.sess.committed.WriteString("\n")
		}
		if timedOut && !t.aborted {
			t.sess.committed.WriteString("[timeout after " + fmt.Sprintf("%d", t.cfg.Timeout) + "ms]\n")
		}
	}
	t.aborted = false
	ch := t.capDone
	t.capActive = false
	t.capStarted = false
	t.capDone = nil
	t.capMu.Unlock()

	t.renderDoc()
	if ch != nil {
		ch <- ExecResult{Stdout: out, Code: code, TimedOut: timedOut, Cwd: cwd}
	}
}

// sessHeader appends a "[ command ] timestamp" header to the session's output,
// preceded by a --- separator after the first unit. Called from the engine
// goroutine before each command runs.
func (t *tui) sessHeader(sess *runSession, cmd string) {
	ts := time.Now().Format("Mon Jan 02 15:04:05 2006")
	t.capMu.Lock()
	if sess.committed.Len() > 0 {
		sess.committed.WriteString("---\n")
	}
	sess.committed.WriteString("[ " + cmd + " ] " + ts + "\n")
	t.capMu.Unlock()
	t.app.QueueUpdateDraw(func() { t.renderDoc() })
}

// sessInfo appends a directive / status marker line to the session's output.
func (t *tui) sessInfo(sess *runSession, text string) {
	if text == "" {
		return
	}
	t.capMu.Lock()
	sess.committed.WriteString(text + "\n")
	t.capMu.Unlock()
	t.app.QueueUpdateDraw(func() { t.renderDoc() })
}

// renderDoc rebuilds the document with the session's output block (committed
// output plus any live, not-yet-finalized command output). Runs on the UI thread.
func (t *tui) renderDoc() {
	t.capMu.Lock()
	t.capScheduled = false
	if t.sess == nil {
		t.capMu.Unlock()
		return
	}
	full := t.sess.committed.String()
	if t.capActive && t.capStarted {
		live := t.capAcc.String()
		if i := strings.Index(live, t.capEnd); i >= 0 {
			live = live[:i] // marker (and its EC/PWD tail) seen — hide it entirely
		} else if len(live) > len(t.capEnd) {
			live = live[:len(live)-len(t.capEnd)] // withhold a partial end marker
		} else {
			live = ""
		}
		full += strings.TrimRight(live, "\n")
	}
	pre, post, row := t.sess.pre, t.sess.post, t.sess.row
	t.capMu.Unlock()

	full = strings.TrimRight(dropSentinelLines(full), "\n")
	if full == "" {
		// Nothing has been captured (yet): leave the document alone rather than
		// planting an empty ```output block, which is all a run that matches no
		// command would otherwise produce.
		t.applyDoc(pre, nil, post, row)
		return
	}
	t.applyDoc(pre, buildOutputBlock(full), post, row)
}

// editorChunk returns the active selection, or the line under the cursor.
func (t *tui) editorChunk() string {
	if sel, _, _ := t.editor.GetSelection(); strings.TrimSpace(sel) != "" {
		return sel
	}
	lines := strings.Split(t.editor.GetText(), "\n")
	_, _, row, _ := t.editor.GetCursor()
	if row >= 0 && row < len(lines) {
		return lines[row]
	}
	return ""
}

// askPrompt implements RunOptions.Prompt: it shows a modal input box and blocks
// the engine goroutine until the user answers (Enter) or cancels (Esc).
func (t *tui) askPrompt(msg string, secret bool) (string, bool) {
	type res struct {
		val string
		ok  bool
	}
	ch := make(chan res, 1)
	t.app.QueueUpdateDraw(func() {
		input := tview.NewInputField().SetLabel(msg + " ")
		if secret {
			input.SetMaskCharacter('*')
		}
		input.SetBorder(true).SetTitle(" prompt (Enter to submit, Esc to cancel) ")
		input.SetDoneFunc(func(key tcell.Key) {
			v := input.GetText()
			ok := key == tcell.KeyEnter
			t.closeOverlay()
			ch <- res{v, ok}
		})
		t.overlay = "prompt"
		t.pages.AddPage("prompt", t.modalWrap(input, 70, 3), true, true)
		t.app.SetFocus(input)
	})
	r := <-ch
	return r.val, r.ok
}

// askConfirm implements RunOptions.ConfirmRun: a modal yes/no gate for a command
// matching a dangerous pattern. Blocks the engine goroutine until answered.
func (t *tui) askConfirm(cmd, pattern string) bool {
	ch := make(chan bool, 1)
	t.app.QueueUpdateDraw(func() {
		modal := tview.NewModal().
			SetText("⚠ Dangerous command matched /" + pattern + "/:\n\n" + cmd + "\n\nRun it?").
			AddButtons([]string{"Cancel", "Run"}).
			SetDoneFunc(func(_ int, label string) {
				t.closeOverlay()
				ch <- label == "Run"
			})
		t.overlay = "confirm"
		t.pages.AddPage("confirm", modal, true, true)
		t.app.SetFocus(modal)
	})
	return <-ch
}

// applyDoc rebuilds the editor from pre + (optional) block + post, restores the
// cursor to the original row and keeps that line in view.
//
// SetText resets the cursor to the top and discards the line layout. We can't
// jump the cursor back with Select(byteOffset): a cold Select to a far offset
// mis-maps in tview until the layout is built. Incremental down-moves, however,
// build the layout one row at a time and land reliably — so we drive KeyDown to
// the target row, then anchor the viewport with SetOffset.
func (t *tui) applyDoc(pre, block, post []string, row int) {
	all := make([]string, 0, len(pre)+len(block)+len(post))
	all = append(all, pre...)
	all = append(all, block...)
	all = append(all, post...)
	t.editor.SetText(strings.Join(all, "\n"), false)

	ih := t.editor.InputHandler()
	noop := func(tview.Primitive) {}
	t.quiet = true // one cursor-moved callback per row would rescan the document
	for i := 0; i < row; i++ {
		ih(tcell.NewEventKey(tcell.KeyDown, 0, tcell.ModNone), noop)
	}
	t.quiet = false

	// Re-anchor the view so the executed line (and the output growing beneath
	// it) stays visible instead of snapping back to the top.
	top := row - 2
	if top < 0 {
		top = 0
	}
	t.editor.SetOffset(top, 0)
}

// doneMarker is prepended to the first line of a block once it has been run
// from the editor (F5). It makes run progress visible at a glance on the narrow
// TUI screen: marked lines are drawn in executedStyle (see markedEditor.Draw).
// Two leading spaces are used rather than a visible glyph like '* ' or a tab:
// a bullet alters how the line renders as Markdown and a leading tab makes it an
// indented code block, whereas two spaces leave the command text untouched. It
// is stripped again before a re-run so the underlying command still parses.
const doneMarker = "  "

// executedStyle colours lines that carry the doneMarker so executed steps stand
// out from pending ones.
var executedStyle = tcell.StyleDefault.Foreground(tcell.ColorLimeGreen).Bold(true)

// addDoneMarker flags line as executed (idempotent).
func addDoneMarker(line string) string {
	if strings.HasPrefix(line, doneMarker) {
		return line
	}
	return doneMarker + line
}

// stripDoneMarker removes a flag previously added by addDoneMarker.
func stripDoneMarker(line string) string {
	return strings.TrimPrefix(line, doneMarker)
}

// firstNonBlank returns the index of the first non-blank line in lines[from:to),
// or -1 if there is none. It is where the executed-flag goes / is cleared.
func firstNonBlank(lines []string, from, to int) int {
	if from < 0 {
		from = 0
	}
	if to > len(lines) {
		to = len(lines)
	}
	for i := from; i < to; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			return i
		}
	}
	return -1
}

// cleanCommandLine strips a Markdown list ("- ") or numbered ("1. ") prefix.
func cleanCommandLine(line string) string {
	norm := NormalizeIndent(line, DefaultIndentSpaces)
	if lc, ok := DetectListCommand(norm); ok {
		return lc.Body
	}
	if n, ok := DetectNumbered(line); ok {
		return n.Body
	}
	return line
}

// wrapCommand brackets cmd with printed begin/end markers so the runner can
// extract exactly this command's output from the live shell stream, and appends
// the command's exit code to the end marker (as "EC=<n>") so the engine can
// drive AND-chains and assert: status. The marker literals are split in the
// *typed* command (via adjacent quotes / concatenation) so the search tokens
// only ever appear in the shell's *output*, never in the echoed input line. cmd
// may span multiple lines (a fenced script): markers bracket the whole block and
// the exit code reflects its last command. Returns ok=false for shells we don't
// bracket (cmd.exe).
func wrapCommand(kind, cmd, id string) (wrapped, begin, end string, ok bool) {
	begin = "@@LC4RI_B_" + id + "@@"
	end = "@@LC4RI_E_" + id + "@@"
	switch kind {
	case "posix":
		// 'X''Y' are adjacent single-quoted strings → concatenated argument. The
		// end marker line carries the exit code and the shell's $PWD.
		b := "'@@LC4RI_B_''" + id + "@@'"
		e := "'@@LC4RI_E_''" + id + "@@'"
		wrapped = "printf '%s\\n' " + b + "\n" + cmd +
			"\n__lc4ri_ec=$? ; printf '%sEC=%s;PWD=%s\\n' " + e + " \"$__lc4ri_ec\" \"$PWD\""
		return wrapped, begin, end, true
	case "powershell":
		b := "('@@LC4RI_B_'+'" + id + "@@')"
		e := "('@@LC4RI_E_'+'" + id + "@@')"
		wrapped = "Write-Output " + b + "\n" + cmd +
			"\n$__lc4ri_ec = $(if ($LASTEXITCODE -ne $null) {$LASTEXITCODE} elseif ($?) {0} else {1})" +
			"; Write-Output (" + e + "+'EC='+$__lc4ri_ec+';PWD='+(Get-Location).Path)"
		return wrapped, begin, end, true
	default: // cmd.exe and anything unknown: don't attempt capture
		return "", begin, end, false
	}
}

// buildOutputBlock wraps captured text in a fenced ```output block, lengthening
// the fence if the payload contains a matching backtick run.
func buildOutputBlock(out string) []string {
	fence := "```"
	for strings.Contains(out, fence) {
		fence += "`"
	}
	block := []string{fence + "output"}
	block = append(block, strings.Split(out, "\n")...)
	block = append(block, fence)
	return block
}

// removeOutputBlockAt deletes a previously emitted ```output block that begins
// at (or just past blank lines after) index `at`, so re-running updates it in
// place. Returns the possibly-shortened lines and the index to insert at.
func removeOutputBlockAt(lines []string, at int) ([]string, int) {
	if at < 0 {
		at = 0
	}
	if at > len(lines) {
		at = len(lines)
	}
	j := at
	for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
		j++
	}
	if j >= len(lines) {
		return lines, at
	}
	m := reFenceOpen.FindStringSubmatch(lines[j])
	if m == nil {
		return lines, at
	}
	info := strings.TrimSpace(lines[j][len(m[1])+len(m[2]):])
	if fenceLang(info) != "output" {
		return lines, at
	}
	fb, found := CollectFencedBlock(lines, j)
	if !found {
		return lines, at
	}
	out := append(lines[:j:j], lines[j+fb.Consumed:]...)
	return out, j
}

// keyLabel returns the configured key string for action (as written in
// config.json / the built-in default), or "?" if the action is unknown.
func (t *tui) keyLabel(action string) string {
	if ks, ok := t.keys[action]; ok {
		return ks.label
	}
	return "?"
}

// cursorContext is the status bar's first line: what pressing the run key right
// now would do. It answers the question a newcomer actually has in front of the
// split screen — "which of these lines is about to run?" — at the cost of one
// document scan per cursor move.
func (t *tui) cursorContext() string {
	t.capMu.Lock()
	running := t.running
	t.capMu.Unlock()
	if running {
		return fmt.Sprintf(" [yellow]▶ running…[-] [grey]— output is streaming into the ```output block ([-]%s[grey]: cancel)[-]",
			t.keyLabel(actCancel))
	}
	if t.focusTerm {
		return fmt.Sprintf(" [lime]▶ terminal[-] [grey]— keys go to the shell ([-]%s[grey]: back to the runbook)[-]",
			t.keyLabel(actFocus))
	}
	lines := strings.Split(t.editor.GetText(), "\n")
	row := t.cursorRow()
	to := FindBlockBoundary(lines, row, DefaultIndentSpaces)
	step, ok := FirstStepIn(lines, row, to, DefaultIndentSpaces)
	if !ok {
		return " [yellow]▶ " + t.keyLabel(actRun) + ": nothing to run at the cursor[-] [grey]— " +
			t.keyLabel(actNextStep) + " jumps to the next step[-]"
	}
	kind := "runs"
	if step.Done {
		kind = "re-runs"
	}
	return fmt.Sprintf(" [aqua]▶ %s %s:[-] [white]%s[-] [grey]→ output to the ```output block[-]",
		t.keyLabel(actRun), kind, tview.Escape(truncateRunes(step.Text, 36)))
}

func (t *tui) refreshStatus() {
	if t.quiet {
		return
	}
	state := ""
	if t.dirty {
		state = "[yellow]*unsaved[-]  "
	}
	// Focus and the running indicator live on the context row, so the shortcut
	// row carries only the keys — it needs every column it can get.
	t.status.SetText(t.cursorContext() + "\n " + state + t.keyLine())
}

// keyLine is the status bar's second row: the shortcut reminder, which stays
// put even while the first row carries a transient message. The keys are
// ordered by how much a newcomer needs them, because on a narrow terminal the
// tail of the line is the part that gets clipped.
func (t *tui) keyLine() string {
	return fmt.Sprintf(
		"[grey]%s[-]:help [grey]%s[-]:run [grey]%s/%s[-]:step [grey]%s[-]:save [grey]%s[-]:switch [grey]%s[-]:run-all [grey]%s[-]:cancel [grey]%s[-]:preview [grey]%s/%s[-]:resize [grey]%s/%s/%s[-]:git-pull/push/settings [grey]%s[-]:quit",
		t.keyLabel(actHelp), t.keyLabel(actRun), t.keyLabel(actNextStep), t.keyLabel(actPrevStep),
		t.keyLabel(actSave), t.keyLabel(actFocus), t.keyLabel(actRunAll), t.keyLabel(actCancel),
		t.keyLabel(actPreview), t.keyLabel(actResizeShrink), t.keyLabel(actResizeGrow),
		t.keyLabel(actGitPull), t.keyLabel(actGitPush), t.keyLabel(actGitSettings), t.keyLabel(actQuit))
}

// flash writes a transient message to the status bar's first row (until the
// next refresh), keeping the shortcut reminder visible underneath.
func (t *tui) flash(msg string) {
	t.status.SetText(" " + msg + "\n " + t.keyLine())
}

// =========================================================================
// Help overlay.
// =========================================================================

// modalWrap centres p in a width × height box. The box shrinks to the screen
// when the terminal is smaller, so a dialog is never pushed off the left / top
// edge: the outer flex's draw callback runs before it lays out its items and
// clamps the fixed sizes to the space actually available.
func (t *tui) modalWrap(p tview.Primitive, width, height int) tview.Primitive {
	inner := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(nil, 0, 1, false).
		AddItem(p, height, 0, true).
		AddItem(nil, 0, 1, false)
	outer := tview.NewFlex().
		AddItem(nil, 0, 1, false).
		AddItem(inner, width, 0, true).
		AddItem(nil, 0, 1, false)
	outer.SetDrawFunc(func(_ tcell.Screen, x, y, w, h int) (int, int, int, int) {
		outer.ResizeItem(inner, min(width, w), 0)
		inner.ResizeItem(p, min(height, h), 0)
		return x, y, w, h
	})
	return outer
}

func (t *tui) closeOverlay() {
	if t.overlay == "" {
		return
	}
	t.pages.RemovePage(t.overlay)
	t.overlay = ""
	if t.focusTerm {
		t.app.SetFocus(t.term)
	} else {
		t.app.SetFocus(t.editor)
	}
}

// showPreview renders the document as read-only, styled Markdown covering the
// full screen. It is a snapshot of the buffer at the time F3 was pressed —
// editing is blocked while it is open. Esc or F3 again returns to the editor.
func (t *tui) showPreview() {
	if t.overlay != "" {
		return
	}
	preview := tview.NewTextView().SetDynamicColors(true).SetWrap(true)
	preview.SetBorder(true).SetTitle(" Markdown Preview — read only (Esc / F3 to return) ")
	preview.SetText(renderMarkdownPreview(t.editor.GetText()))
	t.overlay = "preview"
	t.pages.AddPage("preview", preview, true, true)
	t.app.SetFocus(preview)
}

func (t *tui) showHelp() {
	if t.overlay != "" {
		t.closeOverlay()
		return
	}
	help := tview.NewTextView().SetDynamicColors(true)
	help.SetBorder(true).SetTitle(" Keyboard Shortcuts (Esc / " + t.keyLabel(actHelp) + " to close) ")
	tmpl := `
  [aqua::b]How it works[-:-:-]
    ① the [white]runbook[-] (top) holds your steps — put the cursor on one
       and press [yellow]%RUN%[-]
    ② the step runs in the [white]terminal[-] (bottom), a real shell
    ③ its output is written back into the runbook as an
       ` + "```output" + ` block, right under the step
    Only [white]- command[-], [white]1. command[-] and ` + "```bash" + ` blocks are steps;
    everything else is documentation. [yellow]%NEXTSTEP%[-] jumps to the next one.

  [aqua::b]Layout[-:-:-]
    [yellow]%FOCUS%[-]           switch focus: editor ⇄ terminal
    [yellow]%SHRINK% / %GROW%[-]      shrink / grow the terminal pane
                  (Ctrl-↑/↓ also works where the terminal allows it)
    [yellow]mouse click[-]  focus a pane

  [aqua::b]Editor (top)[-:-:-]
    always editable — type Markdown freely
    [yellow]Shift[-]+cursor / [yellow]Shift[-]+click  select a range of text;
                  Ctrl-Q copies it, Ctrl-X cuts it, Ctrl-V pastes over it
    [yellow]%SAVE%[-]       save to file (any time)
    [yellow]%RUN%[-] / [yellow]Ctrl-R[-]  run the block from the cursor to the next
                  boundary (blank line / *** / output block); all
                  commands and directives (write:, prompt:, assert:,
                  [retry], [parallel], include:, git: push, # env:,
                  1. vars, ` + "```bash / ```yaml" + ` blocks) run in order, their
                  output streaming back as a ` + "```output" + ` block.
                  The block's first line is flagged with two leading
                  spaces and drawn [green]green[-] once run, so you can see
                  how far you've executed; it is cleared automatically
                  if you re-run that block.
                  ([yellow]Ctrl-Enter[-] also runs, on terminals that
                  report the modifier — iTerm2 / kitty / …)
                  When the run finishes the cursor stays on the block
                  that ran, so its output can be checked before you
                  move on with [yellow]%NEXTSTEP%[-].
    [yellow]%NEXTSTEP%[-] / [yellow]%PREVSTEP%[-]  jump to the next / previous runnable step
                  (editor only — the shell keeps these keys)
    [yellow]%RUNALL%[-]           run the whole document top to bottom, output
                  appended as one ` + "```output" + ` block at the end
    [yellow]%CANCEL%[-]           cancel the running block (stops the chain /
                  retries and interrupts the current command)
    (Tab inserts a tab / triggers indentation as usual)
    [yellow]%PREVIEW%[-]           preview the document as rendered Markdown,
                  full-screen and read-only (headings, bold/italic,
                  lists, quotes and code fences are styled); [yellow]Esc[-]
                  or [yellow]%PREVIEW%[-] again returns to the editor

  [aqua::b]Terminal (bottom)[-:-:-]
    a real OS shell — works like any terminal when focused
    keys (incl. Ctrl-C) go to the shell; type 'exit' to quit

  [aqua::b]Git[-:-:-]
    [yellow]%GITPULL%[-]           pull: check out the configured branch and pull it
                  (the runbook is reloaded if it changed and is saved)
    [yellow]%GITPUSH%[-]          push: save, then add -A / commit / push to a new
                  branch named by the template ({repo}-{date}-{time})
    [white]- git: push[-]  the same as %GITPUSH%, written as a runbook step: runs
                  when %RUN% / %RUNALL% reaches it, committing the output so far
    [yellow]%GITSET%[-]       git settings: repository, branch, PAT / GitHub App
                  (also via GO_LC4RI_GIT_* variables or config.json)

  [aqua::b]Application[-:-:-]
    [yellow]%HELP%[-]           this help
    [yellow]%PREVIEW%[-]           Markdown preview (see Editor section)
    [yellow]%QUIT%[-]          quit

  Reassign any of these (except Ctrl-R / Ctrl-Enter, which are fixed run
  aliases) via "keybindings" in ~/.go-lc4ri/config.json.
`
	replacer := strings.NewReplacer(
		"%FOCUS%", t.keyLabel(actFocus),
		"%SHRINK%", t.keyLabel(actResizeShrink),
		"%GROW%", t.keyLabel(actResizeGrow),
		"%SAVE%", t.keyLabel(actSave),
		"%RUN%", t.keyLabel(actRun),
		"%RUNALL%", t.keyLabel(actRunAll),
		"%CANCEL%", t.keyLabel(actCancel),
		"%PREVIEW%", t.keyLabel(actPreview),
		"%HELP%", t.keyLabel(actHelp),
		"%QUIT%", t.keyLabel(actQuit),
		"%NEXTSTEP%", t.keyLabel(actNextStep),
		"%PREVSTEP%", t.keyLabel(actPrevStep),
		"%GITPULL%", t.keyLabel(actGitPull),
		"%GITPUSH%", t.keyLabel(actGitPush),
		"%GITSET%", t.keyLabel(actGitSettings),
	)
	help.SetText(replacer.Replace(tmpl))
	t.overlay = "help"
	t.pages.AddPage("help", t.modalWrap(help, 68, 48), true, true)
	t.app.SetFocus(help)
}
