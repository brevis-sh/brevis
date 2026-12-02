package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"brevis.sh/brevis/sql/internal/dialect"
	"brevis.sh/brevis/sql/internal/dialect/postgres"
)

const internalSecret = "internal-bearer-0123456789abcdef"

// fakeEngine is the engine's /api/internal/tokens: one list, a version, and a
// record of what the service asked.
type fakeEngine struct {
	mu      sync.Mutex
	version string
	tokens  []map[string]string
	down    bool
	asked   []syncAsk
	srv     *httptest.Server
}

type syncAsk struct {
	Kind, Owner, Instance, Have string
	Used                        []string
	Auth                        string
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	e := &fakeEngine{version: "v1"}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var ask syncAsk
		_ = json.Unmarshal(body, &ask)
		ask.Auth = r.Header.Get("Authorization")
		e.asked = append(e.asked, ask)
		if r.URL.Path != "/api/internal/tokens" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		out := map[string]any{"version": e.version}
		if ask.Have != e.version {
			out["tokens"] = e.tokens
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *fakeEngine) set(version string, toks ...map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.version, e.tokens = version, toks
}

func (e *fakeEngine) setDown(d bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.down = d
}

func (e *fakeEngine) last() syncAsk {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asked[len(e.asked)-1]
}

func tok(id, key, tenant string) map[string]string {
	return map[string]string{"id": id, "hash": hashOf(key), "tenant": tenant}
}

// consoleServer is a sql-api that asks engineURL for tokens, with envKeys as
// its own list ("" is none).
func consoleServer(t *testing.T, engineURL, envKeys string) *Server {
	t.Helper()
	t.Setenv("TEST_INTERNAL_TOKEN", internalSecret)
	a := &Auth{Type: "bearer", TokensFrom: engineURL, TokenFrom: "TEST_INTERNAL_TOKEN"}
	if envKeys != "" {
		t.Setenv("TEST_API_KEYS", envKeys)
		a.KeysFrom = "TEST_API_KEYS"
	}
	e := &Endpoint{Name: "clicks", Path: "/v1/clicks", SQL: "select k from t where w = {{ tenant }}"}
	if err := e.parse(postgres.Dialect{}); err != nil {
		t.Fatal(err)
	}
	w := &warehouse{cols: []string{"k"}}
	s, err := New(&Config{
		Name: "metrics-api", Env: "production", Listen: Listen{Auth: a},
		Dialect: postgres.Dialect{}, MaxRows: 10, Endpoints: []*Endpoint{e},
		Open: func(context.Context) (dialect.Conn, error) { return w, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func syncOnce(t *testing.T, s *Server) {
	t.Helper()
	if err := s.tokens.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestConsoleTokensAuthenticateAfterTheFirstSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("before the first sync: %d", rec.Code)
	}
	syncOnce(t, s)
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusOK {
		t.Fatalf("after the first sync: %d %s", rec.Code, rec.Body)
	}
	ask := eng.last()
	if ask.Kind != "endpoints" || ask.Owner != "metrics-api" || ask.Instance == "" ||
		ask.Auth != "Bearer "+internalSecret {
		t.Errorf("the sync asked %+v", ask)
	}
}

func TestEnvKeysKeepWorkingNextToConsoleTokens(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	for _, key := range []string{"console-key-0123456789abcdef012345", "env-key-0123456789abcdef0123456789"} {
		if rec := withKey(s, "/v1/clicks", key); rec.Code != http.StatusOK {
			t.Errorf("%.8s: %d", key, rec.Code)
		}
	}
}

func TestAnUnreachableEngineKeepsTheLastList(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	syncOnce(t, s)
	eng.setDown(true)
	if err := s.tokens.sync(context.Background()); err == nil {
		t.Fatal("a 502 is not a sync")
	}
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusOK {
		t.Errorf("the last list was dropped: %d", rec.Code)
	}
}

func TestStartingWithoutTheEngineAcceptsOnlyEnvKeys(t *testing.T) {
	eng := newFakeEngine(t)
	eng.setDown(true)
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	_ = s.tokens.sync(context.Background())
	if rec := withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789"); rec.Code != http.StatusOK {
		t.Errorf("env key: %d", rec.Code)
	}
	if rec := withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345"); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown key: %d", rec.Code)
	}

	none := consoleServer(t, eng.srv.URL, "")
	if rec := withKey(none, "/v1/clicks", "env-key-0123456789abcdef0123456789"); rec.Code != http.StatusUnauthorized {
		t.Errorf("no keys at all, a request got %d", rec.Code)
	}
	if rec := withKey(none, "/health", ""); rec.Code != http.StatusOK {
		t.Errorf("/health: %d", rec.Code)
	}
}

func TestARotatedTokenAcceptsBothSecretsUnderOneID(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "old-secret-0123456789abcdef012345", "acme"),
		tok("tok_1", "new-secret-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, "")
	syncOnce(t, s)
	for _, key := range []string{"old-secret-0123456789abcdef012345", "new-secret-0123456789abcdef012345"} {
		if rec := withKey(s, "/v1/clicks", key); rec.Code != http.StatusOK {
			t.Errorf("%.10s: %d", key, rec.Code)
		}
	}
	out := metricsText(s)
	if n := strings.Count(out, `brevis_token_requests_total{token="tok_1",outcome="ok"} 2`); n != 1 {
		t.Errorf("both secrets count under tok_1, got:\n%s", out)
	}
}

func TestUsedTokensAreReportedOnTheNextSync(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	withKey(s, "/v1/clicks", "console-key-0123456789abcdef012345")
	withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789")
	eng.setDown(true)
	_ = s.tokens.sync(context.Background())
	eng.setDown(false)
	syncOnce(t, s)
	if got := eng.last().Used; len(got) != 1 || got[0] != "tok_1" {
		t.Fatalf("used = %v (the env key has no id to report)", got)
	}
	syncOnce(t, s)
	if got := eng.last().Used; len(got) != 0 {
		t.Errorf("a 200 clears the set, used = %v", got)
	}
	if eng.last().Have != "v1" {
		t.Errorf("have = %q", eng.last().Have)
	}
}

func metricsText(s *Server) string {
	rec := httptest.NewRecorder()
	s.Metrics().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

func TestAnUnknownKeyCountsOnlyAsUnknown(t *testing.T) {
	eng := newFakeEngine(t)
	eng.set("v1", tok("tok_1", "console-key-0123456789abcdef012345", "acme"))
	s := consoleServer(t, eng.srv.URL, hashOf("env-key-0123456789abcdef0123456789")+"=globex")
	syncOnce(t, s)
	for _, guess := range []string{"guess-one", "guess-two", ""} {
		withKey(s, "/v1/clicks", guess)
	}
	withKey(s, "/v1/clicks", "env-key-0123456789abcdef0123456789")
	out := metricsText(s)
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "brevis_token_") {
			continue
		}
		if i := strings.Index(line, `token="`); i >= 0 {
			v := line[i+7 : i+7+strings.Index(line[i+7:], `"`)]
			if v != "unknown" && v != "env" {
				t.Errorf("a token label value %q the caller did not earn: %s", v, line)
			}
		}
	}
	if !strings.Contains(out, `brevis_token_requests_total{token="unknown",outcome="refused"} 3`) {
		t.Errorf("unknown refusals:\n%s", out)
	}
	if !strings.Contains(out, `brevis_token_requests_total{token="env",outcome="ok"} 1`) {
		t.Errorf("env:\n%s", out)
	}
	if !strings.Contains(out, "brevis_tokens_refresh_ok 1") {
		t.Errorf("refresh gauge:\n%s", out)
	}
}

func TestTokensFromRequiresAName(t *testing.T) {
	a := &Auth{Type: "bearer", TokensFrom: "http://engine:8080", TokenFrom: "X"}
	if err := a.check(""); err == nil || !strings.Contains(err.Error(), "name") {
		t.Errorf("err = %v", err)
	}
	if err := a.check("metrics-api"); err != nil {
		t.Errorf("keys_from is optional next to tokens_from: %v", err)
	}
	if err := (&Auth{Type: "bearer", TokensFrom: "http://e"}).check("n"); err == nil {
		t.Error("token_from is required with tokens_from")
	}
}

func TestTokensFromRequiresTheBearerVariable(t *testing.T) {
	t.Setenv("TEST_INTERNAL_TOKEN", "")
	e := &Endpoint{Name: "clicks", Path: "/v1/clicks", SQL: "select 1"}
	_ = e.parse(postgres.Dialect{})
	_, err := New(&Config{Name: "m", Env: "production", Dialect: postgres.Dialect{},
		Listen: Listen{Auth: &Auth{Type: "bearer", TokensFrom: "http://e", TokenFrom: "TEST_INTERNAL_TOKEN"}}})
	if err == nil || !strings.Contains(err.Error(), "TEST_INTERNAL_TOKEN") {
		t.Errorf("err = %v", err)
	}
}

func TestWithoutTokensFromTheExpositionHasNoTokenFamilies(t *testing.T) {
	w := &warehouse{cols: []string{"k"}}
	h, err := guarded(t, w, hashOf("a-key-long-enough-0123456789abcdef")+"=acme")
	if err != nil {
		t.Fatal(err)
	}
	withKey(h, "/v1/clicks", "a-key-long-enough-0123456789abcdef")
	if strings.Contains(metricsText(h), "brevis_token") {
		t.Error("token families appeared without tokens_from")
	}
}
