package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// GitConfig is the "git" section of ~/.go-lc4ri/config.json: the repository
// the TUI's pull (gitPull) and commit-and-push (gitPush) shortcuts act on, and
// how to authenticate against its remote.
//
// Every value can come from three places, later ones winning:
//
//	config.json "git" section  <  GO_LC4RI_GIT_* environment variables  <  in-app settings form
type GitConfig struct {
	// Repository is the local working copy. "" = the repository containing the
	// runbook. A relative path is resolved against the runbook's directory.
	Repository string `json:"repository"`
	// URL is the remote to pull from / push to. "" = the named Remote's URL.
	// When set and Repository does not exist yet, the pull shortcut clones it.
	URL string `json:"url"`
	// Remote is the named remote used when URL is empty.
	Remote string `json:"remote"`
	// Branch is the branch the pull shortcut checks out and pulls.
	// "" = the currently checked-out branch.
	Branch string `json:"branch"`
	// PullStrategy is how fetched commits are integrated: ff-only | merge | rebase.
	PullStrategy string `json:"pullStrategy"`
	// PushBranchTemplate generates the branch the push shortcut pushes to.
	// Placeholders: {repo} {branch} {date} {time} {user} {file}.
	PushBranchTemplate string `json:"pushBranchTemplate"`
	// CommitMessage is the commit message template (same placeholders plus
	// {pushBranch}).
	CommitMessage string `json:"commitMessage"`
	// TimeoutSec bounds every git invocation (network operations included).
	TimeoutSec int `json:"timeoutSec"`
	// Auth selects and configures the credentials sent to an HTTPS remote.
	Auth GitAuthConfig `json:"auth"`
}

// GitAuthConfig configures how git authenticates to an HTTPS remote: a GitHub
// App installation token, a personal access token, or neither (git's own
// credential helpers / SSH keys).
type GitAuthConfig struct {
	// Method is auto | app | pat | none. "auto" uses the GitHub App when one is
	// configured (falling back to the PAT if the App token cannot be obtained),
	// otherwise the PAT, otherwise nothing.
	Method string `json:"method"`
	// Username is the HTTP Basic user name sent with the token.
	Username string `json:"username"`
	// Token is a personal access token (classic or fine-grained).
	Token string `json:"token"`
	// AppID is the GitHub App's ID (or client ID); a JSON number is accepted.
	AppID string `json:"appID"`
	// InstallationID is the App installation to mint tokens for. "" = looked up
	// from the remote's owner/repo.
	InstallationID string `json:"installationID"`
	// PrivateKeyPath is the App's PEM private key file.
	PrivateKeyPath string `json:"privateKeyPath"`
	// PrivateKey is the PEM private key itself (meant for CI secrets via the
	// environment; prefer PrivateKeyPath in the config file).
	PrivateKey string `json:"privateKey"`
	// APIURL is the GitHub REST API base. "" = derived from the remote host
	// (https://api.github.com, or https://HOST/api/v3 for GitHub Enterprise).
	APIURL string `json:"apiURL"`
}

// UnmarshalJSON accepts appID / installationID written either as JSON strings
// or as numbers, since GitHub shows both as plain integers.
func (a *GitAuthConfig) UnmarshalJSON(b []byte) error {
	type plain GitAuthConfig
	aux := struct {
		*plain
		AppID          json.RawMessage `json:"appID"`
		InstallationID json.RawMessage `json:"installationID"`
	}{plain: (*plain)(a)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	var err error
	if a.AppID, err = flexString(aux.AppID, a.AppID); err != nil {
		return fmt.Errorf("auth.appID: %v", err)
	}
	if a.InstallationID, err = flexString(aux.InstallationID, a.InstallationID); err != nil {
		return fmt.Errorf("auth.installationID: %v", err)
	}
	return nil
}

// flexString decodes a JSON string or number into a string; an absent or null
// value keeps prev.
func flexString(raw json.RawMessage, prev string) (string, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return prev, nil
	}
	if s[0] == '"' {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return prev, err
		}
		return v, nil
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return prev, fmt.Errorf("want a string or an integer, got %s", s)
	}
	return s, nil
}

const (
	defaultGitRemote        = "origin"
	defaultGitPullStrategy  = "ff-only"
	defaultGitPushTemplate  = "{repo}-{date}-{time}"
	defaultGitCommitMessage = "code-lc4ri: update {file} ({date} {time})"
	defaultGitTimeoutSec    = 120
	defaultGitAuthMethod    = "auto"
	defaultGitUsername      = "x-access-token"
)

var (
	gitPullStrategies = []string{"ff-only", "merge", "rebase"}
	gitAuthMethods    = []string{"auto", "app", "pat", "none"}
)

// DefaultGitConfig returns the built-in git settings written to a freshly
// generated config.json.
func DefaultGitConfig() GitConfig {
	return GitConfig{
		Remote:             defaultGitRemote,
		PullStrategy:       defaultGitPullStrategy,
		PushBranchTemplate: defaultGitPushTemplate,
		CommitMessage:      defaultGitCommitMessage,
		TimeoutSec:         defaultGitTimeoutSec,
		Auth: GitAuthConfig{
			Method:   defaultGitAuthMethod,
			Username: defaultGitUsername,
		},
	}
}

// withDefaults fills every empty setting with its built-in default, so
// clearing a field (in the file, the environment or the form) restores the
// default instead of breaking the operation.
func (g GitConfig) withDefaults() GitConfig {
	d := DefaultGitConfig()
	if strings.TrimSpace(g.Remote) == "" {
		g.Remote = d.Remote
	}
	if strings.TrimSpace(g.PullStrategy) == "" {
		g.PullStrategy = d.PullStrategy
	}
	if strings.TrimSpace(g.PushBranchTemplate) == "" {
		g.PushBranchTemplate = d.PushBranchTemplate
	}
	if strings.TrimSpace(g.CommitMessage) == "" {
		g.CommitMessage = d.CommitMessage
	}
	if g.TimeoutSec <= 0 {
		g.TimeoutSec = d.TimeoutSec
	}
	if strings.TrimSpace(g.Auth.Method) == "" {
		g.Auth.Method = d.Auth.Method
	}
	if strings.TrimSpace(g.Auth.Username) == "" {
		g.Auth.Username = d.Auth.Username
	}
	return g
}

// validate rejects settings no operation could act on.
func (g GitConfig) validate() error {
	g = g.withDefaults()
	if !slices.Contains(gitPullStrategies, g.PullStrategy) {
		return fmt.Errorf("git.pullStrategy %q: want one of %s", g.PullStrategy, strings.Join(gitPullStrategies, ", "))
	}
	if !slices.Contains(gitAuthMethods, g.Auth.Method) {
		return fmt.Errorf("git.auth.method %q: want one of %s", g.Auth.Method, strings.Join(gitAuthMethods, ", "))
	}
	if g.Auth.Method == "pat" && strings.TrimSpace(g.Auth.Token) == "" {
		return fmt.Errorf("git.auth.method is \"pat\" but no personal access token is set")
	}
	if g.Auth.Method == "app" && !g.Auth.appConfigured() {
		return fmt.Errorf("git.auth.method is \"app\" but the GitHub App ID and private key are not both set")
	}
	return nil
}

// gitSetting describes one string setting once, for the environment overlay,
// the in-app form and the config-file writer alike.
type gitSetting struct {
	key     string   // JSON path under "git" (documentation / env bookkeeping)
	env     string   // environment variable that overrides it
	label   string   // settings-form label; "" = not shown in the form
	secret  bool     // masked in the form, redacted from git output
	options []string // non-nil: chosen from a drop-down
	ptr     func(*GitConfig) *string
}

var gitSettings = []gitSetting{
	{key: "repository", env: "GO_LC4RI_GIT_REPO", label: "Repository (local path)",
		ptr: func(g *GitConfig) *string { return &g.Repository }},
	{key: "url", env: "GO_LC4RI_GIT_URL", label: "Remote URL",
		ptr: func(g *GitConfig) *string { return &g.URL }},
	{key: "remote", env: "GO_LC4RI_GIT_REMOTE", label: "Remote name",
		ptr: func(g *GitConfig) *string { return &g.Remote }},
	{key: "branch", env: "GO_LC4RI_GIT_BRANCH", label: "Pull branch",
		ptr: func(g *GitConfig) *string { return &g.Branch }},
	{key: "pullStrategy", env: "GO_LC4RI_GIT_PULL_STRATEGY", label: "Pull strategy", options: gitPullStrategies,
		ptr: func(g *GitConfig) *string { return &g.PullStrategy }},
	{key: "pushBranchTemplate", env: "GO_LC4RI_GIT_PUSH_BRANCH", label: "Push branch template",
		ptr: func(g *GitConfig) *string { return &g.PushBranchTemplate }},
	{key: "commitMessage", env: "GO_LC4RI_GIT_COMMIT_MESSAGE", label: "Commit message",
		ptr: func(g *GitConfig) *string { return &g.CommitMessage }},
	{key: "auth.method", env: "GO_LC4RI_GIT_AUTH", label: "Auth method", options: gitAuthMethods,
		ptr: func(g *GitConfig) *string { return &g.Auth.Method }},
	{key: "auth.username", env: "GO_LC4RI_GIT_USERNAME", label: "Auth user name",
		ptr: func(g *GitConfig) *string { return &g.Auth.Username }},
	{key: "auth.token", env: "GO_LC4RI_GIT_TOKEN", label: "Personal access token", secret: true,
		ptr: func(g *GitConfig) *string { return &g.Auth.Token }},
	{key: "auth.appID", env: "GO_LC4RI_GITHUB_APP_ID", label: "GitHub App ID",
		ptr: func(g *GitConfig) *string { return &g.Auth.AppID }},
	{key: "auth.installationID", env: "GO_LC4RI_GITHUB_APP_INSTALLATION_ID", label: "App installation ID",
		ptr: func(g *GitConfig) *string { return &g.Auth.InstallationID }},
	{key: "auth.privateKeyPath", env: "GO_LC4RI_GITHUB_APP_PRIVATE_KEY_PATH", label: "App private key path",
		ptr: func(g *GitConfig) *string { return &g.Auth.PrivateKeyPath }},
	{key: "auth.privateKey", env: "GO_LC4RI_GITHUB_APP_PRIVATE_KEY", secret: true,
		ptr: func(g *GitConfig) *string { return &g.Auth.PrivateKey }},
	{key: "auth.apiURL", env: "GO_LC4RI_GITHUB_API_URL", label: "GitHub API URL",
		ptr: func(g *GitConfig) *string { return &g.Auth.APIURL }},
}

// envGitTimeout is the environment variable for GitConfig.TimeoutSec (the one
// non-string setting, so it is not part of gitSettings).
const envGitTimeout = "GO_LC4RI_GIT_TIMEOUT"

// applyGitEnv overlays the GO_LC4RI_GIT_* / GO_LC4RI_GITHUB_* environment
// variables onto g. Only non-empty variables take effect. The second result
// maps each overridden setting key to the value the environment supplied, so a
// later "save to config.json" can avoid persisting environment-only secrets.
func applyGitEnv(g GitConfig, getenv func(string) string) (GitConfig, map[string]string) {
	set := map[string]string{}
	for _, s := range gitSettings {
		if v := getenv(s.env); v != "" {
			*s.ptr(&g) = v
			set[s.key] = v
		}
	}
	if v := strings.TrimSpace(getenv(envGitTimeout)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			g.TimeoutSec = n
			set["timeoutSec"] = v
		}
	}
	return g, set
}

// gitConfigForSave returns the settings to write to config.json: current, but
// with every value that still equals what the environment injected replaced by
// the file's own value — so saving from the form never copies a token that
// only lives in an environment variable into the file.
func gitConfigForSave(current, file GitConfig, fromEnv map[string]string) GitConfig {
	out := current
	for _, s := range gitSettings {
		if ev, ok := fromEnv[s.key]; ok && *s.ptr(&out) == ev {
			*s.ptr(&out) = *s.ptr(&file)
		}
	}
	if ev, ok := fromEnv["timeoutSec"]; ok && strconv.Itoa(out.TimeoutSec) == ev {
		out.TimeoutSec = file.TimeoutSec
	}
	return out
}

// saveGitConfigFile writes g as the "git" section of the config file at path,
// keeping every other top-level key — and the keys' order — as it was. A file
// that exists but does not parse is left untouched (an error is returned)
// rather than clobbered. When the section holds a secret the file is made
// private (0600).
func saveGitConfigFile(path string, g GitConfig) error {
	if path == "" {
		return fmt.Errorf("no config path (home directory unknown)")
	}
	var keys []string
	vals := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil && len(bytes.TrimSpace(data)) > 0:
		keys, vals, err = orderedTopLevel(data)
		if err != nil {
			return fmt.Errorf("%s is not valid JSON (%v); not overwriting it", path, err)
		}
	case err != nil && !os.IsNotExist(err):
		return err
	}

	// Encode without HTML escaping so <, > and & stay readable.
	var sec bytes.Buffer
	enc := json.NewEncoder(&sec)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(g); err != nil {
		return err
	}
	section := json.RawMessage(bytes.TrimSpace(sec.Bytes()))
	if _, ok := vals["git"]; !ok {
		keys = append(keys, "git")
	}
	vals["git"] = section

	var buf bytes.Buffer
	buf.WriteString("{\n")
	for i, k := range keys {
		kb, _ := json.Marshal(k)
		var vb bytes.Buffer
		if err := json.Indent(&vb, vals[k], "  ", "  "); err != nil {
			return err
		}
		buf.WriteString("  ")
		buf.Write(kb)
		buf.WriteString(": ")
		buf.Write(vb.Bytes())
		if i < len(keys)-1 {
			buf.WriteString(",")
		}
		buf.WriteString("\n")
	}
	buf.WriteString("}\n")
	out := buf.Bytes()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if g.Auth.Token != "" || g.Auth.PrivateKey != "" {
		mode = 0o600
	}
	if err := os.WriteFile(path, out, mode); err != nil {
		return err
	}
	// WriteFile keeps an existing file's permissions; tighten them explicitly.
	if mode == 0o600 {
		return os.Chmod(path, mode)
	}
	return nil
}

// orderedTopLevel splits a JSON object into its keys (in document order) and
// raw values.
func orderedTopLevel(data []byte) ([]string, map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, nil, fmt.Errorf("top level is not an object")
	}
	var keys []string
	vals := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		k, ok := tok.(string)
		if !ok {
			return nil, nil, fmt.Errorf("unexpected token %v", tok)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		if _, dup := vals[k]; !dup {
			keys = append(keys, k)
		}
		vals[k] = v
	}
	if _, err := dec.Token(); err != nil { // closing brace
		return nil, nil, err
	}
	return keys, vals, nil
}

// expandHome expands a leading "~/" (or a bare "~") to the home directory.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}
