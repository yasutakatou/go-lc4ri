package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Tests for the "- git: push" directive: a runbook step that does what the
// TUI's gitPush key (F12) does — save, git add -A, commit on a newly generated
// branch and push it — when a run reaches it.

// --- parsing -----------------------------------------------------------------

func TestIsGitPushDirective(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{"git: push", true},
		{"GIT: Push", true},
		{"git:push", true},
		{"git:   push  ", true},
		{"  git: push", true},
		{"git push", false}, // an ordinary shell command, run as such
		{"git: pull", false},
		{"git: push origin main", false},
		{"echo git: push", false},
		{"git:", false},
	}
	for _, c := range cases {
		if got := IsGitPushDirective(c.body); got != c.want {
			t.Errorf("IsGitPushDirective(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}

func TestRunnableStepsIncludeGitPush(t *testing.T) {
	steps := RunnableSteps([]string{"# Deploy", "- git: push", "  - git: push"}, DefaultIndentSpaces)
	if len(steps) != 2 {
		t.Fatalf("steps = %+v, want both git: push lines", steps)
	}
	for _, s := range steps {
		if s.Kind != StepList || s.Text != "git: push" {
			t.Errorf("step = %+v, want a list step named \"git: push\"", s)
		}
	}
}

func TestGitResultLine(t *testing.T) {
	r := gitResult{Summary: "pushed abc1234 to origin as rb-1 (from main)", Notes: []string{"note one", "note two"}}
	want := "pushed abc1234 to origin as rb-1 (from main) (note one) (note two)"
	if got := r.line(); got != want {
		t.Errorf("line() = %q, want %q", got, want)
	}
}

// --- engine ------------------------------------------------------------------

// pushRecorder drives the engine without a real shell or repository: "false"
// fails, any other command succeeds, and GitPush answers with result / err.
// Every command and push is recorded in the order it happened.
type pushRecorder struct {
	result string
	err    error
	events []string // "exec:<cmd>" and "push"
	heads  []string // OnCommand headers
	infos  []string
	output strings.Builder
}

func (r *pushRecorder) opts() RunOptions {
	return RunOptions{
		ExecCommand: func(cmd string) ExecResult {
			r.events = append(r.events, "exec:"+cmd)
			if cmd == "false" {
				return ExecResult{Code: 1}
			}
			return ExecResult{Stdout: cmd + "\n"}
		},
		OnCommand: func(cmd string) { r.heads = append(r.heads, cmd) },
		OnOutput:  func(s string) { r.output.WriteString(s) },
		OnInfo:    func(s string) { r.infos = append(r.infos, s) },
		GitPush: func() (string, error) {
			r.events = append(r.events, "push")
			return r.result, r.err
		},
	}
}

func (r *pushRecorder) pushes() int {
	n := 0
	for _, e := range r.events {
		if e == "push" {
			n++
		}
	}
	return n
}

func (r *pushRecorder) infoContains(s string) bool {
	for _, i := range r.infos {
		if strings.Contains(i, s) {
			return true
		}
	}
	return false
}

func TestGitPushDirectiveRunsInDocumentOrder(t *testing.T) {
	r := &pushRecorder{result: "pushed abc1234 to origin as runbooks-1 (from main)"}
	eng := NewEngine(DefaultConfig(), t.TempDir())
	lines := []string{
		"- echo before",
		"- git: push",
		"  - echo after",
	}
	res := eng.RunWith(lines, 0, false, r.opts())

	want := []string{"exec:echo before", "push", "exec:echo after"}
	if strings.Join(r.events, "|") != strings.Join(want, "|") {
		t.Fatalf("events = %q, want %q", r.events, want)
	}
	if res.Failures != 0 || !res.RanAny {
		t.Errorf("result = %+v, want no failures and RanAny", res)
	}
	if !r.infoContains("[git: pushed abc1234 to origin as runbooks-1 (from main)]") {
		t.Errorf("infos = %q, want the push summary", r.infos)
	}
	if len(r.heads) != 3 || r.heads[1] != "git: push" {
		t.Errorf("headers = %q, want the push announced like a command", r.heads)
	}
	var entry *ReportEntry
	for i := range eng.Entries {
		if eng.Entries[i].Command == "git: push" {
			entry = &eng.Entries[i]
		}
	}
	if entry == nil || !entry.OK || entry.Code != 0 {
		t.Errorf("report entry = %+v, want a successful \"git: push\" entry", entry)
	}
}

func TestGitPushDirectiveFailureBreaksTheChain(t *testing.T) {
	r := &pushRecorder{err: errors.New("git push -u origin HEAD:refs/heads/x: network down")}
	eng := NewEngine(DefaultConfig(), t.TempDir())
	lines := []string{
		"- git: push",
		"  - echo only-after-a-push",
		"- echo top-level-still-runs",
	}
	res := eng.RunWith(lines, 0, false, r.opts())

	if res.Failures != 1 {
		t.Errorf("failures = %d, want 1", res.Failures)
	}
	for _, e := range r.events {
		if e == "exec:echo only-after-a-push" {
			t.Error("a child of the failed push ran")
		}
	}
	if r.events[len(r.events)-1] != "exec:echo top-level-still-runs" {
		t.Errorf("events = %q, want the next top-level step to run", r.events)
	}
	if !r.infoContains("[git push failed: git push -u origin HEAD:refs/heads/x: network down]") {
		t.Errorf("infos = %q, want git's explanation", r.infos)
	}
	last := eng.Entries[0]
	if last.Command != "git: push" || last.OK || last.Code != 1 {
		t.Errorf("report entry = %+v, want a failed \"git: push\" entry", last)
	}
}

func TestGitPushDirectiveNothingToCommitIsNotAFailure(t *testing.T) {
	r := &pushRecorder{err: errNothingToCommit}
	eng := NewEngine(DefaultConfig(), t.TempDir())
	res := eng.RunWith([]string{"- git: push", "  - echo chained"}, 0, false, r.opts())

	if res.Failures != 0 {
		t.Errorf("failures = %d, want 0 for a clean working tree", res.Failures)
	}
	if r.events[len(r.events)-1] != "exec:echo chained" {
		t.Errorf("events = %q, want the chain to continue", r.events)
	}
	if !r.infoContains("nothing to commit") {
		t.Errorf("infos = %q, want the nothing-to-commit note", r.infos)
	}
}

func TestGitPushDirectiveSkippedWhenItsParentFails(t *testing.T) {
	r := &pushRecorder{result: "pushed"}
	eng := NewEngine(DefaultConfig(), t.TempDir())
	res := eng.RunWith([]string{"- false", "  - git: push"}, 0, false, r.opts())

	if r.pushes() != 0 {
		t.Error("pushed although the parent step failed")
	}
	if res.Failures != 1 {
		t.Errorf("failures = %d, want 1 (the parent)", res.Failures)
	}
}

func TestGitPushDirectiveDryRunDoesNotPush(t *testing.T) {
	r := &pushRecorder{result: "pushed"}
	opts := r.opts()
	opts.DryRun = true
	eng := NewEngine(DefaultConfig(), t.TempDir())
	res := eng.RunWith([]string{"- git: push"}, 0, false, opts)

	if r.pushes() != 0 {
		t.Error("a dry run pushed")
	}
	if res.Failures != 0 || !res.RanAny {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(r.output.String(), "[dry-run] would git add -A / commit / push") {
		t.Errorf("output = %q, want the dry-run note", r.output.String())
	}
}

func TestGitPushDirectiveUnsupportedWithoutAHook(t *testing.T) {
	r := &pushRecorder{}
	opts := r.opts()
	opts.GitPush = nil
	eng := NewEngine(DefaultConfig(), t.TempDir())
	res := eng.RunWith([]string{"- git: push", "  - echo chained"}, 0, false, opts)

	if res.Failures != 1 {
		t.Errorf("failures = %d, want 1", res.Failures)
	}
	if len(r.events) != 0 {
		t.Errorf("events = %q, want the chain stopped", r.events)
	}
	if !r.infoContains("unsupported") {
		t.Errorf("infos = %q", r.infos)
	}
}

func TestGitPushDirectiveInsideAnInclude(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "publish.md"), "- echo publishing\n- git: push\n")
	r := &pushRecorder{result: "pushed"}
	eng := NewEngine(DefaultConfig(), dir)
	res := eng.RunWith([]string{"- include: publish.md"}, 0, false, r.opts())

	if res.Failures != 0 || r.pushes() != 1 {
		t.Errorf("failures = %d, pushes = %d; want 0 and 1 (events %q)", res.Failures, r.pushes(), r.events)
	}
}

// --- headless `run` against a real repository --------------------------------

func TestHeadlessGitPushDirective(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix-shell test")
	}
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	rb := filepath.Join(f.work, "runbook.md")
	writeFile(t, rb, "# Runbook\n- echo from-headless > result.txt\n- git: push\n")

	if code := runHeadless(rb, false, "", ""); code != 0 {
		t.Fatalf("run exit = %d, want 0", code)
	}
	branch := tgit(t, f.bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/runbooks-*")
	if branch == "" || strings.Contains(branch, "\n") {
		t.Fatalf("remote branches = %q, want exactly one runbooks-<date>-<time>", branch)
	}
	if got := tgit(t, f.bare, "show", branch+":result.txt"); got != "from-headless" {
		t.Errorf("pushed result.txt = %q", got)
	}
	if got := tgit(t, f.bare, "show", "main:runbook.md"); strings.Contains(got, "git: push") {
		t.Error("remote main was modified")
	}

	// Running again changes nothing: "nothing to commit" is not a failure and
	// pushes no further branch.
	if code := runHeadless(rb, false, "", ""); code != 0 {
		t.Fatalf("second run exit = %d, want 0", code)
	}
	if again := tgit(t, f.bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/runbooks-*"); again != branch {
		t.Errorf("remote branches after a no-op run = %q, want only %q", again, branch)
	}
}

func TestHeadlessGitPushDirectiveFailsOutsideARepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix-shell test")
	}
	requireGit(t)
	isolateHome(t)
	clearGitEnv(t)
	dir := t.TempDir()
	rb := filepath.Join(dir, "runbook.md")
	writeFile(t, rb, "- git: push\n  - touch should-not-exist\n")

	if code := runHeadless(rb, false, "", ""); code != 1 {
		t.Errorf("run exit = %d, want 1", code)
	}
	if fileExists(filepath.Join(dir, "should-not-exist")) {
		t.Error("the step chained on the failed push ran")
	}
}

// --- TUI (F5 run reaching the directive) -------------------------------------

// useBashShell makes the TUI's terminal a plain bash, so an isolated HOME can
// not trigger a shell's first-run setup (zsh-newuser-install) in the pane.
func useBashShell(t *testing.T) {
	t.Helper()
	p, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	t.Setenv("SHELL", p)
	t.Setenv("BASH_SILENCE_DEPRECATION_WARNING", "1")
}

// runBlockAt presses the run key with the cursor on row and waits until the
// run, including its final render, has finished.
func runBlockAt(t *testing.T, tu *tui, row int) {
	t.Helper()
	onMain(tu.app, func() {
		cursorAt(tu, row)
		tu.runFromEditor()
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		tu.capMu.Lock()
		running := tu.running
		tu.capMu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			var txt string
			onMain(tu.app, func() { txt = tu.editor.GetText() })
			t.Fatalf("run did not finish; editor:\n%s", txt)
		}
		time.Sleep(50 * time.Millisecond)
	}
	onMain(tu.app, func() {}) // the run's closing render has been applied
}

func TestTUIGitPushDirectiveCommitsTheRunOutput(t *testing.T) {
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	useBashShell(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"),
		"# Runbook\n- echo lc4ri_directive_77\n- git: push\n\nafter the block\n")
	tu := newGitTUI(t, f.work, func(g *GitConfig) { g.Branch = "main" })

	runBlockAt(t, tu, 1)

	var text string
	onMain(tu.app, func() { text = tu.editor.GetText() })
	if tu.gitRunning() {
		t.Error("the git slot is still held after the run")
	}
	branch := tgit(t, f.bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/runbooks-*")
	if branch == "" || strings.Contains(branch, "\n") {
		t.Fatalf("remote branches = %q, want exactly one runbooks-<date>-<time>\neditor:\n%s", branch, text)
	}

	// What was pushed is the runbook as saved when the run reached the step:
	// the output of the steps before it, but not the push's own result.
	pushed := tgit(t, f.bare, "show", branch+":runbook.md")
	t.Logf("editor after the run:\n%s\npushed runbook:\n%s", text, pushed)
	for _, want := range []string{"```output", "[ echo lc4ri_directive_77 ]", "\nlc4ri_directive_77\n", "[ git: push ]", "after the block"} {
		if !strings.Contains(pushed, want) {
			t.Errorf("pushed runbook lacks %q:\n%s", want, pushed)
		}
	}
	if strings.Contains(pushed, "[git: pushed") {
		t.Errorf("pushed runbook already holds the push result:\n%s", pushed)
	}

	// The editor shows the outcome in the output block.
	if !strings.Contains(text, "[git: pushed") || !strings.Contains(text, branch) {
		t.Errorf("output block lacks the push result for %s:\n%s", branch, text)
	}
	if got := tgit(t, f.bare, "show", "main:runbook.md"); strings.Contains(got, "lc4ri_directive_77") {
		t.Error("remote main was modified")
	}
}

func TestTUIGitPushDirectiveWaitsForNoOtherGitOperation(t *testing.T) {
	f := newGitFixture(t)
	isolateHome(t)
	clearGitEnv(t)
	useBashShell(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"), "# Runbook\n- git: push\n  - echo chained_88\n")
	tu := newGitTUI(t, f.work, nil)

	// A pull / push started from the keys is still in flight.
	tu.capMu.Lock()
	tu.gitBusy = true
	tu.capMu.Unlock()
	t.Cleanup(func() {
		tu.capMu.Lock()
		tu.gitBusy = false
		tu.capMu.Unlock()
	})

	runBlockAt(t, tu, 1)

	var text string
	onMain(tu.app, func() { text = tu.editor.GetText() })
	if !strings.Contains(text, "[git push failed: another git operation is already running]") {
		t.Errorf("output block lacks the refusal:\n%s", text)
	}
	if strings.Contains(text, "[ echo chained_88 ]") {
		t.Errorf("the step chained on the refused push ran:\n%s", text)
	}
	if !tu.gitRunning() {
		t.Error("the refused step released a git slot it never held")
	}
	if b := tgit(t, f.bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/runbooks-*"); b != "" {
		t.Errorf("pushed %q although another operation held the slot", b)
	}
}
