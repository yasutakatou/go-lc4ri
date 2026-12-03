package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// isolateHome points HOME (USERPROFILE on Windows) at a temp dir so
// ~/.go-lc4ri/config.json is the test's own, and returns the config path.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	return filepath.Join(home, ".go-lc4ri", "config.json")
}

// clearGitEnv unsets every GO_LC4RI_GIT* variable for the test.
func clearGitEnv(t *testing.T) {
	t.Helper()
	for _, s := range gitSettings {
		t.Setenv(s.env, "")
	}
	t.Setenv(envGitTimeout, "")
}

func TestGitConfigFromFileMergesOntoDefaults(t *testing.T) {
	p := isolateHome(t)
	writeFile(t, p, `{
  "timeout": 5000,
  "git": {
    "repository": "~/work/runbooks",
    "branch": "develop",
    "auth": { "method": "app", "appID": 123456, "installationID": "789", "privateKeyPath": "~/app.pem" }
  }
}`)
	cfg := LoadConfig()
	g := cfg.Git
	if g.Repository != "~/work/runbooks" || g.Branch != "develop" {
		t.Errorf("file values not loaded: %+v", g)
	}
	if g.Remote != "origin" || g.PullStrategy != "ff-only" || g.PushBranchTemplate != "{repo}-{date}-{time}" || g.TimeoutSec != 120 {
		t.Errorf("omitted keys lost their defaults: %+v", g)
	}
	if g.Auth.Method != "app" || g.Auth.AppID != "123456" || g.Auth.InstallationID != "789" || g.Auth.Username != "x-access-token" {
		t.Errorf("auth = %+v (numeric appID must be accepted)", g.Auth)
	}
	if cfg.Timeout != 5000 {
		t.Errorf("other settings disturbed: timeout = %d", cfg.Timeout)
	}

	// A malformed git section is ignored as a whole; the rest still loads.
	writeFile(t, p, `{"timeout": 7000, "git": {"branch": "x", "timeoutSec": "soon"}}`)
	cfg = LoadConfig()
	if cfg.Timeout != 7000 || cfg.Git.Branch != "" || cfg.Git.TimeoutSec != 120 {
		t.Errorf("malformed git section: timeout=%d git=%+v", cfg.Timeout, cfg.Git)
	}
}

func TestGeneratedConfigContainsGitSection(t *testing.T) {
	p := isolateHome(t)
	LoadConfig() // first run writes the template
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readFile(t, p)), &raw); err != nil {
		t.Fatal(err)
	}
	var g GitConfig
	if err := json.Unmarshal(raw["git"], &g); err != nil {
		t.Fatalf("generated config has no usable git section: %v\n%s", err, raw["git"])
	}
	if g.PushBranchTemplate == "" || g.Auth.Method != "auto" {
		t.Errorf("generated git section = %+v", g)
	}
}

func TestApplyGitEnvOverridesFile(t *testing.T) {
	file := DefaultGitConfig()
	file.Repository = "/from/file"
	file.Branch = "main"
	file.Auth.Token = "file-token"

	env := map[string]string{
		"GO_LC4RI_GIT_REPO":                    "/from/env",
		"GO_LC4RI_GIT_TOKEN":                   "env-token",
		"GO_LC4RI_GITHUB_APP_ID":               "42",
		"GO_LC4RI_GITHUB_APP_PRIVATE_KEY":      "-----BEGIN RSA PRIVATE KEY-----",
		"GO_LC4RI_GIT_PUSH_BRANCH":             "ops/{date}",
		"GO_LC4RI_GIT_TIMEOUT":                 "15",
		"GO_LC4RI_GITHUB_APP_INSTALLATION_ID":  "",
		"GO_LC4RI_GIT_BRANCH":                  "", // empty = not set: the file wins
		"GO_LC4RI_GITHUB_APP_PRIVATE_KEY_PATH": "/keys/app.pem",
	}
	g, set := applyGitEnv(file, func(k string) string { return env[k] })

	if g.Repository != "/from/env" || g.Auth.Token != "env-token" || g.Auth.AppID != "42" ||
		g.PushBranchTemplate != "ops/{date}" || g.TimeoutSec != 15 || g.Auth.PrivateKeyPath != "/keys/app.pem" ||
		!strings.HasPrefix(g.Auth.PrivateKey, "-----BEGIN") {
		t.Errorf("environment not applied: %+v", g)
	}
	if g.Branch != "main" {
		t.Errorf("empty variable overrode the file: branch = %q", g.Branch)
	}
	for _, k := range []string{"repository", "auth.token", "auth.appID", "pushBranchTemplate", "timeoutSec"} {
		if _, ok := set[k]; !ok {
			t.Errorf("override of %s not recorded (%v)", k, set)
		}
	}
	if _, ok := set["branch"]; ok {
		t.Error("an empty variable was recorded as an override")
	}
}

func TestGitConfigValidate(t *testing.T) {
	ok := DefaultGitConfig()
	if err := ok.validate(); err != nil {
		t.Errorf("defaults invalid: %v", err)
	}
	empty := GitConfig{} // blank fields fall back to defaults
	if err := empty.validate(); err != nil {
		t.Errorf("blank config invalid: %v", err)
	}
	bad := []GitConfig{
		{PullStrategy: "squash"},
		{Auth: GitAuthConfig{Method: "kerberos"}},
		{Auth: GitAuthConfig{Method: "pat"}},
		{Auth: GitAuthConfig{Method: "app", AppID: "1"}},
	}
	for _, g := range bad {
		if err := g.validate(); err == nil {
			t.Errorf("validate(%+v) = nil, want an error", g)
		}
	}
}

func TestGitConfigForSaveKeepsEnvOnlyValuesOutOfTheFile(t *testing.T) {
	file := DefaultGitConfig()
	file.Branch = "main"
	current := file
	current.Auth.Token = "env-token" // injected by the environment, untouched in the form
	current.Repository = "/env/repo" // injected, then changed in the form
	current.Branch = "release"       // changed in the form
	fromEnv := map[string]string{"auth.token": "env-token", "repository": "/env/original"}

	out := gitConfigForSave(current, file, fromEnv)
	if out.Auth.Token != "" {
		t.Errorf("environment-only token would be saved: %q", out.Auth.Token)
	}
	if out.Repository != "/env/repo" {
		t.Errorf("a value edited in the form was dropped: %q", out.Repository)
	}
	if out.Branch != "release" {
		t.Errorf("branch = %q, want the form's value", out.Branch)
	}
}

func TestSaveGitConfigFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	writeFile(t, p, `{
  "timeout": 10000,
  "dangerousPatterns": ["rm\\s+-rf\\s+/", "curl .*\\| *sh", "a<b>&c"],
  "keybindings": {"run": "F5"}
}`)
	g := DefaultGitConfig()
	g.Branch = "develop"
	if err := saveGitConfigFile(p, g); err != nil {
		t.Fatal(err)
	}
	text := readFile(t, p)
	// Existing keys keep their order and values; git is appended.
	iT, iD, iK, iG := strings.Index(text, `"timeout"`), strings.Index(text, `"dangerousPatterns"`), strings.Index(text, `"keybindings"`), strings.Index(text, `"git"`)
	if !(iT >= 0 && iT < iD && iD < iK && iK < iG) {
		t.Errorf("key order not preserved:\n%s", text)
	}
	if !strings.Contains(text, `a<b>&c`) {
		t.Errorf("HTML characters were escaped:\n%s", text)
	}
	var back Config
	if err := json.Unmarshal([]byte(text), &back); err != nil {
		t.Fatalf("written file is not valid JSON: %v\n%s", err, text)
	}
	if back.Git.Branch != "develop" || back.Timeout != 10000 || len(back.DangerousPatterns) != 3 {
		t.Errorf("round trip = %+v", back)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
			t.Errorf("mode without secrets = %v", fi.Mode().Perm())
		}
	}

	// Saving again replaces the section in place, and a token makes the file private.
	g.Auth.Token = "ghp_saved"
	if err := saveGitConfigFile(p, g); err != nil {
		t.Fatal(err)
	}
	text = readFile(t, p)
	if strings.Count(text, `"git"`) != 1 || !strings.Contains(text, "ghp_saved") {
		t.Errorf("second save:\n%s", text)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode with a token = %v, want 0600", fi.Mode().Perm())
		}
	}

	// A file that does not parse is never overwritten.
	writeFile(t, p, `{"timeout": 10000,,}`)
	if err := saveGitConfigFile(p, g); err == nil {
		t.Error("malformed config was overwritten")
	}
	if readFile(t, p) != `{"timeout": 10000,,}` {
		t.Error("malformed config content changed")
	}

	// A missing file is created.
	fresh := filepath.Join(dir, "sub", "config.json")
	if err := saveGitConfigFile(fresh, g); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, fresh), `"develop"`) {
		t.Error("new file lacks the git section")
	}
}

func TestGitKeybindingDefaults(t *testing.T) {
	keys, err := resolveKeybindings(nil)
	if err != nil {
		t.Fatalf("defaults conflict: %v", err)
	}
	for action, want := range map[string]string{actGitPull: "F4", actGitPush: "F12", actGitSettings: "Ctrl-G"} {
		if keys[action].label != want {
			t.Errorf("%s bound to %q, want %q", action, keys[action].label, want)
		}
	}
	// Pull and push can be rebound, but never to the same key.
	if _, err := resolveKeybindings(map[string]string{actGitPull: "F11", actGitPush: "Ctrl-T"}); err != nil {
		t.Errorf("rebinding git keys: %v", err)
	}
	if _, err := resolveKeybindings(map[string]string{actGitPush: "F4"}); err == nil {
		t.Error("gitPush and gitPull on the same key was accepted")
	}
}
