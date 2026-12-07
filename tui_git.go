package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"
)

// Git integration for the TUI: the gitPull key pulls the configured branch,
// the gitPush key commits everything to a freshly named branch and pushes it,
// and the gitSettings key opens a form that changes the git settings for the
// running session (and optionally saves them to config.json). A "- git: push"
// step in the runbook does what the gitPush key does, from inside a run. The
// operations themselves live in gitops.go and run on a background goroutine,
// so a slow network never freezes the editor.

// initGit computes the effective git settings once: config.json, overlaid by
// the GO_LC4RI_GIT_* environment. The in-app form overrides both later.
func (t *tui) initGit() {
	if t.gitInit {
		return
	}
	t.gitInit = true
	t.gitFile = t.cfg.Git
	t.git, t.gitEnv = applyGitEnv(t.cfg.Git, os.Getenv)
	if t.gitAuth == nil {
		t.gitAuth = newGitAuth()
	}
}

// beginGit claims the single git slot. It refuses while a runbook run is in
// progress (a pull could rewrite the document under the run; a push would
// commit a half-written output block) or while another git operation runs.
func (t *tui) beginGit() bool {
	t.capMu.Lock()
	running, busy := t.running, t.gitBusy
	if !running && !busy {
		t.gitBusy = true
	}
	t.capMu.Unlock()
	switch {
	case running:
		t.flash("[yellow]a runbook run is in progress — wait for it (or cancel it) before using git[-]")
		return false
	case busy:
		t.flash("[yellow]a git operation is already running…[-]")
		return false
	}
	return true
}

func (t *tui) endGit() {
	t.capMu.Lock()
	t.gitBusy = false
	t.capMu.Unlock()
}

// gitRunning reports whether a git operation is in flight.
func (t *tui) gitRunning() bool {
	t.capMu.Lock()
	defer t.capMu.Unlock()
	return t.gitBusy
}

// gitPull pulls the configured branch into the configured repository and
// reloads the runbook if the pull changed it on disk.
func (t *tui) gitPull() {
	t.initGit()
	if err := t.git.validate(); err != nil {
		t.showGitError("git pull", err)
		return
	}
	if !t.beginGit() {
		return
	}
	op := newGitOp(t.git, t.dir, t.file, t.gitAuth)
	t.flash("[yellow]git: pulling " + tview.Escape(t.gitTargetHint()) + " …[-]")
	go func() {
		res, err := op.pull()
		t.app.QueueUpdateDraw(func() {
			t.endGit()
			if err != nil {
				t.showGitError("git pull", err)
				return
			}
			t.flashGitResult(res, t.reloadAfterPull())
		})
	}()
}

// gitPush saves the runbook, then commits every change in the repository on a
// newly generated branch and pushes that branch.
func (t *tui) gitPush() {
	t.initGit()
	if err := t.git.validate(); err != nil {
		t.showGitError("git push", err)
		return
	}
	if !t.beginGit() {
		return
	}
	if t.dirty {
		t.save()
		if t.dirty { // save failed; its message is on the status bar
			t.endGit()
			return
		}
	}
	op := newGitOp(t.git, t.dir, t.file, t.gitAuth)
	t.flash("[yellow]git: add / commit / push to " + tview.Escape(t.gitTargetHint()) + " …[-]")
	go func() {
		res, err := op.commitAndPush()
		t.app.QueueUpdateDraw(func() {
			t.endGit()
			if errors.Is(err, errNothingToCommit) {
				t.flash("[yellow]git: nothing to commit — the working tree is clean[-]")
				return
			}
			if err != nil {
				t.showGitError("git push", err)
				return
			}
			t.flashGitResult(res, "")
		})
	}()
}

// claimGitForRun claims the git slot for a "- git: push" step. Unlike
// beginGit it does not refuse because a run is in progress — the step is part
// of that run — only because another git operation is already in flight.
func (t *tui) claimGitForRun() bool {
	t.capMu.Lock()
	defer t.capMu.Unlock()
	if t.gitBusy {
		return false
	}
	t.gitBusy = true
	return true
}

// gitPushFromRun implements RunOptions.GitPush for the "- git: push" directive:
// what the gitPush key does — save the runbook if it has unsaved edits, then
// commit everything on a newly generated branch and push it — started by the
// engine in the middle of an F5 / F9 run. The saved runbook therefore carries
// the ```output block captured up to this step.
//
// It is called on the engine goroutine. The settings and the buffer belong to
// the UI thread, so that part is queued there; the queue is FIFO, so every
// output line the run produced before this step is already in the buffer when
// it is saved. The git commands themselves then run here, blocking the run
// (not the editor) until they finish. Failures go into the output block and
// the status bar rather than the error panel, which would take focus mid-run.
func (t *tui) gitPushFromRun() (string, error) {
	type prepared struct {
		op  *gitOp
		err error
	}
	ch := make(chan prepared, 1)
	t.app.QueueUpdateDraw(func() {
		t.initGit()
		if err := t.git.validate(); err != nil {
			ch <- prepared{err: err}
			return
		}
		if !t.claimGitForRun() {
			ch <- prepared{err: errors.New("another git operation is already running")}
			return
		}
		t.renderDoc()
		if t.dirty {
			if err := t.writeDoc(); err != nil {
				t.endGit()
				ch <- prepared{err: fmt.Errorf("saving the runbook: %v", err)}
				return
			}
		}
		t.flash("[yellow]git: add / commit / push to " + tview.Escape(t.gitTargetHint()) + " …[-]")
		ch <- prepared{op: newGitOp(t.git, t.dir, t.file, t.gitAuth)}
	})
	p := <-ch
	if p.err != nil {
		return "", p.err
	}

	res, err := p.op.commitAndPush()
	t.app.QueueUpdateDraw(func() {
		t.endGit()
		switch {
		case errors.Is(err, errNothingToCommit):
			t.flash("[yellow]git: nothing to commit — the working tree is clean[-]")
		case err != nil:
			t.flash("[red]git push failed — see the ```output block[-]")
		default:
			t.flashGitResult(res, "")
		}
	})
	if err != nil {
		return "", err
	}
	return res.line(), nil
}

// gitTargetHint names the remote an operation talks to, for progress messages.
func (t *tui) gitTargetHint() string {
	g := t.git.withDefaults()
	if strings.TrimSpace(g.URL) != "" {
		return redactURL(g.URL)
	}
	return g.Remote
}

// flashGitResult puts a finished operation's summary (and any notes) on the
// status bar.
func (t *tui) flashGitResult(res gitResult, extra string) {
	msg := "[green]git: " + tview.Escape(res.Summary) + "[-]"
	if extra != "" {
		msg += " [yellow]" + tview.Escape(extra) + "[-]"
	}
	for _, n := range res.Notes {
		msg += " [grey](" + tview.Escape(n) + ")[-]"
	}
	t.flash(msg)
}

// reloadAfterPull brings the editor in line with a runbook the pull changed on
// disk. Unsaved edits are never discarded: if the buffer is dirty it is kept
// and the returned remark says so.
func (t *tui) reloadAfterPull() string {
	data, err := os.ReadFile(t.file)
	if err != nil {
		if os.IsNotExist(err) {
			return "(the open runbook does not exist on this branch; the buffer was kept)"
		}
		return ""
	}
	disk := strings.ReplaceAll(string(data), "\r\n", "\n")
	if disk == t.editor.GetText() {
		return ""
	}
	if t.dirty {
		return "(the runbook changed on disk; your unsaved edits were kept — saving will overwrite the pulled version)"
	}
	lines := strings.Split(disk, "\n")
	row := t.cursorRow()
	if row >= len(lines) {
		row = len(lines) - 1
	}
	t.applyDoc(lines, nil, nil, row)
	t.dirty = false // applyDoc's SetText marks the buffer changed; it matches the disk
	t.editor.SetTitle(t.docTitle())
	return "(runbook reloaded)"
}

// showGitError shows a failed operation's explanation (git's own message,
// secrets redacted) in a dismissable panel.
func (t *tui) showGitError(title string, err error) {
	if t.overlay != "" {
		t.closeOverlay()
	}
	text := strings.TrimSpace(err.Error())
	view := tview.NewTextView().SetWrap(true).SetText(text)
	view.SetBorder(true).SetTitle(" " + title + " failed (Esc / Enter to close) ").
		SetTitleColor(tcell.ColorRed).SetBorderColor(tcell.ColorRed)
	height := strings.Count(text, "\n") + 1 + len(text)/80 + 2
	if height < 5 {
		height = 5
	}
	if height > 20 {
		height = 20
	}
	t.overlay = "gitresult"
	t.pages.AddPage("gitresult", t.modalWrap(view, 90, height), true, true)
	t.app.SetFocus(view)
}

// showGitSettings opens the in-app git settings form. Apply changes the
// settings for this session; Save additionally writes them to config.json
// (without copying values that only come from environment variables).
func (t *tui) showGitSettings() {
	t.initGit()
	if t.overlay != "" {
		return
	}
	draft := t.git
	form := tview.NewForm().SetItemPadding(0)
	// The first row is a read-only note: usage hints, or why Apply was refused.
	form.AddTextView("", "", 0, 3, true, false)
	note := form.GetFormItem(0).(*tview.TextView)
	setNote := func(msg string) { note.SetText(msg) }
	setNote("[grey]Placeholders: {repo} {branch} {date} {time} {user} {file} · empty = default · " +
		"values from GO_LC4RI_* variables are used but never saved[-]")

	for _, s := range gitSettings {
		if s.label == "" {
			continue
		}
		p := s.ptr(&draft)
		switch {
		case s.options != nil:
			idx := 0
			for i, o := range s.options {
				if o == *p {
					idx = i
				}
			}
			*p = s.options[idx]
			form.AddDropDown(s.label, s.options, idx, func(opt string, _ int) { *p = opt })
		case s.secret:
			form.AddPasswordField(s.label, *p, 0, '*', func(v string) { *p = v })
		default:
			form.AddInputField(s.label, *p, 0, nil, func(v string) { *p = v })
		}
	}
	apply := func(save bool) {
		if err := t.applyGitSettings(draft, save); err != nil {
			setNote("[red]" + tview.Escape(err.Error()) + "[-]")
			return
		}
		t.closeOverlay()
		if save {
			t.flash("[green]git settings applied and saved to " + tview.Escape(configPath()) + "[-]")
		} else {
			t.flash("[green]git settings applied for this session[-]")
		}
	}
	form.AddButton("Apply", func() { apply(false) })
	form.AddButton("Save", func() { apply(true) })
	form.AddButton("Cancel", t.closeOverlay)
	form.SetCancelFunc(t.closeOverlay)
	form.SetBorder(true).SetTitle(" Git settings — Apply: this session · Save: also config.json · Esc: cancel ")

	t.overlay = "gitsettings"
	t.pages.AddPage("gitsettings", t.modalWrap(form, 96, 24), true, true)
	t.app.SetFocus(form)
}

// applyGitSettings validates draft and makes it the session's git settings;
// with save it also writes it to config.json.
func (t *tui) applyGitSettings(draft GitConfig, save bool) error {
	if err := draft.validate(); err != nil {
		return err
	}
	if save {
		persist := gitConfigForSave(draft, t.gitFile, t.gitEnv)
		if err := saveGitConfigFile(configPath(), persist); err != nil {
			return fmt.Errorf("saving: %v", err)
		}
		t.gitFile = persist
	}
	t.git = draft
	return nil
}
