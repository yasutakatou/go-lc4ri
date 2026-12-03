package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// gitCredential is what one git operation authenticates with.
type gitCredential struct {
	Kind     string // "app", "pat" or "none"
	Username string
	Token    string
	Note     string // e.g. why the App was skipped in favour of the PAT
}

// appConfigured reports whether enough GitHub App settings are present to mint
// an installation token.
func (a GitAuthConfig) appConfigured() bool {
	return strings.TrimSpace(a.AppID) != "" &&
		(strings.TrimSpace(a.PrivateKey) != "" || strings.TrimSpace(a.PrivateKeyPath) != "")
}

// gitAuth resolves credentials for git operations and caches GitHub App
// installation tokens (valid for an hour) across operations.
type gitAuth struct {
	client *http.Client
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]cachedAppToken
}

type cachedAppToken struct {
	token   string
	expires time.Time
}

func newGitAuth() *gitAuth {
	return &gitAuth{
		client: &http.Client{Timeout: 30 * time.Second},
		now:    time.Now,
		cache:  map[string]cachedAppToken{},
	}
}

// credential picks the credential for remoteURL according to ac.Method:
//
//	none  no token; git's own credential helpers / SSH keys apply
//	pat   the personal access token
//	app   a GitHub App installation token
//	auto  the App if configured — falling back to the PAT when the App token
//	      cannot be obtained — otherwise the PAT, otherwise none
func (a *gitAuth) credential(ctx context.Context, ac GitAuthConfig, remoteURL string) (gitCredential, error) {
	user := strings.TrimSpace(ac.Username)
	if user == "" {
		user = defaultGitUsername
	}
	pat := strings.TrimSpace(ac.Token)
	method := strings.TrimSpace(ac.Method)
	if method == "" {
		method = defaultGitAuthMethod
	}
	switch method {
	case "none":
		return gitCredential{Kind: "none"}, nil
	case "pat":
		if pat == "" {
			return gitCredential{}, fmt.Errorf("auth method is \"pat\" but no personal access token is set (GO_LC4RI_GIT_TOKEN / git.auth.token)")
		}
		return gitCredential{Kind: "pat", Username: user, Token: pat}, nil
	case "app":
		if !ac.appConfigured() {
			return gitCredential{}, fmt.Errorf("auth method is \"app\" but the GitHub App ID and private key are not both set")
		}
		tok, err := a.appToken(ctx, ac, remoteURL)
		if err != nil {
			return gitCredential{}, fmt.Errorf("GitHub App: %v", err)
		}
		return gitCredential{Kind: "app", Username: "x-access-token", Token: tok}, nil
	case "auto":
		if ac.appConfigured() {
			tok, err := a.appToken(ctx, ac, remoteURL)
			if err == nil {
				return gitCredential{Kind: "app", Username: "x-access-token", Token: tok}, nil
			}
			if pat == "" {
				return gitCredential{}, fmt.Errorf("GitHub App: %v", err)
			}
			return gitCredential{Kind: "pat", Username: user, Token: pat,
				Note: "GitHub App token unavailable (" + err.Error() + "); used the personal access token"}, nil
		}
		if pat != "" {
			return gitCredential{Kind: "pat", Username: user, Token: pat}, nil
		}
		return gitCredential{Kind: "none"}, nil
	default:
		return gitCredential{}, fmt.Errorf("unknown auth method %q (want auto, app, pat or none)", method)
	}
}

// appToken returns a GitHub App installation access token, minting (and
// caching) a new one when there is no cached token valid for another minute.
func (a *gitAuth) appToken(ctx context.Context, ac GitAuthConfig, remoteURL string) (string, error) {
	key, err := loadAppPrivateKey(ac)
	if err != nil {
		return "", err
	}
	api := githubAPIBase(ac.APIURL, remoteURL)
	jwt, err := makeAppJWT(strings.TrimSpace(ac.AppID), key, a.now())
	if err != nil {
		return "", err
	}

	inst := strings.TrimSpace(ac.InstallationID)
	if inst == "" {
		owner, repo, ok := ownerRepoFromURL(remoteURL)
		if !ok {
			return "", fmt.Errorf("installation ID not set and the remote URL %q names no owner/repo to look it up", redactURL(remoteURL))
		}
		inst, err = a.lookupInstallation(ctx, api, jwt, owner, repo)
		if err != nil {
			return "", err
		}
	}

	cacheKey := api + "|" + strings.TrimSpace(ac.AppID) + "|" + inst
	a.mu.Lock()
	if c, ok := a.cache[cacheKey]; ok && a.now().Add(time.Minute).Before(c.expires) {
		a.mu.Unlock()
		return c.token, nil
	}
	a.mu.Unlock()

	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	endpoint := api + "/app/installations/" + url.PathEscape(inst) + "/access_tokens"
	if err := a.githubAPI(ctx, http.MethodPost, endpoint, jwt, http.StatusCreated, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", fmt.Errorf("%s returned no token", endpoint)
	}
	if out.ExpiresAt.IsZero() {
		out.ExpiresAt = a.now().Add(time.Hour)
	}
	a.mu.Lock()
	a.cache[cacheKey] = cachedAppToken{token: out.Token, expires: out.ExpiresAt}
	a.mu.Unlock()
	return out.Token, nil
}

// lookupInstallation finds the App's installation ID for owner/repo.
func (a *gitAuth) lookupInstallation(ctx context.Context, api, jwt, owner, repo string) (string, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	endpoint := api + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/installation"
	if err := a.githubAPI(ctx, http.MethodGet, endpoint, jwt, http.StatusOK, &out); err != nil {
		return "", fmt.Errorf("looking up the installation for %s/%s: %v", owner, repo, err)
	}
	if out.ID == 0 {
		return "", fmt.Errorf("no installation ID for %s/%s", owner, repo)
	}
	return strconv.FormatInt(out.ID, 10), nil
}

// githubAPI performs one App-authenticated REST call and decodes the JSON body.
func (a *gitAuth) githubAPI(ctx context.Context, method, endpoint, jwt string, want int, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "code-lc4ri")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != want {
		var e struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(body))
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		return fmt.Errorf("%s %s: HTTP %d: %s", method, endpoint, resp.StatusCode, truncateRunes(msg, 200))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s %s: decoding response: %v", method, endpoint, err)
	}
	return nil
}

// loadAppPrivateKey parses the App's RSA private key (PKCS#1, as GitHub issues
// it, or PKCS#8) from the inline PEM or the key file.
func loadAppPrivateKey(ac GitAuthConfig) (*rsa.PrivateKey, error) {
	data := []byte(ac.PrivateKey)
	src := "the private key"
	if strings.TrimSpace(ac.PrivateKey) == "" {
		path := expandHome(strings.TrimSpace(ac.PrivateKeyPath))
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading the private key: %v", err)
		}
		src = path
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not PEM encoded", src)
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: not an RSA private key: %v", src, err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an RSA private key", src)
	}
	return rk, nil
}

// makeAppJWT builds the RS256 JSON Web Token a GitHub App authenticates with:
// issued a minute in the past (clock drift) and valid for nine minutes (GitHub
// caps it at ten). A numeric App ID is emitted as a number, a client ID as a
// string.
func makeAppJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	if appID == "" {
		return "", fmt.Errorf("empty App ID")
	}
	var iss any = appID
	if n, err := strconv.ParseInt(appID, 10, 64); err == nil {
		iss = n
	}
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": iss,
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// githubAPIBase returns the REST API base URL: the configured one, or one
// derived from the remote's host (github.com → api.github.com, any other host
// is treated as GitHub Enterprise Server → https://HOST/api/v3).
func githubAPIBase(configured, remoteURL string) string {
	if s := strings.TrimRight(strings.TrimSpace(configured), "/"); s != "" {
		return s
	}
	host := remoteHost(remoteURL)
	if host == "" || strings.EqualFold(host, "github.com") || strings.EqualFold(host, "www.github.com") {
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v3"
}

// reSCPLike matches scp-style SSH remotes: [user@]host:path (no scheme).
var reSCPLike = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// remoteHost returns the host part of a remote URL (https, ssh:// or scp-like),
// or "" for a local path.
func remoteHost(remote string) string {
	remote = strings.TrimSpace(remote)
	if strings.Contains(remote, "://") {
		if u, err := url.Parse(remote); err == nil {
			return u.Hostname()
		}
		return ""
	}
	if isLocalPath(remote) {
		return ""
	}
	if m := reSCPLike.FindStringSubmatch(remote); m != nil {
		return m[1]
	}
	return ""
}

// remotePath returns the repository path of a remote URL ("owner/repo.git").
func remotePath(remote string) string {
	remote = strings.TrimSpace(remote)
	if strings.Contains(remote, "://") {
		if u, err := url.Parse(remote); err == nil {
			return strings.Trim(u.Path, "/")
		}
		return ""
	}
	if !isLocalPath(remote) {
		if m := reSCPLike.FindStringSubmatch(remote); m != nil {
			return strings.Trim(m[2], "/")
		}
	}
	return strings.Trim(strings.ReplaceAll(remote, `\`, "/"), "/")
}

// isLocalPath reports whether remote is a filesystem path rather than a URL:
// absolute / relative paths and Windows drive paths (C:\repo, which would
// otherwise look scp-like).
func isLocalPath(remote string) bool {
	if remote == "" {
		return true
	}
	if strings.HasPrefix(remote, "/") || strings.HasPrefix(remote, ".") || strings.HasPrefix(remote, "~") || strings.HasPrefix(remote, `\`) {
		return true
	}
	if len(remote) >= 2 && remote[1] == ':' && ((remote[0] >= 'a' && remote[0] <= 'z') || (remote[0] >= 'A' && remote[0] <= 'Z')) {
		return true
	}
	if i := strings.IndexAny(remote, ":/"); i < 0 || remote[i] == '/' {
		return true // "dir/repo" or "repo": no host part
	}
	return false
}

// ownerRepoFromURL extracts the last two path segments ("owner", "repo") of a
// remote URL, dropping a ".git" suffix.
func ownerRepoFromURL(remote string) (owner, repo string, ok bool) {
	parts := strings.Split(remotePath(remote), "/")
	if len(parts) < 2 {
		return "", "", false
	}
	owner = parts[len(parts)-2]
	repo = strings.TrimSuffix(parts[len(parts)-1], ".git")
	if owner == "" || repo == "" {
		return "", "", false
	}
	return owner, repo, true
}

// repoNameFromURL returns the repository name a remote URL points at
// ("https://github.com/acme/runbooks.git" → "runbooks"), or "".
func repoNameFromURL(remote string) string {
	p := remotePath(remote)
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	return strings.TrimSuffix(parts[len(parts)-1], ".git")
}

// isHTTPRemote reports whether git talks to remote over HTTP(S), the only
// transport the token header applies to.
func isHTTPRemote(remote string) bool {
	r := strings.ToLower(strings.TrimSpace(remote))
	return strings.HasPrefix(r, "https://") || strings.HasPrefix(r, "http://")
}

// gitAuthEnv returns the environment entries that make git send cred as an
// HTTP Basic Authorization header to remoteURL's host only. The header is
// passed through GIT_CONFIG_COUNT / GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n
// (git ≥ 2.31) rather than "-c" or the URL, so the token never shows up in the
// process list, in .git/config or in git's own messages. base is the
// environment being extended; an existing GIT_CONFIG_COUNT is respected.
func gitAuthEnv(base []string, cred gitCredential, remoteURL string) []string {
	if cred.Token == "" || !isHTTPRemote(remoteURL) {
		return nil
	}
	key := "http.extraHeader"
	if u, err := url.Parse(strings.TrimSpace(remoteURL)); err == nil && u.Host != "" {
		key = "http." + strings.ToLower(u.Scheme) + "://" + u.Host + "/.extraHeader"
	}
	user := cred.Username
	if user == "" {
		user = defaultGitUsername
	}
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + cred.Token))

	n := 0
	for _, kv := range base {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if c, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && c > 0 {
				n = c
			}
		}
	}
	return []string{
		"GIT_CONFIG_COUNT=" + strconv.Itoa(n+1),
		"GIT_CONFIG_KEY_" + strconv.Itoa(n) + "=" + key,
		"GIT_CONFIG_VALUE_" + strconv.Itoa(n) + "=Authorization: Basic " + basic,
	}
}

// reURLUserinfo matches credentials embedded in a URL (https://user:pass@host).
var reURLUserinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@\s]+@`)

// redactURL hides credentials embedded in a URL.
func redactURL(s string) string {
	return reURLUserinfo.ReplaceAllString(s, "${1}***@")
}

// redactSecrets removes every secret (and its Basic-auth encodings) from s, as
// well as URL-embedded credentials, before s is shown to the user.
func redactSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if len(sec) < 4 {
			continue
		}
		s = strings.ReplaceAll(s, sec, "***")
	}
	return redactURL(s)
}
