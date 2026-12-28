package ghapi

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
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yasyf/cc-context/internal/render"
)

const testClientID = "Iv-test"

var testAppKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func testAppPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testAppKey())})
}

type fakeGitHub struct {
	t         *testing.T
	installed map[string]int64
	expiresIn time.Duration
	now       func() time.Time
	lookups   atomic.Int32
	mints     atomic.Int32
	mu        sync.Mutex
	seen      []string
	data      func(w http.ResponseWriter, r *http.Request)
}

func newFakeGitHub(t *testing.T) (*fakeGitHub, *httptest.Server) {
	t.Helper()
	f := &fakeGitHub{t: t, installed: map[string]int64{"o/r": 7}, expiresIn: time.Hour, now: time.Now}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return f, ts
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/installation"):
		f.verifyJWT(r)
		f.lookups.Add(1)
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/installation")
		id, ok := f.installed[repo]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"message":"Not Found"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":%d}`, id)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/app/installations/"):
		f.verifyJWT(r)
		_, _ = fmt.Fprint(w, `{"permissions":{"contents":"write","pull_requests":"write","checks":"read","workflows":"write"}}`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
		f.verifyJWT(r)
		var req struct {
			Permissions map[string]string `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			f.t.Errorf("decode token request: %v", err)
		}
		want := map[string]string{"contents": "read", "pull_requests": "read", "checks": "read"}
		if !maps.Equal(req.Permissions, want) {
			f.t.Errorf("token request permissions = %v, want %v", req.Permissions, want)
		}
		n := f.mints.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       fmt.Sprintf("app-%d", n),
			"expires_at":  f.now().Add(f.expiresIn).UTC().Format(time.RFC3339),
			"permissions": want,
		})
	default:
		f.mu.Lock()
		f.seen = append(f.seen, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		f.mu.Unlock()
		if f.data != nil {
			f.data(w, r)
			return
		}
		if r.URL.Path == "/graphql" {
			_, _ = fmt.Fprint(w, `{"data":{}}`)
			return
		}
		_, _ = fmt.Fprint(w, `[]`)
	}
}

func (f *fakeGitHub) verifyJWT(r *http.Request) {
	f.t.Helper()
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		f.t.Errorf("%s %s: authorization is not a JWT", r.Method, r.URL.Path)
		return
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		f.t.Errorf("decode jwt signature: %v", err)
		return
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testAppKey().PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		f.t.Errorf("jwt signature does not verify: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		f.t.Errorf("decode jwt claims: %v", err)
		return
	}
	var claims struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		f.t.Errorf("parse jwt claims: %v", err)
	}
	if claims.Iss != testClientID || claims.Exp-claims.Iat != int64((appJWTLifetime+appJWTBackdate)/time.Second) {
		f.t.Errorf("jwt claims = %+v, want iss %s and a 10m lifetime", claims, testClientID)
	}
}

func (f *fakeGitHub) tokensSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

func testAppSource(base, dir string) *appSource {
	src := newAppSource(appConfig{Name: "test-app", ClientID: testClientID}, base, dir)
	src.key = func(context.Context) ([]byte, error) { return testAppPEM(), nil }
	return src
}

func appClient(base string, src *appSource) *Client {
	c := testClient(base, fixedToken("user-token"))
	c.apps = &appLoader{load: func(context.Context) (*appSource, error) { return src, nil }}
	return c
}

func TestReadsUseTheInstallationTokenAndShareItsCache(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	dir := t.TempDir()
	ctx := context.Background()

	for range 2 {
		c := appClient(ts.URL, testAppSource(ts.URL, dir)).ForRepo("O/R")
		if _, err := Paginate[item](ctx, c, "/repos/o/r/pulls"); err != nil {
			t.Fatalf("Paginate: %v", err)
		}
	}
	if got := f.tokensSeen(); len(got) != 2 || got[0] != "app-1" || got[1] != "app-1" {
		t.Errorf("tokens = %v, want [app-1 app-1]", got)
	}
	if f.lookups.Load() != 1 || f.mints.Load() != 1 {
		t.Errorf("lookups, mints = %d, %d, want 1, 1: a second process must read the shared cache", f.lookups.Load(), f.mints.Load())
	}
	info, err := os.Stat(filepath.Join(dir, "7.json"))
	if err != nil {
		t.Fatalf("stat token cache: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("token cache mode = %o, want 600", perm)
	}
}

func TestATokenNearExpiryIsMintedAgain(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	src := testAppSource(ts.URL, t.TempDir())
	c := appClient(ts.URL, src).ForRepo("o/r")

	for _, at := range []time.Time{time.Now(), time.Now().Add(time.Hour - AppRefreshMargin + time.Minute)} {
		src.now = func() time.Time { return at }
		f.now = src.now
		if _, err := Paginate[item](context.Background(), c, "/repos/o/r/pulls"); err != nil {
			t.Fatalf("Paginate: %v", err)
		}
	}
	if got := f.tokensSeen(); strings.Join(got, ",") != "app-1,app-2" {
		t.Errorf("tokens = %v, want the second read on a fresh mint", got)
	}
}

func TestAWatchTokenNeedsTheWatchMargin(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	f.expiresIn = 30 * time.Minute
	c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r")
	ctx := context.Background()

	short, _, err := c.AppToken(ctx, AppRefreshMargin)
	if err != nil || short != "app-1" {
		t.Fatalf("AppToken(refresh) = %q, %v, want app-1", short, err)
	}
	long, expires, err := c.AppToken(ctx, AppWatchMargin)
	if err != nil || long != "app-2" {
		t.Fatalf("AppToken(watch) = %q, %v, want a fresh app-2", long, err)
	}
	if expires.IsZero() {
		t.Error("AppToken returned no expiry")
	}
}

func TestReadsStayOnTheUserToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		repo  string
		ctx   func(context.Context) context.Context
		key   func(context.Context) ([]byte, error)
		query string
	}{
		{name: "app not installed on the repository", repo: "o/elsewhere"},
		{name: "client bound to no repository"},
		{name: "graphql mutation", repo: "o/r", query: "mutation { addComment { clientMutationId } }"},
		{name: "GH_TOKEN set by the caller", repo: "o/r", ctx: func(ctx context.Context) context.Context {
			return render.WithEnv(ctx, "GH_TOKEN=pinned")
		}},
		{name: "minting fails", repo: "o/r", key: func(context.Context) ([]byte, error) {
			return nil, errors.New("aws sso session expired")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, ts := newFakeGitHub(t)
			src := testAppSource(ts.URL, t.TempDir())
			if tt.key != nil {
				src.key = tt.key
			}
			c := appClient(ts.URL, src)
			if tt.repo != "" {
				c = c.ForRepo(tt.repo)
			}
			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx(ctx)
			}
			var err error
			if tt.query != "" {
				_, err = GraphQL[struct{}](ctx, c, tt.query, nil)
			} else {
				_, err = Paginate[item](ctx, c, "/repos/o/r/pulls")
			}
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if got := f.tokensSeen(); len(got) != 1 || got[0] != "user-token" {
				t.Errorf("tokens = %v, want [user-token]", got)
			}
			if f.mints.Load() != 0 {
				t.Errorf("mints = %d, want 0", f.mints.Load())
			}
		})
	}
}

func TestANegativeInstallationLookupIsCached(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	dir := t.TempDir()
	for range 2 {
		c := appClient(ts.URL, testAppSource(ts.URL, dir)).ForRepo("o/elsewhere")
		if _, err := Paginate[item](context.Background(), c, "/repos/o/elsewhere/pulls"); err != nil {
			t.Fatalf("Paginate: %v", err)
		}
	}
	if n := f.lookups.Load(); n != 1 {
		t.Errorf("lookups = %d, want 1", n)
	}
}

func TestAnIntegrationDenialFallsBackToTheUser(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer app-") {
			if r.URL.Path == "/graphql" {
				_, _ = fmt.Fprint(w, `{"data":null,"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]}`)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		if r.URL.Path == "/graphql" {
			_, _ = fmt.Fprint(w, `{"data":{"ok":true}}`)
			return
		}
		_, _ = fmt.Fprint(w, `[{"number":1}]`)
	}
	c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r")
	ctx := context.Background()

	items, err := Paginate[item](ctx, c, "/repos/o/r/code-scanning/alerts")
	if err != nil || len(items) != 1 {
		t.Fatalf("Paginate = %v, %v, want one item read as the user", items, err)
	}
	got, err := GraphQL[struct {
		OK bool `json:"ok"`
	}](ctx, c, "query { ok }", nil)
	if err != nil || !got.OK {
		t.Fatalf("GraphQL = %+v, %v, want ok read as the user", got, err)
	}
	want := []string{"app-1", "user-token", "app-1", "user-token"}
	if seen := f.tokensSeen(); strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("tokens = %v, want %v", seen, want)
	}
}

func TestAnAppTokenDrawingA401IsMintedPast(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer app-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"message":"Bad credentials"}`)
			return
		}
		_, _ = fmt.Fprint(w, `[]`)
	}
	c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r")
	if _, err := Paginate[item](context.Background(), c, "/repos/o/r/pulls"); err != nil {
		t.Fatalf("Paginate: %v", err)
	}
	if got := f.tokensSeen(); strings.Join(got, ",") != "app-1,app-2" {
		t.Errorf("tokens = %v, want [app-1 app-2]", got)
	}
}

func TestAuthReportsBothIdentities(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer user-token" {
			_, _ = fmt.Fprint(w, `{"data":{"viewer":{"login":"octocat"},"rateLimit":{"limit":5000,"remaining":4000,"resetAt":"2026-10-01T20:00:00Z"}}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"limit":10000,"remaining":9999,"resetAt":"2026-10-01T20:30:00Z"}}}`)
	}
	src := testAppSource(ts.URL, t.TempDir())
	ctx := context.Background()

	auth, err := appClient(ts.URL, src).ForRepo("o/r").Auth(ctx)
	if err != nil {
		t.Fatalf("Auth: %v", err)
	}
	if auth.Reads.Kind != IdentityApp || auth.Reads.Name != "test-app" || auth.Reads.Installation != 7 || auth.Reads.Quota.Remaining != 9999 {
		t.Errorf("reads = %+v, want app test-app on installation 7 with 9999 left", auth.Reads)
	}
	if auth.Writes.Kind != IdentityUser || auth.Writes.Name != "octocat" || auth.Writes.Quota.Remaining != 4000 {
		t.Errorf("writes = %+v, want user octocat with 4000 left", auth.Writes)
	}

	other, err := appClient(ts.URL, src).ForRepo("o/elsewhere").Auth(ctx)
	if err != nil {
		t.Fatalf("Auth: %v", err)
	}
	if other.Reads.Kind != IdentityUser || other.Reason != "test-app is not installed on o/elsewhere" {
		t.Errorf("auth = %+v, want reads on the user with the reason named", other)
	}
}

func TestAuthReportsASpentUserQuota(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	reset := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer user-token":
			_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"limit":10000,"remaining":9999,"resetAt":"2026-10-01T20:30:00Z"}}}`)
		case r.URL.Path == "/user":
			_, _ = fmt.Fprint(w, `{"login":"octocat"}`)
		default:
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			_, _ = fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMIT","message":"API rate limit already exceeded for user ID 1."}]}`)
		}
	}

	auth, err := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r").Auth(context.Background())
	if err != nil {
		t.Fatalf("Auth: %v", err)
	}
	if auth.Writes.Name != "octocat" || auth.Writes.Quota.Limit != 5000 || auth.Writes.Quota.Remaining != 0 {
		t.Errorf("writes = %+v, want user octocat with 0 of 5000 left", auth.Writes)
	}
	if got := auth.Writes.Quota.ResetAt; got.Sub(reset).Abs() > 2*time.Second {
		t.Errorf("resetAt = %v, want about %v", got, reset)
	}
	if auth.Reads.Kind != IdentityApp || auth.Reads.Quota.Remaining != 9999 {
		t.Errorf("reads = %+v, want the app with 9999 left", auth.Reads)
	}
}

func TestLoadAppConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		body    string
		want    *appConfig
		wantErr bool
	}{
		{name: "absent"},
		{
			name: "complete",
			body: "name = \"example-app\"\nclient_id = \"Iv1\"\nprivate_key_command = [\"cat\", \"key.pem\"]\n",
			want: &appConfig{Name: "example-app", ClientID: "Iv1", PrivateKeyCommand: []string{"cat", "key.pem"}},
		},
		{
			name: "name defaults to the client id",
			body: "client_id = \"Iv1\"\nprivate_key_command = [\"cat\"]\n",
			want: &appConfig{Name: "Iv1", ClientID: "Iv1", PrivateKeyCommand: []string{"cat"}},
		},
		{name: "missing the key command", body: "client_id = \"Iv1\"\n", wantErr: true},
		{name: "malformed", body: "client_id = [", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			xdg := t.TempDir()
			if tt.body != "" {
				path := filepath.Join(xdg, "ccx", "github-app.toml")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tt.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := loadAppConfig(render.WithEnv(context.Background(), "XDG_CONFIG_HOME="+xdg))
			if (err != nil) != tt.wantErr {
				t.Fatalf("loadAppConfig error = %v, wantErr %v", err, tt.wantErr)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("loadAppConfig = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseRSAKeyAcceptsPKCS8(t *testing.T) {
	t.Parallel()
	der, err := x509.MarshalPKCS8PrivateKey(testAppKey())
	if err != nil {
		t.Fatal(err)
	}
	key, err := parseRSAKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil || !key.Equal(testAppKey()) {
		t.Errorf("parseRSAKey(PKCS8) = %v, want the key back", err)
	}
	if _, err := parseRSAKey([]byte("not a key")); err == nil {
		t.Error("parseRSAKey accepted text with no PEM block")
	}
}

func TestAFailedMintKeepsEveryProcessOnTheUserTokenForAWhile(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	dir := t.TempDir()
	start := time.Now()
	var keyRuns atomic.Int32
	read := func(at time.Time) {
		t.Helper()
		src := testAppSource(ts.URL, dir)
		src.now = func() time.Time { return at }
		src.key = func(context.Context) ([]byte, error) {
			keyRuns.Add(1)
			return nil, errors.New("aws sso session expired")
		}
		if _, err := Paginate[item](context.Background(), appClient(ts.URL, src).ForRepo("o/r"), "/repos/o/r/pulls"); err != nil {
			t.Fatalf("Paginate: %v", err)
		}
	}

	read(start)
	read(start.Add(appDownFor - time.Second))
	if n := keyRuns.Load(); n != 1 {
		t.Errorf("key runs inside the outage = %d, want 1: a second process must skip a key command that just failed", n)
	}
	read(start.Add(appDownFor))
	if n := keyRuns.Load(); n != 2 {
		t.Errorf("key runs after the outage = %d, want 2", n)
	}
	if got := f.tokensSeen(); strings.Join(got, ",") != "user-token,user-token,user-token" {
		t.Errorf("tokens = %v, want every read on the user token", got)
	}
}

func TestProcessesWaitingOnAFailingMintSkipTheKeyCommand(t *testing.T) {
	t.Parallel()
	_, ts := newFakeGitHub(t)
	dir := t.TempDir()
	var keyRuns atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			src := testAppSource(ts.URL, dir)
			src.key = func(context.Context) ([]byte, error) {
				keyRuns.Add(1)
				time.Sleep(100 * time.Millisecond)
				return nil, errors.New("aws sso session expired")
			}
			if _, err := Paginate[item](context.Background(), appClient(ts.URL, src).ForRepo("o/r"), "/repos/o/r/pulls"); err != nil {
				t.Errorf("Paginate: %v", err)
			}
		})
	}
	wg.Wait()
	if n := keyRuns.Load(); n != 1 {
		t.Errorf("key runs = %d, want 1: readers queued on the mint lock must see the outage it recorded", n)
	}
}

func TestAHungMintGivesUpBeforeItsWaitersAndLeavesThemTheUserToken(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	dir := t.TempDir()
	var keyRuns atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			src := testAppSource(ts.URL, dir)
			src.mintTimeout = 200 * time.Millisecond
			src.key = func(ctx context.Context) ([]byte, error) {
				keyRuns.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := Paginate[item](ctx, appClient(ts.URL, src).ForRepo("o/r"), "/repos/o/r/pulls"); err != nil {
				t.Errorf("Paginate: %v", err)
			}
		})
	}
	wg.Wait()
	if n := keyRuns.Load(); n != 1 {
		t.Errorf("key runs = %d, want 1: a mint that outlives its deadline must record the outage for the readers queued behind it", n)
	}
	if got := f.tokensSeen(); strings.Join(got, ",") != "user-token,user-token,user-token,user-token" {
		t.Errorf("tokens = %v, want every read on the user token", got)
	}
}

func TestInstallationTokenIsTheAppsWhateverGHTokenHolds(t *testing.T) {
	t.Parallel()
	_, ts := newFakeGitHub(t)
	c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("O/R")
	got, err := c.InstallationToken(render.WithEnv(context.Background(), "GH_TOKEN=pinned"), AppWatchMargin)
	if err != nil || got.Token != "app-1" || got.Account != "o" || got.Installation != 7 || got.App != "test-app" {
		t.Fatalf("InstallationToken = %+v, %v, want app-1 of test-app's installation 7 on o", got, err)
	}
}

func TestInstallationTokenNamesWhyItCannotMint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		repo string
		app  bool
		key  func(context.Context) ([]byte, error)
		want string
	}{
		{name: "no app configured", repo: "o/r", want: "no GitHub App configured in "},
		{name: "app not installed on the repository", repo: "o/elsewhere", app: true, want: "test-app is not installed on o/elsewhere"},
		{name: "minting fails", repo: "o/r", app: true, key: func(context.Context) ([]byte, error) {
			return nil, errors.New("aws sso session expired")
		}, want: "aws sso session expired"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, ts := newFakeGitHub(t)
			c := testClient(ts.URL, fixedToken("user-token"))
			if tt.app {
				src := testAppSource(ts.URL, t.TempDir())
				if tt.key != nil {
					src.key = tt.key
				}
				c = appClient(ts.URL, src)
			}
			ctx := render.WithEnv(context.Background(), "XDG_CONFIG_HOME="+t.TempDir())
			got, err := c.ForRepo(tt.repo).InstallationToken(ctx, AppWatchMargin)
			if err == nil || got.Token != "" || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("InstallationToken = %q, %v, want no token and an error naming %q", got.Token, err, tt.want)
			}
			if f.mints.Load() != 0 {
				t.Errorf("mints = %d, want 0", f.mints.Load())
			}
		})
	}
}

func writePushedToken(t *testing.T, pushed PushedToken) string {
	t.Helper()
	raw, err := json.Marshal(pushed)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "github-app.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAPushedTokenServesReadsOfItsAccountDespiteGHToken(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	path := writePushedToken(t, PushedToken{App: "example-app", Account: "O", Installation: 7, appToken: appToken{Token: "pushed", ExpiresAt: time.Now().Add(time.Hour)}})
	ctx := render.WithEnv(context.Background(), "GH_TOKEN=user-token", AppTokenFileEnv+"="+path)
	c := testClient(ts.URL, fixedToken("user-token"))
	c.apps = defaultAppLoader(ts.URL)

	for _, repo := range []string{"o/r", "elsewhere/r"} {
		if _, err := Paginate[item](ctx, c.ForRepo(repo), "/repos/"+repo+"/pulls"); err != nil {
			t.Fatalf("Paginate %s: %v", repo, err)
		}
	}
	if got := f.tokensSeen(); strings.Join(got, ",") != "pushed,user-token" {
		t.Errorf("tokens = %v, want the pushed token for its account and the user's elsewhere", got)
	}
	if f.lookups.Load() != 0 || f.mints.Load() != 0 {
		t.Errorf("lookups, mints = %d, %d, want 0, 0: a pushed token is never minted here", f.lookups.Load(), f.mints.Load())
	}
	if UserTokenPinned(ctx) {
		t.Error("UserTokenPinned = true, want false while a pushed token is named")
	}
}

func TestAPushedTokenNearExpiryOrMissingLeavesReadsOnTheUser(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		path func(t *testing.T) string
	}{
		{name: "near expiry", path: func(t *testing.T) string {
			return writePushedToken(t, PushedToken{App: "example-app", Account: "o", Installation: 7, appToken: appToken{Token: "pushed", ExpiresAt: time.Now().Add(AppRefreshMargin - time.Minute)}})
		}},
		{name: "missing", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "github-app.json") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, ts := newFakeGitHub(t)
			ctx := render.WithEnv(context.Background(), AppTokenFileEnv+"="+tt.path(t))
			c := testClient(ts.URL, fixedToken("user-token"))
			c.apps = defaultAppLoader(ts.URL)
			if _, err := Paginate[item](ctx, c.ForRepo("o/r"), "/repos/o/r/pulls"); err != nil {
				t.Fatalf("Paginate: %v", err)
			}
			if got := f.tokensSeen(); strings.Join(got, ",") != "user-token" {
				t.Errorf("tokens = %v, want the read on the user's token", got)
			}
		})
	}
}

func TestAPushedTokenServesAReadUntilItsRefreshMarginButAWatchOnlyPastTheWatchMargin(t *testing.T) {
	t.Parallel()
	_, ts := newFakeGitHub(t)
	path := writePushedToken(t, PushedToken{App: "example-app", Account: "o", Installation: 7, appToken: appToken{Token: "pushed", ExpiresAt: time.Now().Add(30 * time.Minute)}})
	ctx := render.WithEnv(context.Background(), "GH_TOKEN=user-token", AppTokenFileEnv+"="+path)
	c := testClient(ts.URL, fixedToken("user-token"))
	c.apps = defaultAppLoader(ts.URL)

	read, _, err := c.ForRepo("o/r").AppToken(ctx, AppRefreshMargin)
	if err != nil || read != "pushed" {
		t.Errorf("AppToken(refresh margin) = %q, %v, want the pushed token with 30 minutes left", read, err)
	}
	watch, _, err := c.ForRepo("o/r").AppToken(ctx, AppWatchMargin)
	if err != nil || watch != "" {
		t.Errorf("AppToken(watch margin) = %q, %v, want none: 30 minutes is under the watch margin", watch, err)
	}
}

func TestARateLimitedAppQueryRunsAgainOnTheUsersPool(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer app-") {
			_, _ = fmt.Fprint(w, `{"data":null,"errors":[{"type":"RATE_LIMIT","code":"graphql_rate_limit","message":"API rate limit already exceeded for installation ID 7."}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"ok":true}}`)
	}
	c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r")

	got, err := GraphQL[struct {
		OK bool `json:"ok"`
	}](context.Background(), c, "query { ok }", nil)
	if err != nil || !got.OK {
		t.Fatalf("GraphQL = %+v, %v, want ok read on the user's pool", got, err)
	}
	if seen := f.tokensSeen(); strings.Join(seen, ",") != "app-1,user-token" {
		t.Errorf("tokens = %v, want the app's refused, then the user's", seen)
	}
}

func TestAnAppQueryUnderTheFloorMovesToTheUsersPoolWhileItHasHalfItsLimit(t *testing.T) {
	t.Parallel()
	reset := time.Now().Add(30 * time.Minute)
	for user, moves := range map[int]bool{2500: true, 2499: false} {
		f, ts := newFakeGitHub(t)
		var queries atomic.Int32
		f.data = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rate_limit" {
				queries.Add(1)
				_, _ = fmt.Fprint(w, `{"data":{"ok":true}}`)
				return
			}
			remaining := user
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer app-") {
				remaining = Floor - 1
			}
			_, _ = fmt.Fprint(w, rateLimitBody(remaining, 5000, reset))
		}
		c := appClient(ts.URL, testAppSource(ts.URL, t.TempDir())).ForRepo("o/r")
		c.quota = &ledger{dir: t.TempDir(), now: time.Now}

		_, err := GraphQL[struct{}](context.Background(), c, "query { ok }", nil)
		var floor *FloorError
		switch {
		case moves && (err != nil || queries.Load() != 1):
			t.Errorf("with the user's pool at %d, GraphQL = %v after %d queries, want one query on the user's pool", user, err, queries.Load())
		case !moves && (!errors.As(err, &floor) || floor.Windows[0].Identity != IdentityUser || queries.Load() != 0):
			t.Errorf("with the user's pool at %d, GraphQL = %v after %d queries, want the user's pool refused without a query", user, err, queries.Load())
		}
	}
}

func TestAPinnedInstallationTokenSpendsItsInstallationsPool(t *testing.T) {
	t.Parallel()
	f, ts := newFakeGitHub(t)
	reset := time.Now().Add(30 * time.Minute)
	f.data = func(w http.ResponseWriter, r *http.Request) {
		remaining := 3000
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer app-") {
			remaining = 4000
		}
		_, _ = fmt.Fprint(w, rateLimitBody(remaining, 5000, reset))
	}
	src := testAppSource(ts.URL, t.TempDir())
	tok, _, err := src.token(context.Background(), "o/r", AppRefreshMargin, "")
	if err != nil {
		t.Fatal(err)
	}
	for token, pool := range map[string]string{tok.Token: "app#7:graphql", "user-pat": "user:graphql"} {
		c := appClient(ts.URL, src)
		c.quota = &ledger{dir: t.TempDir(), now: time.Now}
		ctx := render.WithEnv(context.Background(), "GH_TOKEN="+token)
		if err := c.Admit(ctx, IdentityUser, ResourceGraphQL); err != nil {
			t.Fatal(err)
		}
		states, err := c.quota.load()
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 2 || states[pool] == nil {
			t.Errorf("GH_TOKEN=%s read the pools %v, want its own %s", token, slices.Collect(maps.Keys(states)), pool)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestALookupTimeoutDoesNotBlockAMintForAKnownInstallation(t *testing.T) {
	t.Parallel()
	now := time.Date(2020, 1, 2, 15, 0, 0, 0, time.UTC)
	var bLookups, aMints atomic.Int32
	jsonResp := func(body string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/b/installation":
			bLookups.Add(1)
			return nil, context.DeadlineExceeded
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations/7":
			return jsonResp(`{"permissions":{"contents":"write","checks":"read","workflows":"write"}}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens":
			aMints.Add(1)
			return jsonResp(fmt.Sprintf(`{"token":"app-a","expires_at":%q,"permissions":{"contents":"read","checks":"read"}}`, now.Add(time.Hour).Format(time.RFC3339))), nil
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			return nil, errors.New("unexpected request")
		}
	})

	dir := t.TempDir()
	newSrc := func() *appSource {
		src := testAppSource("https://github.invalid", dir)
		src.http = &http.Client{Transport: transport}
		src.now = func() time.Time { return now }
		return src
	}
	if err := newSrc().storeInstallation("o/a", 7); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, _, err := newSrc().token(ctx, "o/b", AppRefreshMargin, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first lookup for o/b err = %v, want DeadlineExceeded", err)
	}
	if _, _, err := newSrc().token(ctx, "o/b", AppRefreshMargin, ""); !errors.Is(err, errAppDown) {
		t.Fatalf("second lookup for o/b err = %v, want errAppDown", err)
	}
	if n := bLookups.Load(); n != 1 {
		t.Errorf("o/b lookups = %d, want 1", n)
	}
	tok, id, err := newSrc().token(ctx, "o/a", AppRefreshMargin, "")
	if err != nil || tok.Token != "app-a" || id != 7 {
		t.Fatalf("mint for known o/a = %q, %d, %v, want app-a on installation 7", tok.Token, id, err)
	}
	if n := aMints.Load(); n != 1 {
		t.Errorf("o/a mints = %d, want 1", n)
	}
}

func TestAFailedLookupBacksOffDiscoveryOrTheWholeApp(t *testing.T) {
	t.Parallel()
	now := time.Date(2020, 1, 2, 15, 0, 0, 0, time.UTC)
	status := func(code int, header http.Header) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(`{"message":"refused"}`))}, nil
		}
	}
	tests := []struct {
		name    string
		lookup  func() (*http.Response, error)
		appWide bool
	}{
		{name: "timeout", lookup: func() (*http.Response, error) { return nil, context.DeadlineExceeded }},
		{name: "server error", lookup: status(http.StatusBadGateway, http.Header{})},
		{name: "unauthorized", lookup: status(http.StatusUnauthorized, http.Header{}), appWide: true},
		{name: "forbidden", lookup: status(http.StatusForbidden, http.Header{}), appWide: true},
		{name: "rate limited", lookup: status(http.StatusTooManyRequests, http.Header{"Retry-After": {"60"}}), appWide: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var lookups, mints atomic.Int32
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/installation"):
					lookups.Add(1)
					return tt.lookup()
				case r.Method == http.MethodGet && r.URL.Path == "/app/installations/7":
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"permissions":{"contents":"write"}}`))}, nil
				case r.Method == http.MethodPost && r.URL.Path == "/app/installations/7/access_tokens":
					mints.Add(1)
					body := fmt.Sprintf(`{"token":"app-a","expires_at":%q}`, now.Add(time.Hour).Format(time.RFC3339))
					return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					return nil, errors.New("unexpected request")
				}
			})
			dir := t.TempDir()
			newSrc := func() *appSource {
				src := testAppSource("https://github.invalid", dir)
				src.http = &http.Client{Transport: transport}
				src.now = func() time.Time { return now }
				return src
			}
			if err := newSrc().storeInstallation("o/a", 7); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, _, err := newSrc().token(ctx, "o/b", AppRefreshMargin, ""); err == nil || errors.Is(err, errAppDown) {
				t.Fatalf("lookup for o/b err = %v, want the lookup's own failure", err)
			}
			if _, _, err := newSrc().token(ctx, "o/c", AppRefreshMargin, ""); !errors.Is(err, errAppDown) {
				t.Fatalf("lookup for o/c err = %v, want errAppDown", err)
			}
			if n := lookups.Load(); n != 1 {
				t.Errorf("lookups = %d, want 1: discovery for another repository must wait out the backoff", n)
			}
			_, _, err := newSrc().token(ctx, "o/a", AppRefreshMargin, "")
			if tt.appWide != errors.Is(err, errAppDown) {
				t.Errorf("mint for known o/a err = %v, want app-wide outage %t", err, tt.appWide)
			}
			wantMints := int32(1)
			if tt.appWide {
				wantMints = 0
			}
			if n := mints.Load(); n != wantMints {
				t.Errorf("o/a mints = %d, want %d", n, wantMints)
			}
			now := now.Add(appDownFor)
			src := newSrc()
			src.now = func() time.Time { return now }
			if _, _, err := src.token(ctx, "o/c", AppRefreshMargin, ""); errors.Is(err, errAppDown) {
				t.Errorf("lookup for o/c after the backoff err = %v, want a fresh lookup", err)
			}
			if n := lookups.Load(); n != 2 {
				t.Errorf("lookups after the backoff = %d, want 2", n)
			}
		})
	}
}
