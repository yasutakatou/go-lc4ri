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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeTestAppKey generates an RSA key and writes it as a PKCS#1 PEM file (the
// format GitHub issues App keys in).
func writeTestAppKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	path := filepath.Join(t.TempDir(), "app.private-key.pem")
	writeFile(t, path, string(pemBytes))
	return key, path
}

// verifyAppJWT checks an RS256 JWT against pub and returns its claims.
func verifyAppJWT(jwt string, pub *rsa.PublicKey) (map[string]any, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("want 3 parts, got %d", len(parts))
	}
	enc := base64.RawURLEncoding
	var header map[string]string
	hb, err := enc.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &header) != nil || header["alg"] != "RS256" {
		return nil, fmt.Errorf("bad header %q", hb)
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return nil, fmt.Errorf("signature: %v", err)
	}
	cb, err := enc.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(cb, &claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// fakeGitHubAPI mimics the two App endpoints the CLI calls, verifying the JWT
// on every request.
type fakeGitHubAPI struct {
	*httptest.Server
	mu        sync.Mutex
	tokens    int
	lookups   int
	lastPaths []string
}

func (f *fakeGitHubAPI) tokenCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens
}

func newFakeGitHubAPI(t *testing.T, pub *rsa.PublicKey, installationID, token string) *fakeGitHubAPI {
	t.Helper()
	f := &fakeGitHubAPI{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.lastPaths = append(f.lastPaths, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			http.Error(w, `{"message":"missing bearer"}`, http.StatusUnauthorized)
			return
		}
		if _, err := verifyAppJWT(jwt, pub); err != nil {
			http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Accept") != "application/vnd.github+json" {
			http.Error(w, `{"message":"bad accept"}`, http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/runbooks/installation":
			f.mu.Lock()
			f.lookups++
			f.mu.Unlock()
			fmt.Fprintf(w, `{"id": %s}`, installationID)
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/"+installationID+"/access_tokens":
			f.mu.Lock()
			f.tokens++
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token": %q, "expires_at": %q}`, token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		default:
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func TestMakeAppJWT(t *testing.T) {
	key, _ := writeTestAppKey(t)
	now := time.Unix(1_800_000_000, 0)

	jwt, err := makeAppJWT("123456", key, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifyAppJWT(jwt, &key.PublicKey)
	if err != nil {
		t.Fatalf("JWT does not verify: %v", err)
	}
	if iss, ok := claims["iss"].(float64); !ok || iss != 123456 {
		t.Errorf("iss = %#v, want the numeric App ID", claims["iss"])
	}
	iat, exp := claims["iat"].(float64), claims["exp"].(float64)
	if int64(iat) != now.Unix()-60 {
		t.Errorf("iat = %v, want now-60s (clock drift allowance)", iat)
	}
	if exp-iat > 600 || exp <= float64(now.Unix()) {
		t.Errorf("exp-iat = %v s, GitHub allows at most 600", exp-iat)
	}

	// A client ID is not numeric and stays a string.
	jwt, _ = makeAppJWT("Iv1.abc123", key, now)
	claims, _ = verifyAppJWT(jwt, &key.PublicKey)
	if claims["iss"] != "Iv1.abc123" {
		t.Errorf("iss = %#v, want the client ID string", claims["iss"])
	}
}

func TestLoadAppPrivateKeyFormats(t *testing.T) {
	key, path := writeTestAppKey(t)
	if _, err := loadAppPrivateKey(GitAuthConfig{PrivateKeyPath: path}); err != nil {
		t.Errorf("PKCS#1 file: %v", err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	inline := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	got, err := loadAppPrivateKey(GitAuthConfig{PrivateKey: inline, PrivateKeyPath: "/ignored/when/inline"})
	if err != nil {
		t.Fatalf("inline PKCS#8: %v", err)
	}
	if !got.Equal(key) {
		t.Error("inline key differs")
	}
	if _, err := loadAppPrivateKey(GitAuthConfig{PrivateKey: "not a pem"}); err == nil {
		t.Error("garbage accepted as a key")
	}
	if _, err := loadAppPrivateKey(GitAuthConfig{PrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
		t.Error("missing key file accepted")
	}
}

func TestAppTokenMintsAndCaches(t *testing.T) {
	key, keyPath := writeTestAppKey(t)
	api := newFakeGitHubAPI(t, &key.PublicKey, "31337", "ghs_minted")
	a := newGitAuth()
	ac := GitAuthConfig{Method: "app", AppID: "99", PrivateKeyPath: keyPath, APIURL: api.URL + "/"}

	// No installation ID: it is looked up from the remote's owner/repo.
	cred, err := a.credential(context.Background(), ac, "https://github.com/acme/runbooks.git")
	if err != nil {
		t.Fatalf("credential: %v", err)
	}
	if cred.Kind != "app" || cred.Token != "ghs_minted" || cred.Username != "x-access-token" {
		t.Errorf("credential = %+v", cred)
	}
	// The cached token is reused while valid.
	if _, err := a.credential(context.Background(), ac, "https://github.com/acme/runbooks.git"); err != nil {
		t.Fatal(err)
	}
	if api.tokenCalls() != 1 {
		t.Errorf("token minted %d times, want 1 (cached)", api.tokenCalls())
	}
	// …and re-minted once it is about to expire.
	a.now = func() time.Time { return time.Now().Add(59*time.Minute + 30*time.Second) }
	if _, err := a.credential(context.Background(), ac, "https://github.com/acme/runbooks.git"); err != nil {
		t.Fatal(err)
	}
	if api.tokenCalls() != 2 {
		t.Errorf("token minted %d times after expiry, want 2", api.tokenCalls())
	}

	// Unknown repository → a readable error naming it.
	_, err = a.credential(context.Background(), ac, "https://github.com/acme/other.git")
	if err == nil || !strings.Contains(err.Error(), "acme/other") || !strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want the failed lookup for acme/other explained", err)
	}
}

func TestCredentialSelection(t *testing.T) {
	key, keyPath := writeTestAppKey(t)
	api := newFakeGitHubAPI(t, &key.PublicKey, "5", "ghs_app")
	ctx := context.Background()
	remote := "https://github.com/acme/runbooks.git"
	app := GitAuthConfig{AppID: "1", InstallationID: "5", PrivateKeyPath: keyPath, APIURL: api.URL}

	cases := []struct {
		name     string
		ac       GitAuthConfig
		wantKind string
		wantTok  string
		wantErr  string
	}{
		{"none ignores tokens", GitAuthConfig{Method: "none", Token: "ghp_x"}, "none", "", ""},
		{"pat", GitAuthConfig{Method: "pat", Token: "ghp_x"}, "pat", "ghp_x", ""},
		{"pat without token", GitAuthConfig{Method: "pat"}, "", "", "no personal access token"},
		{"app", withMethod(app, "app"), "app", "ghs_app", ""},
		{"app unconfigured", GitAuthConfig{Method: "app", AppID: "1"}, "", "", "not both set"},
		{"auto prefers app", withToken(withMethod(app, "auto"), "ghp_x"), "app", "ghs_app", ""},
		{"auto pat only", GitAuthConfig{Method: "auto", Token: "ghp_x"}, "pat", "ghp_x", ""},
		{"auto nothing", GitAuthConfig{}, "none", "", ""},
		{"unknown", GitAuthConfig{Method: "ldap"}, "", "", "unknown auth method"},
	}
	for _, c := range cases {
		cred, err := newGitAuth().credential(ctx, c.ac, remote)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: err = %v, want %q", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if cred.Kind != c.wantKind || cred.Token != c.wantTok {
			t.Errorf("%s: got %+v, want kind %s token %q", c.name, cred, c.wantKind, c.wantTok)
		}
	}

	// A custom user name is used for the PAT.
	cred, _ := newGitAuth().credential(ctx, GitAuthConfig{Method: "pat", Token: "glpat", Username: "oauth2"}, remote)
	if cred.Username != "oauth2" {
		t.Errorf("username = %q, want oauth2", cred.Username)
	}
}

func withMethod(a GitAuthConfig, m string) GitAuthConfig  { a.Method = m; return a }
func withToken(a GitAuthConfig, tok string) GitAuthConfig { a.Token = tok; return a }

func TestGitAuthEnvScopesHeaderToHost(t *testing.T) {
	cred := gitCredential{Kind: "pat", Username: "x-access-token", Token: "ghp_secret"}
	env := gitAuthEnv(nil, cred, "https://github.com/acme/runbooks.git")
	want := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_secret")),
	}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Errorf("env =\n%s\nwant\n%s", strings.Join(env, "\n"), strings.Join(want, "\n"))
	}

	// Existing GIT_CONFIG_* entries in the environment are kept.
	env = gitAuthEnv([]string{"GIT_CONFIG_COUNT=2"}, cred, "https://ghe.example.com:8443/a/b")
	if env[0] != "GIT_CONFIG_COUNT=3" || !strings.HasPrefix(env[1], "GIT_CONFIG_KEY_2=http.https://ghe.example.com:8443/.extraHeader") {
		t.Errorf("env with existing count = %q", env)
	}

	if env := gitAuthEnv(nil, cred, "git@github.com:acme/runbooks.git"); env != nil {
		t.Errorf("SSH remote got a header: %q", env)
	}
	if env := gitAuthEnv(nil, gitCredential{Kind: "none"}, "https://github.com/a/b"); env != nil {
		t.Errorf("no token but env = %q", env)
	}
}

func TestRemoteURLParsing(t *testing.T) {
	cases := []struct {
		url, name, owner, repo, api string
	}{
		{"https://github.com/acme/runbooks.git", "runbooks", "acme", "runbooks", "https://api.github.com"},
		{"https://github.com/acme/runbooks", "runbooks", "acme", "runbooks", "https://api.github.com"},
		{"git@github.com:acme/runbooks.git", "runbooks", "acme", "runbooks", "https://api.github.com"},
		{"ssh://git@ghe.corp.example:2222/ops/infra.git", "infra", "ops", "infra", "https://ghe.corp.example/api/v3"},
		{"https://user:secret@ghe.corp.example/team/repo.git", "repo", "team", "repo", "https://ghe.corp.example/api/v3"},
		{"/srv/git/runbooks.git", "runbooks", "git", "runbooks", "https://api.github.com"},
		{`C:\repos\runbooks.git`, "runbooks", "repos", "runbooks", "https://api.github.com"},
	}
	for _, c := range cases {
		if got := repoNameFromURL(c.url); got != c.name {
			t.Errorf("repoNameFromURL(%q) = %q, want %q", c.url, got, c.name)
		}
		o, r, ok := ownerRepoFromURL(c.url)
		if !ok || o != c.owner || r != c.repo {
			t.Errorf("ownerRepoFromURL(%q) = %q, %q, %v", c.url, o, r, ok)
		}
		if got := githubAPIBase("", c.url); got != c.api {
			t.Errorf("githubAPIBase(%q) = %q, want %q", c.url, got, c.api)
		}
	}
	if got := githubAPIBase("https://api.example/v3/", "https://github.com/a/b"); got != "https://api.example/v3" {
		t.Errorf("configured API URL not honoured: %q", got)
	}
}

func TestRedactSecrets(t *testing.T) {
	in := "fatal: Authentication failed for 'https://bob:hunter2@github.com/a/b.git' using ghp_ABCDEF"
	got := redactSecrets(in, "ghp_ABCDEF", "")
	if strings.Contains(got, "hunter2") || strings.Contains(got, "ghp_ABCDEF") {
		t.Errorf("not redacted: %q", got)
	}
	if !strings.Contains(got, "https://***@github.com/a/b.git") {
		t.Errorf("URL credentials not masked: %q", got)
	}
}
