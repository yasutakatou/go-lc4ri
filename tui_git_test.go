package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// newGitTUI starts the TUI on <dir>/runbook.md with an isolated HOME and git
// environment. cfgGit, if non-nil, is applied to the config before build (so
// it plays the part of config.json's "git" section).
func newGitTUI(t *testing.T, dir string, cfgGit func(*GitConfig)) *tui {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("posix-only TUI test")
	}
	f := filepath.Join(dir, "runbook.md")
	data, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}

	app := tview.NewApplication()
	sc := tcell.NewSimulationScreen("UTF-8")
	if err := sc.Init(); err != nil {
		t.Fatal(err)
	}
	sc.SetSize(140, 45)
	app.SetScreen(sc)

	cfg := LoadConfig()
	if cfgGit != nil {
		cfgGit(&cfg.Git)
	}
	tu := &tui{app: app, file: f, cfg: cfg, dir: dir, termWeight: 4}
	if err := tu.build(string(data)); err != nil {
		t.Fatalf("build: %v", err)
	}
	go func() { _ = app.Run() }()
	t.Cleanup(func() {
		app.Stop()
		tu.term.Close()
	})
	time.Sleep(300 * time.Millisecond)
	return tu
}

// waitGit waits for the in-flight git operation and its UI update to finish.
func waitGit(t *testing.T, tu *tui) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for tu.gitRunning() {
		if time.Now().After(deadline) {
			t.Fatal("git operation did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	onMain(tu.app, func() {}) // the result callback has run
}

func statusText(tu *tui) string {
	var s string
	onMain(tu.app, func() { s = tu.status.GetText(true) })
	return s
}

func press(tu *tui, key tcell.Key, r rune, mod tcell.ModMask) {
	onMain(tu.app, func() { tu.onKey(tcell.NewEventKey(key, r, mod)) })
}

func TestTUIGitPushSavesAndPushesToAGeneratedBranch(t *testing.T) {
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	tu := newGitTUI(t, f.work, func(g *GitConfig) { g.Branch = "main" })

	edited := "# Runbook\n- echo edited in the TUI\n"
	onMain(tu.app, func() { tu.editor.SetText(edited, false) })
	if !tu.dirty {
		t.Fatal("editor not dirty after an edit")
	}
	press(tu, tcell.KeyF12, 0, tcell.ModNone) // default gitPush key
	waitGit(t, tu)

	if got := readFile(t, filepath.Join(f.work, "runbook.md")); got != edited {
		t.Errorf("runbook not saved before the commit: %q", got)
	}
	if tu.dirty {
		t.Error("buffer still dirty after push")
	}
	st := statusText(tu)
	if !strings.Contains(st, "pushed") || !strings.Contains(st, "runbooks-") {
		t.Fatalf("status = %q, want the pushed branch", st)
	}
	branches := tgit(t, f.bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/runbooks-*")
	if strings.Count(branches, "\n") != 0 || !strings.HasPrefix(branches, "runbooks-") {
		t.Fatalf("remote branches = %q, want exactly one runbooks-<date>-<time>", branches)
	}
	if got := tgit(t, f.bare, "show", branches+":runbook.md"); got+"\n" != edited {
		t.Errorf("pushed runbook = %q", got)
	}
	if got := tgit(t, f.bare, "show", "main:runbook.md"); strings.Contains(got, "edited") {
		t.Error("remote main was modified")
	}

	// Pushing again with nothing new says so.
	press(tu, tcell.KeyF12, 0, tcell.ModNone)
	waitGit(t, tu)
	if st := statusText(tu); !strings.Contains(st, "nothing to commit") {
		t.Errorf("status = %q, want nothing to commit", st)
	}
}

func TestTUIGitPullReloadsTheRunbook(t *testing.T) {
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	tu := newGitTUI(t, f.work, func(g *GitConfig) { g.Branch = "main" })

	f.pushUpstream(t, "main", "# Runbook\n- echo pulled-v2\n")
	press(tu, tcell.KeyF4, 0, tcell.ModNone) // default gitPull key
	waitGit(t, tu)

	var text string
	onMain(tu.app, func() { text = tu.editor.GetText() })
	if !strings.Contains(text, "pulled-v2") {
		t.Fatalf("editor not reloaded after pull: %q", text)
	}
	if tu.dirty {
		t.Error("a reloaded buffer is marked unsaved")
	}
	if st := statusText(tu); !strings.Contains(st, "pulled") || !strings.Contains(st, "reloaded") {
		t.Errorf("status = %q", st)
	}

	// With unsaved edits the buffer is kept, and the user is told.
	f.pushUpstream(t, "main", "# Runbook\n- echo pulled-v3\n")
	onMain(tu.app, func() { tu.editor.SetText("my unsaved work\n", false) })
	press(tu, tcell.KeyF4, 0, tcell.ModNone)
	waitGit(t, tu)
	onMain(tu.app, func() { text = tu.editor.GetText() })
	if text != "my unsaved work\n" {
		t.Errorf("unsaved edits were replaced: %q", text)
	}
	if st := statusText(tu); !strings.Contains(st, "unsaved edits were kept") {
		t.Errorf("status = %q, want the kept-edits warning", st)
	}
}

func TestTUIGitErrorPanel(t *testing.T) {
	requireGit(t)
	isolateHome(t)
	clearGitEnv(t)
	dir := t.TempDir() // not a repository
	writeFile(t, filepath.Join(dir, "runbook.md"), "# R\n")
	tu := newGitTUI(t, dir, nil)

	press(tu, tcell.KeyF4, 0, tcell.ModNone)
	waitGit(t, tu)
	if tu.overlay != "gitresult" {
		t.Fatalf("overlay = %q, want the git error panel", tu.overlay)
	}
	press(tu, tcell.KeyEsc, 0, tcell.ModNone)
	if tu.overlay != "" {
		t.Errorf("Esc left overlay %q open", tu.overlay)
	}
}

func TestTUIGitRefusedDuringARun(t *testing.T) {
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	tu := newGitTUI(t, f.work, nil)

	tu.capMu.Lock()
	tu.running = true
	tu.capMu.Unlock()
	press(tu, tcell.KeyF12, 0, tcell.ModNone)
	if tu.gitRunning() {
		t.Error("a git operation started during a run")
	}
	if st := statusText(tu); !strings.Contains(st, "run is in progress") {
		t.Errorf("status = %q", st)
	}
	tu.capMu.Lock()
	tu.running = false
	tu.capMu.Unlock()
}

// gitSettingsForm digs the Form out of the settings overlay.
func gitSettingsForm(t *testing.T, tu *tui) *tview.Form {
	t.Helper()
	name, page := tu.pages.GetFrontPage()
	if name != "gitsettings" {
		t.Fatalf("front page = %q, want gitsettings", name)
	}
	outer := page.(*tview.Flex)
	inner := outer.GetItem(1).(*tview.Flex)
	return inner.GetItem(1).(*tview.Form)
}

func pressButton(tu *tui, form *tview.Form, label string) {
	onMain(tu.app, func() {
		b := form.GetButton(form.GetButtonIndex(label))
		b.InputHandler()(tcell.NewEventKey(tcell.KeyEnter, 0, tcell.ModNone), func(tview.Primitive) {})
	})
}

func setField(tu *tui, form *tview.Form, label, value string) {
	onMain(tu.app, func() {
		form.GetFormItemByLabel(label).(*tview.InputField).SetText(value)
	})
}

func TestTUIGitSettingsFormAppliesForTheSession(t *testing.T) {
	requireGit(t)
	cfgPath := isolateHome(t)
	clearGitEnv(t)
	t.Setenv("GO_LC4RI_GIT_REMOTE", "upstream")
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "runbook.md"), "# R\n")
	tu := newGitTUI(t, dir, func(g *GitConfig) { g.Branch = "from-file" })

	// File < environment at start-up.
	if tu.git.Branch != "from-file" || tu.git.Remote != "upstream" {
		t.Fatalf("start-up settings = %+v", tu.git)
	}

	press(tu, tcell.KeyCtrlG, 0, tcell.ModCtrl) // default gitSettings key
	if tu.overlay != "gitsettings" {
		t.Fatalf("overlay = %q, want gitsettings", tu.overlay)
	}
	form := gitSettingsForm(t, tu)
	setField(tu, form, "Pull branch", "release")
	setField(tu, form, "Push branch template", "ops/{user}/{date}")
	setField(tu, form, "Personal access token", "ghp_fromTheForm")
	pressButton(tu, form, "Apply")

	if tu.overlay != "" {
		t.Errorf("overlay %q still open after Apply", tu.overlay)
	}
	if tu.git.Branch != "release" || tu.git.PushBranchTemplate != "ops/{user}/{date}" || tu.git.Auth.Token != "ghp_fromTheForm" {
		t.Errorf("form values not applied: %+v", tu.git)
	}
	if tu.git.Remote != "upstream" {
		t.Errorf("untouched environment value lost: remote = %q", tu.git.Remote)
	}
	// Apply alone never writes the file.
	if strings.Contains(readFile(t, cfgPath), "ghp_fromTheForm") {
		t.Error("Apply wrote to config.json")
	}

	// Cancel discards edits.
	press(tu, tcell.KeyCtrlG, 0, tcell.ModCtrl)
	form = gitSettingsForm(t, tu)
	setField(tu, form, "Pull branch", "discarded")
	pressButton(tu, form, "Cancel")
	if tu.git.Branch != "release" {
		t.Errorf("Cancel applied the edit: branch = %q", tu.git.Branch)
	}
}

func TestTUIGitSettingsFormSaveAndValidation(t *testing.T) {
	requireGit(t)
	cfgPath := isolateHome(t)
	clearGitEnv(t)
	t.Setenv("GO_LC4RI_GIT_TOKEN", "ghp_fromTheEnvironment")
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "runbook.md"), "# R\n")
	tu := newGitTUI(t, dir, nil)

	press(tu, tcell.KeyCtrlG, 0, tcell.ModCtrl)
	form := gitSettingsForm(t, tu)
	setField(tu, form, "Pull branch", "develop")
	setField(tu, form, "Repository (local path)", "~/src/runbooks")
	pressButton(tu, form, "Save")
	if tu.overlay != "" {
		t.Fatalf("overlay %q still open after Save", tu.overlay)
	}
	saved := LoadConfig().Git
	if saved.Branch != "develop" || saved.Repository != "~/src/runbooks" {
		t.Errorf("saved git section = %+v", saved)
	}
	if text := readFile(t, cfgPath); strings.Contains(text, "ghp_fromTheEnvironment") {
		t.Errorf("an environment-only token was written to config.json:\n%s", text)
	}
	if tu.git.Auth.Token != "ghp_fromTheEnvironment" {
		t.Errorf("session lost the environment token")
	}

	// An invalid combination is refused with the reason, and the form stays open.
	press(tu, tcell.KeyCtrlG, 0, tcell.ModCtrl)
	form = gitSettingsForm(t, tu)
	onMain(tu.app, func() {
		form.GetFormItemByLabel("Auth method").(*tview.DropDown).SetCurrentOption(2) // "pat"
		form.GetFormItemByLabel("Personal access token").(*tview.InputField).SetText("")
	})
	pressButton(tu, form, "Apply")
	if tu.overlay != "gitsettings" {
		t.Fatalf("invalid settings closed the form (overlay %q)", tu.overlay)
	}
	var note string
	onMain(tu.app, func() { note = form.GetFormItem(0).(*tview.TextView).GetText(true) })
	if !strings.Contains(note, "no personal access token") {
		t.Errorf("form note = %q, want the validation error", note)
	}
	if tu.git.Auth.Method == "pat" {
		t.Error("invalid settings were applied")
	}
}

func TestTUIHelpAndStatusMentionGitKeys(t *testing.T) {
	requireGit(t)
	isolateHome(t)
	clearGitEnv(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "runbook.md"), "# R\n")
	tu := newGitTUI(t, dir, nil)

	if line := tu.keyLine(); !strings.Contains(line, "F4/F12/Ctrl-G") {
		t.Errorf("status key line lacks the git keys: %q", line)
	}
	press(tu, tcell.KeyF1, 0, tcell.ModNone)
	var help string
	onMain(tu.app, func() {
		_, page := tu.pages.GetFrontPage()
		help = page.(*tview.Flex).GetItem(1).(*tview.Flex).GetItem(1).(*tview.TextView).GetText(true)
	})
	for _, want := range []string{"Git", "F4", "F12", "Ctrl-G", "GO_LC4RI_GIT_"} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}
