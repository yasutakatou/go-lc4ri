package main

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

// requireGit skips when no git binary is available and isolates the test from
// the user's own git configuration (global / system config, identity).
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "lc4ri test")
	t.Setenv("GIT_AUTHOR_EMAIL", "lc4ri@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "lc4ri test")
	t.Setenv("GIT_COMMITTER_EMAIL", "lc4ri@example.invalid")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	for _, k := range []string{"GIT_CONFIG_COUNT", "GIT_DIR", "GIT_WORK_TREE"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
}

// tgit runs git in dir and fails the test on error.
func tgit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitFixture is a bare "remote" plus two clones of it: work (the repository
// under test) and other (a second user pushing upstream changes).
type gitFixture struct {
	root, bare, work, other string
}

// newGitFixture creates <root>/runbooks.git with branches main and release,
// each holding runbook.md, and clones it into work and other (both on main).
func newGitFixture(t *testing.T) gitFixture {
	t.Helper()
	requireGit(t)
	root := t.TempDir()
	f := gitFixture{
		root:  root,
		bare:  filepath.Join(root, "runbooks.git"),
		work:  filepath.Join(root, "work"),
		other: filepath.Join(root, "other"),
	}
	tgit(t, root, "init", "--quiet", "--bare", "-b", "main", f.bare)
	tgit(t, f.bare, "config", "http.receivepack", "true")

	seed := filepath.Join(root, "seed")
	tgit(t, root, "init", "--quiet", "-b", "main", seed)
	writeFile(t, filepath.Join(seed, "runbook.md"), "# Runbook\n- echo v1\n")
	tgit(t, seed, "add", "-A")
	tgit(t, seed, "commit", "--quiet", "-m", "initial")
	tgit(t, seed, "branch", "release")
	tgit(t, seed, "checkout", "--quiet", "release")
	writeFile(t, filepath.Join(seed, "runbook.md"), "# Runbook\n- echo release\n")
	tgit(t, seed, "commit", "--quiet", "-am", "release version")
	tgit(t, seed, "checkout", "--quiet", "main")
	tgit(t, seed, "remote", "add", "origin", f.bare)
	tgit(t, seed, "push", "--quiet", "origin", "main", "release")

	tgit(t, root, "clone", "--quiet", f.bare, f.work)
	tgit(t, root, "clone", "--quiet", f.bare, f.other)
	return f
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// pushUpstream commits content to runbook.md on branch in the "other" clone
// and pushes it, simulating a teammate's change.
func (f gitFixture) pushUpstream(t *testing.T, branch, content string) {
	t.Helper()
	tgit(t, f.other, "fetch", "--quiet", "origin")
	tgit(t, f.other, "checkout", "--quiet", "-B", branch, "origin/"+branch)
	writeFile(t, filepath.Join(f.other, "runbook.md"), content)
	tgit(t, f.other, "commit", "--quiet", "-am", "upstream change")
	tgit(t, f.other, "push", "--quiet", "origin", branch)
}

var fixedNow = time.Date(2026, 12, 3, 9, 30, 15, 0, time.Local)

// newTestOp builds a gitOp acting on dir with a fixed clock.
func newTestOp(cfg GitConfig, dir string) *gitOp {
	op := newGitOp(cfg, dir, filepath.Join(dir, "runbook.md"), newGitAuth())
	op.now = func() time.Time { return fixedNow }
	return op
}

// --- pull ------------------------------------------------------------------

func TestGitPullFastForwardsConfiguredBranch(t *testing.T) {
	f := newGitFixture(t)
	f.pushUpstream(t, "main", "# Runbook\n- echo v2\n")

	cfg := DefaultGitConfig()
	cfg.Branch = "main"
	res, err := newTestOp(cfg, f.work).pull()
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "echo v2") {
		t.Errorf("runbook.md after pull = %q, want the upstream change", got)
	}
	if !res.Changed || res.Branch != "main" || !strings.Contains(res.Summary, "pulled origin main") {
		t.Errorf("result = %+v, want a changed pull of origin main", res)
	}

	// A second pull has nothing to do.
	res, err = newTestOp(cfg, f.work).pull()
	if err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if res.Changed || !strings.Contains(res.Summary, "already up to date") {
		t.Errorf("second pull result = %+v, want already up to date", res)
	}
}

func TestGitPullSwitchesToConfiguredBranch(t *testing.T) {
	f := newGitFixture(t)
	cfg := DefaultGitConfig()
	cfg.Branch = "release" // exists only on the remote so far

	res, err := newTestOp(cfg, f.work).pull()
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if cur := tgit(t, f.work, "symbolic-ref", "--short", "HEAD"); cur != "release" {
		t.Errorf("checked-out branch = %q, want release", cur)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "echo release") {
		t.Errorf("runbook.md = %q, want the release branch's content", got)
	}
	if up := tgit(t, f.work, "rev-parse", "--abbrev-ref", "release@{upstream}"); up != "origin/release" {
		t.Errorf("upstream of release = %q, want origin/release", up)
	}
	if !strings.Contains(res.Summary, "switched to release") {
		t.Errorf("summary = %q", res.Summary)
	}
}

func TestGitPullEmptyBranchMeansCurrentBranch(t *testing.T) {
	f := newGitFixture(t)
	f.pushUpstream(t, "main", "# Runbook\n- echo v3\n")
	cfg := DefaultGitConfig() // Branch ""
	if _, err := newTestOp(cfg, f.work).pull(); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "echo v3") {
		t.Errorf("runbook.md = %q, want the upstream change on the current branch", got)
	}
}

func TestGitPullFromURLWithoutNamedRemote(t *testing.T) {
	f := newGitFixture(t)
	tgit(t, f.work, "remote", "remove", "origin")
	f.pushUpstream(t, "main", "# Runbook\n- echo via-url\n")

	cfg := DefaultGitConfig()
	cfg.URL = f.bare
	cfg.Branch = "main"
	if _, err := newTestOp(cfg, f.work).pull(); err != nil {
		t.Fatalf("pull from URL: %v", err)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "via-url") {
		t.Errorf("runbook.md = %q", got)
	}
}

func TestGitPullClonesMissingRepository(t *testing.T) {
	f := newGitFixture(t)
	dest := filepath.Join(f.root, "fresh", "checkout")
	cfg := DefaultGitConfig()
	cfg.Repository = dest
	cfg.URL = f.bare
	cfg.Branch = "release"

	res, err := newTestOp(cfg, f.root).pull()
	if err != nil {
		t.Fatalf("pull (clone): %v", err)
	}
	if !strings.HasPrefix(res.Summary, "cloned") || res.Branch != "release" {
		t.Errorf("result = %+v, want a clone of release", res)
	}
	if got := readFile(t, filepath.Join(dest, "runbook.md")); !strings.Contains(got, "echo release") {
		t.Errorf("cloned runbook.md = %q", got)
	}
}

func TestGitPullRelativeRepositoryPath(t *testing.T) {
	f := newGitFixture(t)
	cfg := DefaultGitConfig()
	cfg.Repository = "work" // relative to the runbook directory (f.root)
	op := newTestOp(cfg, f.root)
	if _, err := op.pull(); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(f.work); evalOrSelf(op.dir) != want {
		t.Errorf("resolved dir = %q, want %q", op.dir, want)
	}
}

func evalOrSelf(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func TestGitPullNotARepository(t *testing.T) {
	requireGit(t)
	dir := t.TempDir()
	_, err := newTestOp(DefaultGitConfig(), dir).pull()
	if err == nil || !strings.Contains(err.Error(), "not inside a git repository") {
		t.Fatalf("err = %v, want a not-a-repository explanation", err)
	}
}

func TestGitPullFFOnlyRefusesDivergence(t *testing.T) {
	f := newGitFixture(t)
	f.pushUpstream(t, "main", "# Runbook\n- echo upstream\n")
	writeFile(t, filepath.Join(f.work, "local.txt"), "local\n")
	tgit(t, f.work, "add", "-A")
	tgit(t, f.work, "commit", "--quiet", "-m", "local")

	cfg := DefaultGitConfig()
	cfg.Branch = "main"
	if _, err := newTestOp(cfg, f.work).pull(); err == nil {
		t.Fatal("ff-only pull of a diverged branch succeeded")
	}
	cfg.PullStrategy = "merge"
	if _, err := newTestOp(cfg, f.work).pull(); err != nil {
		t.Fatalf("merge pull: %v", err)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "upstream") {
		t.Errorf("runbook.md after merge = %q", got)
	}
}

// --- commit & push -----------------------------------------------------------

func TestGitCommitAndPushToGeneratedBranch(t *testing.T) {
	f := newGitFixture(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"), "# Runbook\n- echo edited\n")
	writeFile(t, filepath.Join(f.work, "notes", "new.txt"), "untracked file\n")

	cfg := DefaultGitConfig()
	cfg.Branch = "main"
	cfg.CommitMessage = "log {repo} {branch} -> {pushBranch} at {date}{time}"
	res, err := newTestOp(cfg, f.work).commitAndPush()
	if err != nil {
		t.Fatalf("commitAndPush: %v", err)
	}

	want := "runbooks-20261203-093015" // {repo}-{date}-{time}
	if res.PushedBranch != want {
		t.Fatalf("pushed branch = %q, want %q", res.PushedBranch, want)
	}
	if res.PushedBranch == "main" {
		t.Fatal("pushed to the original branch")
	}
	// The remote has the new branch with both files; main is untouched.
	if got := tgit(t, f.bare, "show", want+":runbook.md"); !strings.Contains(got, "echo edited") {
		t.Errorf("remote %s:runbook.md = %q", want, got)
	}
	if got := tgit(t, f.bare, "show", want+":notes/new.txt"); got != "untracked file" {
		t.Errorf("remote %s:notes/new.txt = %q (git add -A should include untracked files)", want, got)
	}
	if got := tgit(t, f.bare, "show", "main:runbook.md"); strings.Contains(got, "edited") {
		t.Errorf("remote main was modified: %q", got)
	}
	if msg := tgit(t, f.bare, "log", "-1", "--format=%s", want); msg != "log runbooks main -> "+want+" at 20261203093015" {
		t.Errorf("commit message = %q", msg)
	}
	// The working copy stays on the pushed branch, tracking it; main is not ahead.
	if cur := tgit(t, f.work, "symbolic-ref", "--short", "HEAD"); cur != want {
		t.Errorf("checked-out branch = %q, want %q", cur, want)
	}
	if up := tgit(t, f.work, "rev-parse", "--abbrev-ref", want+"@{upstream}"); up != "origin/"+want {
		t.Errorf("upstream = %q", up)
	}
	if ahead := tgit(t, f.work, "rev-list", "--count", "origin/main..main"); ahead != "0" {
		t.Errorf("local main is %s commits ahead of origin/main", ahead)
	}
	if st := tgit(t, f.work, "status", "--porcelain"); st != "" {
		t.Errorf("working tree not clean after push:\n%s", st)
	}
	if !strings.Contains(res.Summary, "as "+want) || !strings.Contains(res.Summary, "from main") {
		t.Errorf("summary = %q", res.Summary)
	}

	// Then pulling the configured branch goes back to main, cleanly.
	if _, err := newTestOp(cfg, f.work).pull(); err != nil {
		t.Fatalf("pull after push: %v", err)
	}
	if cur := tgit(t, f.work, "symbolic-ref", "--short", "HEAD"); cur != "main" {
		t.Errorf("after pull, branch = %q, want main", cur)
	}
}

func TestGitCommitAndPushNothingToCommit(t *testing.T) {
	f := newGitFixture(t)
	_, err := newTestOp(DefaultGitConfig(), f.work).commitAndPush()
	if !errors.Is(err, errNothingToCommit) {
		t.Fatalf("err = %v, want errNothingToCommit", err)
	}
}

func TestGitCommitAndPushNeverReusesTheOriginalName(t *testing.T) {
	f := newGitFixture(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"), "changed\n")
	cfg := DefaultGitConfig()
	cfg.PushBranchTemplate = "{branch}" // would collide with the current branch
	res, err := newTestOp(cfg, f.work).commitAndPush()
	if err != nil {
		t.Fatalf("commitAndPush: %v", err)
	}
	if res.PushedBranch != "main-2" {
		t.Errorf("pushed branch = %q, want main-2", res.PushedBranch)
	}
	if got := tgit(t, f.bare, "show", "main:runbook.md"); strings.Contains(got, "changed") {
		t.Errorf("remote main was modified")
	}
}

func TestGitCommitAndPushRetriesAFailedPush(t *testing.T) {
	f := newGitFixture(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"), "retry me\n")

	cfg := DefaultGitConfig()
	cfg.URL = filepath.Join(f.root, "does-not-exist.git")
	res, err := newTestOp(cfg, f.work).commitAndPush()
	if err == nil {
		t.Fatal("push to a missing remote succeeded")
	}
	if !strings.Contains(err.Error(), "press push again to retry") {
		t.Errorf("err = %v, want a retry hint", err)
	}
	branch := res.Branch
	if branch == "" || branch == "main" {
		t.Fatalf("result branch = %q", branch)
	}

	// Fix the remote; the clean tree on the generated branch is pushed as-is.
	cfg.URL = f.bare
	res, err = newTestOp(cfg, f.work).commitAndPush()
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if res.PushedBranch != branch {
		t.Errorf("retry pushed %q, want the same branch %q", res.PushedBranch, branch)
	}
	if got := tgit(t, f.bare, "show", branch+":runbook.md"); got != "retry me" {
		t.Errorf("remote content = %q", got)
	}
	// Once pushed, there is nothing left to do.
	if _, err := newTestOp(cfg, f.work).commitAndPush(); !errors.Is(err, errNothingToCommit) {
		t.Errorf("third push err = %v, want errNothingToCommit", err)
	}
}

func TestGitCommitFailureRollsBack(t *testing.T) {
	f := newGitFixture(t)
	writeFile(t, filepath.Join(f.work, "runbook.md"), "will not commit\n")
	hook := filepath.Join(f.work, ".git", "hooks", "pre-commit")
	writeFile(t, hook, "#!/bin/sh\necho rejected by hook >&2\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("shell hook")
	}
	_, err := newTestOp(DefaultGitConfig(), f.work).commitAndPush()
	if err == nil || !strings.Contains(err.Error(), "rejected by hook") {
		t.Fatalf("err = %v, want the hook's message", err)
	}
	if cur := tgit(t, f.work, "symbolic-ref", "--short", "HEAD"); cur != "main" {
		t.Errorf("branch after failed commit = %q, want main", cur)
	}
	if branches := tgit(t, f.work, "branch", "--format=%(refname:short)"); branches != "main" {
		t.Errorf("leftover branches: %q", branches)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); got != "will not commit\n" {
		t.Errorf("working tree change lost: %q", got)
	}
}

// --- branch names ------------------------------------------------------------

func TestSanitizeBranchName(t *testing.T) {
	cases := map[string]string{
		"runbooks-20261203-093015": "runbooks-20261203-093015",
		"my repo/feature x":        "my-repo/feature-x",
		"a..b":                     "a.b",
		"-lead":                    "lead",
		"trail.":                   "trail",
		"x.lock":                   "x",
		".hidden/y.lock/z":         "hidden/y/z",
		"what?*[ever]~^:":          "what-ever]", // "]" is legal in a ref name
		"a@{b}":                    "a@-b",       // "@{" is not
		"dom\\user":                "dom-user",
		"@":                        "",
		"  ":                       "",
		"日本語-ブランチ":                 "日本語-ブランチ",
	}
	for in, want := range cases {
		if got := sanitizeBranchName(in); got != want {
			t.Errorf("sanitizeBranchName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGenerateBranchNameIsValidForGit(t *testing.T) {
	requireGit(t)
	vars := map[string]string{"repo": "My Repo", "branch": "feature/x", "date": "20261203", "time": "093015", "user": "DOMAIN\\taro", "file": "deploy"}
	for _, tmpl := range []string{"", "{repo}-{date}-{time}", "lc4ri/{user}/{file}-{date}", "{branch}..{unknown}", "???"} {
		name := generateBranchName(tmpl, vars)
		if name == "" {
			t.Errorf("template %q produced an empty name", tmpl)
			continue
		}
		c := exec.Command("git", "check-ref-format", "--branch", name)
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("template %q → %q rejected by git: %s", tmpl, name, out)
		}
	}
	if got := generateBranchName("", vars); got != "My-Repo-20261203-093015" {
		t.Errorf("default template → %q", got)
	}
	if got := generateBranchName("???", vars); got != "lc4ri-20261203-093015" {
		t.Errorf("empty expansion fallback → %q", got)
	}
}

// --- HTTPS + token auth, end to end -----------------------------------------

// startGitHTTPServer serves the bare repositories under root over git's smart
// HTTP protocol (git http-backend via CGI), accepting a request only when it
// carries "Authorization: Basic base64(user:token)".
func startGitHTTPServer(t *testing.T, root, user, token string) *httptest.Server {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("git --exec-path failed")
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git-http-backend not available")
	}
	h := &cgi.Handler{
		Path: backend,
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+token))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGitPullAndPushOverHTTPSWithPAT(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CGI git server")
	}
	f := newGitFixture(t)
	const pat = "github_pat_TEST0123456789"
	srv := startGitHTTPServer(t, f.root, "x-access-token", pat)
	f.pushUpstream(t, "main", "# Runbook\n- echo over-http\n")

	cfg := DefaultGitConfig()
	cfg.URL = srv.URL + "/runbooks.git"
	cfg.Branch = "main"
	cfg.TimeoutSec = 30

	// Without credentials the server refuses — and git fails instead of prompting.
	cfg.Auth.Method = "none"
	start := time.Now()
	if _, err := newTestOp(cfg, f.work).pull(); err == nil {
		t.Fatal("unauthenticated pull succeeded")
	}
	if time.Since(start) > 20*time.Second {
		t.Error("unauthenticated pull took too long (prompting?)")
	}

	// A wrong token is refused, and never echoed back.
	cfg.Auth.Method = "pat"
	cfg.Auth.Token = "github_pat_WRONG987654321"
	_, err := newTestOp(cfg, f.work).pull()
	if err == nil {
		t.Fatal("pull with a wrong token succeeded")
	}
	if strings.Contains(err.Error(), cfg.Auth.Token) {
		t.Errorf("error leaks the token: %v", err)
	}

	cfg.Auth.Token = pat
	if _, err := newTestOp(cfg, f.work).pull(); err != nil {
		t.Fatalf("pull with PAT: %v", err)
	}
	if got := readFile(t, filepath.Join(f.work, "runbook.md")); !strings.Contains(got, "over-http") {
		t.Errorf("runbook.md = %q", got)
	}

	writeFile(t, filepath.Join(f.work, "runbook.md"), "pushed over https\n")
	res, err := newTestOp(cfg, f.work).commitAndPush()
	if err != nil {
		t.Fatalf("push with PAT: %v", err)
	}
	if got := tgit(t, f.bare, "show", res.PushedBranch+":runbook.md"); got != "pushed over https" {
		t.Errorf("remote content = %q", got)
	}
	// The token was only in the environment: never written to .git/config.
	if cfgText := readFile(t, filepath.Join(f.work, ".git", "config")); strings.Contains(cfgText, pat) {
		t.Errorf(".git/config contains the token:\n%s", cfgText)
	}
}

func TestGitPushOverHTTPSWithGitHubApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CGI git server")
	}
	f := newGitFixture(t)
	const instToken = "ghs_installationTOKEN42"
	gitSrv := startGitHTTPServer(t, f.root, "x-access-token", instToken)
	key, keyPath := writeTestAppKey(t)
	api := newFakeGitHubAPI(t, &key.PublicKey, "777", instToken)

	cfg := DefaultGitConfig()
	cfg.URL = gitSrv.URL + "/runbooks.git"
	cfg.TimeoutSec = 30
	cfg.Auth = GitAuthConfig{Method: "app", AppID: "4242", InstallationID: "777", PrivateKeyPath: keyPath, APIURL: api.URL}

	writeFile(t, filepath.Join(f.work, "runbook.md"), "pushed by app\n")
	res, err := newTestOp(cfg, f.work).commitAndPush()
	if err != nil {
		t.Fatalf("push with GitHub App: %v", err)
	}
	if got := tgit(t, f.bare, "show", res.PushedBranch+":runbook.md"); got != "pushed by app" {
		t.Errorf("remote content = %q", got)
	}
	if api.tokenCalls() != 1 {
		t.Errorf("installation token minted %d times, want 1", api.tokenCalls())
	}
}

func TestGitAutoAuthFallsBackToPAT(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("CGI git server")
	}
	f := newGitFixture(t)
	const pat = "ghp_fallbackTOKEN"
	gitSrv := startGitHTTPServer(t, f.root, "x-access-token", pat)
	_, keyPath := writeTestAppKey(t)
	// An API that rejects every App request.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(api.Close)

	cfg := DefaultGitConfig()
	cfg.URL = gitSrv.URL + "/runbooks.git"
	cfg.Branch = "main"
	cfg.TimeoutSec = 30
	cfg.Auth = GitAuthConfig{Method: "auto", Token: pat, AppID: "1", InstallationID: "2", PrivateKeyPath: keyPath, APIURL: api.URL}

	res, err := newTestOp(cfg, f.work).pull()
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if len(res.Notes) == 0 || !strings.Contains(res.Notes[0], "Bad credentials") {
		t.Errorf("notes = %q, want the App failure explained", res.Notes)
	}
}
