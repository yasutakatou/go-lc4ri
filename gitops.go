package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// errNothingToCommit is returned by commitAndPush when the working tree is
// clean and there is no earlier, not-yet-pushed generated branch to retry.
var errNothingToCommit = errors.New("nothing to commit — working tree clean")

// gitResult describes a finished git operation for the status bar.
type gitResult struct {
	Summary      string   // one-line outcome
	Dir          string   // the working copy acted on
	Branch       string   // branch checked out afterwards
	PushedBranch string   // commitAndPush: the branch pushed to
	Changed      bool     // pull: HEAD moved or the repository was cloned
	Notes        []string // non-fatal remarks (auth fallback, …)
}

// line renders the result as one plain-text line: the summary followed by any
// notes in parentheses (the "- git: push" directive's output line).
func (r gitResult) line() string {
	s := r.Summary
	for _, n := range r.Notes {
		s += " (" + n + ")"
	}
	return s
}

// gitOp runs one pull or commit-and-push against the configured repository.
// It shells out to the git CLI, so whatever the user's git honours (SSH keys,
// credential helpers, hooks, .gitignore, signing) keeps working; only an HTTPS
// token is added, via gitAuthEnv.
type gitOp struct {
	cfg     GitConfig // effective settings (defaults applied by newGitOp)
	baseDir string    // the runbook's directory: default repo + base of relative paths
	file    string    // the runbook path, for the {file} placeholder
	auth    *gitAuth
	now     func() time.Time

	dir     string   // resolved working-copy root
	env     []string // extra environment for git (auth header)
	secrets []string // values to redact from any output shown
	notes   []string
}

func newGitOp(cfg GitConfig, baseDir, file string, auth *gitAuth) *gitOp {
	if auth == nil {
		auth = newGitAuth()
	}
	return &gitOp{cfg: cfg.withDefaults(), baseDir: baseDir, file: file, auth: auth, now: time.Now}
}

// gitError is a failed git invocation; its message carries git's own
// (redacted) explanation.
type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = e.err.Error()
	}
	return "git " + strings.Join(e.args, " ") + ": " + msg
}

// git runs `git args...` in dir and returns its trimmed stdout. The child gets
// no terminal (see setDetachedProcAttr) and GIT_TERMINAL_PROMPT=0, so a missing
// credential fails fast instead of prompting into — and corrupting — the TUI.
func (o *gitOp) git(ctx context.Context, dir string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
	c.Env = append(c.Env, o.env...)
	setDetachedProcAttr(c)
	c.Cancel = func() error { killProcessGroup(c); return nil }
	c.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("timed out after %ds", o.cfg.TimeoutSec)
		}
		shown := make([]string, len(args))
		for i, a := range args {
			shown[i] = redactSecrets(a, o.secrets...)
		}
		return "", &gitError{args: shown, stderr: redactSecrets(stderr.String(), o.secrets...), err: err}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// run is git() in the resolved working copy.
func (o *gitOp) run(ctx context.Context, args ...string) (string, error) {
	return o.git(ctx, o.dir, args...)
}

func (o *gitOp) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(o.cfg.TimeoutSec)*time.Second)
}

// repoPath is the configured working-copy path (absolute), or the runbook's
// directory when none is configured.
func (o *gitOp) repoPath() string {
	p := strings.TrimSpace(o.cfg.Repository)
	if p == "" {
		return o.baseDir
	}
	p = expandHome(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(o.baseDir, p)
	}
	return filepath.Clean(p)
}

// resolveDir locates the working copy. With allowClone, a configured
// repository path that does not exist yet (or is an empty directory) is cloned
// from the configured URL; it reports whether that happened.
func (o *gitOp) resolveDir(ctx context.Context, allowClone bool) (cloned bool, err error) {
	path := o.repoPath()
	if fi, statErr := os.Stat(path); statErr == nil && fi.IsDir() {
		if top, err := o.git(ctx, path, "rev-parse", "--show-toplevel"); err == nil && top != "" {
			o.dir = top
			return false, nil
		}
	}
	if allowClone && strings.TrimSpace(o.cfg.Repository) != "" && strings.TrimSpace(o.cfg.URL) != "" && isEmptyOrMissingDir(path) {
		return true, o.clone(ctx, path)
	}
	if strings.TrimSpace(o.cfg.Repository) == "" {
		return false, fmt.Errorf("the runbook's directory %s is not inside a git repository — set the repository (Ctrl-G, GO_LC4RI_GIT_REPO or git.repository)", path)
	}
	hint := ""
	if strings.TrimSpace(o.cfg.URL) != "" {
		hint = " (it is cloned from the remote URL only into a missing or empty directory)"
	}
	return false, fmt.Errorf("%s is not a git repository%s", path, hint)
}

func isEmptyOrMissingDir(path string) bool {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return true
	}
	return err == nil && len(entries) == 0
}

// clone creates the working copy at path from the configured URL.
func (o *gitOp) clone(ctx context.Context, path string) error {
	remote := strings.TrimSpace(o.cfg.URL)
	if err := o.prepareAuth(ctx, remote); err != nil {
		return err
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	args := []string{"clone"}
	if b := strings.TrimSpace(o.cfg.Branch); b != "" {
		args = append(args, "--branch", b)
	}
	args = append(args, "--", remote, path)
	if _, err := o.git(ctx, parent, args...); err != nil {
		return err
	}
	o.dir = path
	return nil
}

// remoteURL is the URL git talks to: the configured URL, else the named
// remote's URL.
func (o *gitOp) remoteURL(ctx context.Context) (string, error) {
	if u := strings.TrimSpace(o.cfg.URL); u != "" {
		return u, nil
	}
	u, err := o.run(ctx, "remote", "get-url", o.cfg.Remote)
	if err != nil {
		return "", fmt.Errorf("remote %q is not configured in %s — set the remote URL (Ctrl-G, GO_LC4RI_GIT_URL or git.url) or the remote name", o.cfg.Remote, o.dir)
	}
	return u, nil
}

// target is what fetch / push are pointed at: the URL when one is configured
// (so it works without touching the repository's remotes), else the remote name.
func (o *gitOp) target() string {
	if u := strings.TrimSpace(o.cfg.URL); u != "" {
		return u
	}
	return o.cfg.Remote
}

// targetLabel names the target for messages, without credentials.
func (o *gitOp) targetLabel() string {
	return redactURL(o.target())
}

// prepareAuth resolves the credential for remote and arranges for git to send
// it. A token configured for a non-HTTPS remote is noted and left unused.
func (o *gitOp) prepareAuth(ctx context.Context, remote string) error {
	cred, err := o.auth.credential(ctx, o.cfg.Auth, remote)
	if err != nil {
		return fmt.Errorf("authentication: %v", err)
	}
	if cred.Note != "" {
		o.notes = append(o.notes, cred.Note)
	}
	if cred.Token == "" {
		return nil
	}
	o.secrets = append(o.secrets, cred.Token)
	if !isHTTPRemote(remote) {
		o.notes = append(o.notes, "token auth applies to HTTPS remotes only; "+redactURL(remote)+" uses git's own credentials")
		return nil
	}
	o.env = gitAuthEnv(os.Environ(), cred, remote)
	return nil
}

// currentBranch returns the checked-out branch, or "" on a detached HEAD.
func (o *gitOp) currentBranch(ctx context.Context) string {
	b, err := o.run(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return b
}

// head returns the commit HEAD points at, or "" for an unborn branch.
func (o *gitOp) head(ctx context.Context) string {
	h, err := o.run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	return h
}

func (o *gitOp) localBranchExists(ctx context.Context, name string) bool {
	_, err := o.run(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+name)
	return err == nil
}

func shortSHA(h string) string {
	if len(h) > 7 {
		return h[:7]
	}
	if h == "" {
		return "(none)"
	}
	return h
}

// pull fetches the configured branch, checks it out (creating it from the
// remote when it does not exist locally) and integrates the fetched commits
// using the pull strategy. A missing working copy is cloned first.
func (o *gitOp) pull() (gitResult, error) {
	ctx, cancel := o.context()
	defer cancel()

	cloned, err := o.resolveDir(ctx, true)
	if err != nil {
		return gitResult{}, err
	}
	if cloned {
		res := gitResult{Dir: o.dir, Changed: true, Notes: o.notes}
		res.Branch = o.currentBranch(ctx)
		res.Summary = fmt.Sprintf("cloned %s (%s) into %s", o.targetLabel(), res.Branch, o.dir)
		return res, nil
	}

	remote, err := o.remoteURL(ctx)
	if err != nil {
		return gitResult{}, err
	}
	if err := o.prepareAuth(ctx, remote); err != nil {
		return gitResult{}, err
	}

	cur := o.currentBranch(ctx)
	branch := strings.TrimSpace(o.cfg.Branch)
	if branch == "" {
		branch = cur
	}
	if branch == "" {
		return gitResult{}, fmt.Errorf("HEAD is detached in %s — set the branch to pull (Ctrl-G, GO_LC4RI_GIT_BRANCH or git.branch)", o.dir)
	}
	if strings.HasPrefix(branch, "-") {
		return gitResult{}, fmt.Errorf("%q is not a valid branch name", branch)
	}
	before := o.head(ctx)

	if _, err := o.run(ctx, "fetch", o.target(), "refs/heads/"+branch); err != nil {
		return gitResult{}, err
	}
	if cur != branch {
		if o.localBranchExists(ctx, branch) {
			if _, err := o.run(ctx, "checkout", branch); err != nil {
				return gitResult{}, err
			}
		} else {
			if _, err := o.run(ctx, "checkout", "-b", branch, "FETCH_HEAD"); err != nil {
				return gitResult{}, err
			}
			if strings.TrimSpace(o.cfg.URL) == "" {
				// Best effort: track the remote branch so plain git works too.
				_, _ = o.run(ctx, "branch", "--set-upstream-to="+o.cfg.Remote+"/"+branch, branch)
			}
		}
	}

	var integrate []string
	switch o.cfg.PullStrategy {
	case "merge":
		integrate = []string{"merge", "--no-edit", "FETCH_HEAD"}
	case "rebase":
		integrate = []string{"rebase", "FETCH_HEAD"}
	default:
		integrate = []string{"merge", "--ff-only", "FETCH_HEAD"}
	}
	if _, err := o.run(ctx, integrate...); err != nil {
		return gitResult{}, err
	}

	after := o.head(ctx)
	res := gitResult{Dir: o.dir, Branch: branch, Changed: before != after, Notes: o.notes}
	switch {
	case !res.Changed && cur == branch:
		res.Summary = fmt.Sprintf("%s is already up to date with %s", branch, o.targetLabel())
	case cur != branch:
		res.Summary = fmt.Sprintf("switched to %s and pulled %s (%s)", branch, o.targetLabel(), shortSHA(after))
	default:
		res.Summary = fmt.Sprintf("pulled %s %s (%s..%s)", o.targetLabel(), branch, shortSHA(before), shortSHA(after))
	}
	return res, nil
}

// gitBaseConfigKey marks a branch commitAndPush generated, recording the branch
// it was cut from, so a push that failed can be retried without a new commit.
const gitBaseConfigKey = "lc4ribase"

// commitAndPush stages every change (git add -A), commits it on a new branch
// named by the push-branch template — always different from the branch the
// work was done on — and pushes that branch. The working copy stays on the new
// branch, so the original branch is never ahead of its remote; the pull
// shortcut switches back to the pull branch.
//
// When the tree is clean but the current branch is one commitAndPush created
// and it has no upstream yet (its push failed), the push is retried.
func (o *gitOp) commitAndPush() (gitResult, error) {
	ctx, cancel := o.context()
	defer cancel()

	if _, err := o.resolveDir(ctx, false); err != nil {
		return gitResult{}, err
	}
	remote, err := o.remoteURL(ctx)
	if err != nil {
		return gitResult{}, err
	}

	cur := o.currentBranch(ctx)
	status, err := o.run(ctx, "status", "--porcelain")
	if err != nil {
		return gitResult{}, err
	}

	var pushBranch, commit string
	if status != "" {
		vars := o.templateVars(cur, remote)
		pushBranch = o.uniqueBranch(ctx, generateBranchName(o.cfg.PushBranchTemplate, vars), cur)
		vars["pushBranch"] = pushBranch
		msg := strings.TrimSpace(expandGitTemplate(o.cfg.CommitMessage, vars))
		if msg == "" {
			msg = expandGitTemplate(defaultGitCommitMessage, vars)
		}

		prevHead := o.head(ctx)
		if _, err := o.run(ctx, "checkout", "-b", pushBranch); err != nil {
			return gitResult{}, err
		}
		rollback := func() {
			// Back to where we were; the uncommitted changes come along.
			if cur != "" {
				_, _ = o.run(ctx, "checkout", cur)
			} else if prevHead != "" {
				_, _ = o.run(ctx, "checkout", "--detach", prevHead)
			}
			_, _ = o.run(ctx, "branch", "-D", pushBranch)
		}
		if _, err := o.run(ctx, "add", "-A"); err != nil {
			rollback()
			return gitResult{}, err
		}
		if _, err := o.run(ctx, "commit", "-m", msg); err != nil {
			_, _ = o.run(ctx, "reset", "--quiet")
			rollback()
			return gitResult{}, err
		}
		base := cur
		if base == "" {
			base = shortSHA(prevHead)
		}
		_, _ = o.run(ctx, "config", "branch."+pushBranch+"."+gitBaseConfigKey, base)
		commit = o.head(ctx)
	} else {
		if cur == "" || !o.isUnpushedGeneratedBranch(ctx, cur) {
			return gitResult{}, errNothingToCommit
		}
		pushBranch = cur
		commit = o.head(ctx)
		o.notes = append(o.notes, "no new changes; retried pushing "+cur)
	}

	if err := o.prepareAuth(ctx, remote); err != nil {
		return gitResult{Dir: o.dir, Branch: pushBranch, Notes: o.notes},
			fmt.Errorf("%v (committed %s on %s; press push again to retry)", err, shortSHA(commit), pushBranch)
	}
	if _, err := o.run(ctx, "push", "-u", o.target(), "HEAD:refs/heads/"+pushBranch); err != nil {
		return gitResult{Dir: o.dir, Branch: pushBranch, Notes: o.notes},
			fmt.Errorf("%v\n\n(committed %s on local branch %s; press push again to retry)", err, shortSHA(commit), pushBranch)
	}

	from := cur
	if from == "" {
		from = "detached HEAD"
	}
	if status == "" {
		if b, err := o.run(ctx, "config", "--get", "branch."+cur+"."+gitBaseConfigKey); err == nil && b != "" {
			from = b
		}
	}
	return gitResult{
		Dir:          o.dir,
		Branch:       pushBranch,
		PushedBranch: pushBranch,
		Changed:      true,
		Notes:        o.notes,
		Summary:      fmt.Sprintf("pushed %s to %s as %s (from %s)", shortSHA(commit), o.targetLabel(), pushBranch, from),
	}, nil
}

// isUnpushedGeneratedBranch reports whether branch was created by
// commitAndPush and has no upstream yet, i.e. its push never succeeded.
func (o *gitOp) isUnpushedGeneratedBranch(ctx context.Context, branch string) bool {
	if b, err := o.run(ctx, "config", "--get", "branch."+branch+"."+gitBaseConfigKey); err != nil || b == "" {
		return false
	}
	m, err := o.run(ctx, "config", "--get", "branch."+branch+".merge")
	return err != nil || m == ""
}

// uniqueBranch makes name differ from the current branch, the pull branch and
// every existing local branch by appending -2, -3, ….
func (o *gitOp) uniqueBranch(ctx context.Context, name, cur string) string {
	pull := strings.TrimSpace(o.cfg.Branch)
	taken := func(n string) bool {
		return n == cur || (pull != "" && n == pull) || o.localBranchExists(ctx, n)
	}
	if !taken(name) {
		return name
	}
	for i := 2; ; i++ {
		cand := name + "-" + strconv.Itoa(i)
		if !taken(cand) {
			return cand
		}
	}
}

// templateVars returns the placeholder values for branch and commit templates.
func (o *gitOp) templateVars(cur, remote string) map[string]string {
	now := o.now()
	repo := repoNameFromURL(remote)
	if repo == "" || repo == "." {
		repo = filepath.Base(o.dir)
	}
	branch := cur
	if branch == "" {
		branch = "detached"
	}
	file := strings.TrimSuffix(filepath.Base(o.file), filepath.Ext(o.file))
	if o.file == "" {
		file = "runbook"
	}
	return map[string]string{
		"repo":   repo,
		"branch": branch,
		"date":   now.Format("20060102"),
		"time":   now.Format("150405"),
		"user":   currentUserName(),
		"file":   file,
	}
}

// currentUserName returns the login name (without a Windows DOMAIN\ prefix).
func currentUserName() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if name == "" {
		name = os.Getenv("USER")
	}
	if name == "" {
		name = os.Getenv("USERNAME")
	}
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	if name == "" {
		name = "user"
	}
	return name
}

// reTemplateVar matches a {placeholder}.
var reTemplateVar = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// expandGitTemplate substitutes {name} placeholders; unknown ones are kept.
func expandGitTemplate(tmpl string, vars map[string]string) string {
	return reTemplateVar.ReplaceAllStringFunc(tmpl, func(m string) string {
		if v, ok := vars[m[1:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

// generateBranchName expands tmpl and turns the result into a valid branch
// name; an empty result falls back to "lc4ri-{date}-{time}".
func generateBranchName(tmpl string, vars map[string]string) string {
	if strings.TrimSpace(tmpl) == "" {
		tmpl = defaultGitPushTemplate
	}
	name := sanitizeBranchName(expandGitTemplate(tmpl, vars))
	if name == "" {
		name = sanitizeBranchName(expandGitTemplate("lc4ri-{date}-{time}", vars))
	}
	return name
}

var (
	reBranchBad    = regexp.MustCompile(`[\x00-\x20\x7f~^:?*\[\\{}]+`)
	reBranchDashes = regexp.MustCompile(`-{2,}`)
	reBranchSlash  = regexp.MustCompile(`/{2,}`)
)

// sanitizeBranchName applies git's ref-name rules (git check-ref-format):
// no whitespace or control characters, none of ~ ^ : ? * [ \, no "..", no
// "@{", no component starting with "." or ending in ".lock", no leading "-",
// no trailing "/" or ".", and not "@" alone.
func sanitizeBranchName(s string) string {
	s = reBranchBad.ReplaceAllString(s, "-")
	s = strings.ReplaceAll(s, "@{", "-")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", ".")
	}
	s = reBranchSlash.ReplaceAllString(s, "/")
	parts := strings.Split(s, "/")
	kept := parts[:0]
	for _, p := range parts {
		p = strings.TrimLeft(p, ".")
		for strings.HasSuffix(p, ".lock") {
			p = strings.TrimSuffix(p, ".lock")
		}
		p = strings.Trim(p, "-")
		if p != "" {
			kept = append(kept, p)
		}
	}
	s = strings.Join(kept, "/")
	s = reBranchDashes.ReplaceAllString(s, "-")
	s = strings.TrimLeft(s, "-")
	s = strings.TrimRight(s, "./-")
	if s == "@" {
		return ""
	}
	return s
}
