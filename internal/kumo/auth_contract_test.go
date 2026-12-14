package kumo

// Contract tests for Forgejo Issue #7 (Red phase), per
// docs/specs/0001-kumo-v3-go-exporter.md section 3.3.
//
// All tests are hermetic (httptest only, injectable clock/sleep) and must
// pass with -race. They are expected to FAIL against the compile-only stubs.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUsername = "user@example.com"
	testPassword = "secret-password"
)

// ---------- hermetic fakes ----------

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{now: start} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type sleepRecorder struct {
	mu    sync.Mutex
	slept []time.Duration
}

func (s *sleepRecorder) Call(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.slept = append(s.slept, d)
	s.mu.Unlock()
	return nil
}

func (s *sleepRecorder) durations() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.slept))
	copy(out, s.slept)
	return out
}

// makeJWT builds a JWT whose base64.RawURLEncoding payload is
// {"id":<id>,"exp":<exp>}.
func makeJWT(id string, exp int64) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"id":%q,"exp":%d}`, id, exp)))
	return "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + payload + ".sig"
}

func newTestAuthManager(t *testing.T, base *httptest.Server, clock *fakeClock, sleeper *sleepRecorder, minLogin, skew time.Duration) *AuthManager {
	t.Helper()
	am, err := NewAuthManager(AuthConfig{
		BaseURL:          base.URL,
		Username:         testUsername,
		Password:         testPassword,
		HTTPClient:       base.Client(),
		Now:              clock.Now,
		Sleep:            sleeper.Call,
		MinLoginInterval: minLogin,
		RefreshSkew:      skew,
	})
	if err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	return am
}

func writeJSON(t *testing.T, w http.ResponseWriter, code int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Errorf("writing response: %v", err)
		}
	}
}

var v3HeaderContract = map[string]string{
	"Accept":        "application/json",
	"Content-Type":  "application/json",
	"x-app-version": AppVersion,
	"app-env":       AppEnv,
	"x-allow-cache": "false",
	"Cache-Control": "no-cache, no-store",
}

func checkV3Headers(t *testing.T, h http.Header) {
	t.Helper()
	for k, want := range v3HeaderContract {
		if got := h.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
}

// ---------- Test 1 ----------

func TestParseJWTClaimsAndLoginHeaders(t *testing.T) {
	ctx := context.Background()

	t.Run("constants", func(t *testing.T) {
		if AppVersion != "3.2.4" {
			t.Errorf("AppVersion = %q, want 3.2.4", AppVersion)
		}
		if AppEnv != "prd" {
			t.Errorf("AppEnv = %q, want prd", AppEnv)
		}
		if DefaultMinLoginInterval != 10*time.Second {
			t.Errorf("DefaultMinLoginInterval = %v, want 10s", DefaultMinLoginInterval)
		}
		if DefaultRefreshSkew != 60*time.Second {
			t.Errorf("DefaultRefreshSkew = %v, want 60s", DefaultRefreshSkew)
		}
		if MaxResponseBodyBytes != 4<<20 {
			t.Errorf("MaxResponseBodyBytes = %d, want %d", MaxResponseBodyBytes, 4<<20)
		}
	})

	t.Run("ParseJWTClaims decodes RawURLEncoding payload", func(t *testing.T) {
		tok := makeJWT("user-uuid-1234", 1893456000)
		got, err := ParseJWTClaims(tok)
		if err != nil {
			t.Fatalf("ParseJWTClaims: %v", err)
		}
		if got.ID != "user-uuid-1234" {
			t.Errorf("claims.ID = %q, want user-uuid-1234", got.ID)
		}
		if got.Exp != 1893456000 {
			t.Errorf("claims.Exp = %d, want 1893456000", got.Exp)
		}
	})

	t.Run("ParseJWTClaims spec fixture", func(t *testing.T) {
		got, err := ParseJWTClaims("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxODkzNDU2MDAwfQ.sig")
		if err != nil {
			t.Fatalf("ParseJWTClaims: %v", err)
		}
		if got.ID != "user-uuid-1234" || got.Exp != 1893456000 {
			t.Errorf("claims = %+v, want ID user-uuid-1234 Exp 1893456000", got)
		}
	})

	t.Run("ParseJWTClaims malformed tokens", func(t *testing.T) {
		for _, bad := range []string{"", "no-dots-here", "a.!!!b.!!", "a."} {
			if _, err := ParseJWTClaims(bad); err == nil {
				t.Errorf("ParseJWTClaims(%q): expected error, got nil", bad)
			}
		}
	})

	t.Run("ApplyV3Headers without bearer", func(t *testing.T) {
		h := http.Header{}
		ApplyV3Headers(h, "")
		checkV3Headers(t, h)
		if auth := h.Get("Authorization"); auth != "" {
			t.Errorf("Authorization = %q, want empty when bearerToken == %q", auth, "")
		}
	})

	t.Run("ApplyV3Headers with bearer", func(t *testing.T) {
		h := http.Header{}
		ApplyV3Headers(h, "tok-123")
		checkV3Headers(t, h)
		if auth := h.Get("Authorization"); auth != "Bearer tok-123" {
			t.Errorf("Authorization = %q, want %q", auth, "Bearer tok-123")
		}
	})

	t.Run("Login POST /v3/login body and headers", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
		sleeper := &sleepRecorder{}
		accessTok := makeJWT("user-uuid-1234", clock.Now().Unix()+3600)
		refreshTok := makeJWT("user-uuid-1234", clock.Now().Unix()+86400)

		var (
			gotMethod string
			gotPath   string
			gotBody   map[string]any
			gotHdrs   http.Header
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/login" {
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				return
			}
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotHdrs = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &gotBody); err != nil {
				t.Errorf("login body is not JSON: %v (raw=%s)", err, raw)
			}
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id":    "user-uuid-1234",
				"token": map[string]any{"access": accessTok, "refresh": refreshTok},
			})
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		got, err := am.Login(ctx)
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if got != accessTok {
			t.Errorf("Login returned %q, want the access token", got)
		}
		if id := am.UserID(); id != "user-uuid-1234" {
			t.Errorf("UserID = %q, want user-uuid-1234", id)
		}
		if gotMethod != http.MethodPost {
			t.Errorf("method = %q, want POST", gotMethod)
		}
		if gotPath != "/v3/login" {
			t.Errorf("path = %q, want /v3/login", gotPath)
		}
		if gotBody["username"] != testUsername {
			t.Errorf("body username = %v, want %q", gotBody["username"], testUsername)
		}
		if gotBody["password"] != testPassword {
			t.Errorf("body password = %v, want %q", gotBody["password"], testPassword)
		}
		if gotBody["appVersion"] != "3.2.4" {
			t.Errorf("body appVersion = %v, want 3.2.4", gotBody["appVersion"])
		}
		if auth := gotHdrs.Get("Authorization"); auth != "" {
			t.Errorf("login Authorization = %q, want none", auth)
		}
		checkV3Headers(t, gotHdrs)
	})

	t.Run("UserID falls back to JWT id when response id empty", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
		sleeper := &sleepRecorder{}
		accessTok := makeJWT("user-uuid-1234", clock.Now().Unix()+3600)
		refreshTok := makeJWT("user-uuid-1234", clock.Now().Unix()+86400)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/login" {
				http.Error(w, "unexpected path", http.StatusNotFound)
				return
			}
			writeJSON(t, w, http.StatusOK, map[string]any{
				"token": map[string]any{"access": accessTok, "refresh": refreshTok},
			})
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		if id := am.UserID(); id != "user-uuid-1234" {
			t.Errorf("UserID = %q, want user-uuid-1234 from JWT claims", id)
		}
	})
}

// ---------- Test 2 ----------

func TestProactiveRefreshBeforeExpiry(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	t.Run("refreshes when now+skew >= exp", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("user-uuid-1234", clock.Now().Unix()+30) // within 60s skew
		refresh0 := makeJWT("user-uuid-1234", clock.Now().Unix()+86400)
		access1 := makeJWT("user-uuid-1234", clock.Now().Unix()+3600)
		refresh1 := makeJWT("user-uuid-1234", clock.Now().Unix()+86400)

		var refreshCalls int
		var lastRefreshAuth string
		var lastRefreshBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				lastRefreshAuth = r.Header.Get("Authorization")
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &lastRefreshBody)
				writeJSON(t, w, http.StatusOK, map[string]any{"access": access1, "refresh": refresh1})
			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		got, err := am.AccessToken(ctx)
		if err != nil {
			t.Fatalf("AccessToken: %v", err)
		}
		if got != access1 {
			t.Errorf("AccessToken = %q, want the refreshed access token", got)
		}
		if refreshCalls != 1 {
			t.Errorf("POST /v3/refresh calls = %d, want 1", refreshCalls)
		}
		if lastRefreshAuth != "Bearer "+refresh0 {
			t.Errorf("refresh Authorization = %q, want %q", lastRefreshAuth, "Bearer "+refresh0)
		}
		if lastRefreshBody["refresh"] != refresh0 {
			t.Errorf("refresh body refresh = %v, want the stored refresh token", lastRefreshBody["refresh"])
		}
	})

	t.Run("boundary: exp == now+skew triggers refresh", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", clock.Now().Unix()+60) // exactly 60s skew away
		refresh0 := makeJWT("u", clock.Now().Unix()+86400)
		access1 := makeJWT("u", clock.Now().Unix()+3600)

		var refreshCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				writeJSON(t, w, http.StatusOK, map[string]any{"access": access1, "refresh": refresh0})
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		got, err := am.AccessToken(ctx)
		if err != nil {
			t.Fatalf("AccessToken: %v", err)
		}
		if got != access1 || refreshCalls != 1 {
			t.Errorf("boundary case: token=%q refreshCalls=%d, want refreshed token with 1 refresh", got, refreshCalls)
		}
	})

	t.Run("no refresh when exp beyond skew", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", clock.Now().Unix()+3600)
		refresh0 := makeJWT("u", clock.Now().Unix()+86400)

		var refreshCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				writeJSON(t, w, http.StatusOK, map[string]any{"access": makeJWT("u", clock.Now().Unix()+7200)})
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		got, err := am.AccessToken(ctx)
		if err != nil {
			t.Fatalf("AccessToken: %v", err)
		}
		if got != access0 {
			t.Errorf("AccessToken = %q, want the cached access token", got)
		}
		if refreshCalls != 0 {
			t.Errorf("refresh calls = %d, want 0 when exp is beyond skew", refreshCalls)
		}
	})

	t.Run("empty refresh in response retains previous refresh token", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", clock.Now().Unix()+3600)
		refresh0 := makeJWT("u", clock.Now().Unix()+86400)
		access1 := makeJWT("u", clock.Now().Unix()+7200)
		access2 := makeJWT("u", clock.Now().Unix()+10800)

		var loginCalls, refreshCalls int
		var lastRefreshAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				loginCalls++
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				lastRefreshAuth = r.Header.Get("Authorization")
				if lastRefreshAuth == "Bearer "+refresh0 {
					// Response without a refresh token: previous one must be retained.
					if refreshCalls == 1 {
						writeJSON(t, w, http.StatusOK, map[string]any{"access": access1})
					} else {
						writeJSON(t, w, http.StatusOK, map[string]any{"access": access2})
					}
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":"unknown refresh token"}`)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		got1, err := am.InvalidateAndRefresh(ctx, access0)
		if err != nil {
			t.Fatalf("InvalidateAndRefresh #1: %v", err)
		}
		if got1 != access1 {
			t.Errorf("InvalidateAndRefresh #1 = %q, want %q", got1, access1)
		}
		got2, err := am.InvalidateAndRefresh(ctx, access1)
		if err != nil {
			t.Fatalf("InvalidateAndRefresh #2: %v", err)
		}
		if got2 != access2 {
			t.Errorf("InvalidateAndRefresh #2 = %q, want %q (refresh with retained token)", got2, access2)
		}
		if lastRefreshAuth != "Bearer "+refresh0 {
			t.Errorf("last refresh Authorization = %q, want Bearer of the retained refresh token", lastRefreshAuth)
		}
		if loginCalls != 1 {
			t.Errorf("login calls = %d, want 1 (refresh must not fall back to login)", loginCalls)
		}
	})
}

// ---------- Test 3 ----------

func TestDoJSONSingleRetryOn401(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	t.Run("succeeds after exactly one retry", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", clock.Now().Unix()+3600)
		refresh0 := makeJWT("u", clock.Now().Unix()+86400)
		access1 := makeJWT("u", clock.Now().Unix()+7200)

		var siteCalls, refreshCalls int
		var lastSiteAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				writeJSON(t, w, http.StatusOK, map[string]any{"access": access1, "refresh": refresh0})
			case "/v3/sites/":
				siteCalls++
				lastSiteAuth = r.Header.Get("Authorization")
				if siteCalls == 1 {
					// Deliberately echo secrets in the error body.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprintf(w, `{"error":"unauthorized; password=%s; access=%s"}`, testPassword, access0)
					return
				}
				writeJSON(t, w, http.StatusOK, []map[string]any{{"id": "site-1", "name": "Home"}})
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}

		var sites []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		err := am.DoJSON(ctx, http.MethodGet, "/v3/sites/", nil, &sites)
		if err != nil {
			t.Fatalf("DoJSON: %v", err)
		}
		if len(sites) != 1 || sites[0].ID != "site-1" || sites[0].Name != "Home" {
			t.Fatalf("sites = %+v, want one site Home", sites)
		}
		if siteCalls != 2 {
			t.Errorf("site calls = %d, want exactly 2 (single retry)", siteCalls)
		}
		if refreshCalls != 1 {
			t.Errorf("refresh calls = %d, want 1", refreshCalls)
		}
		if lastSiteAuth != "Bearer "+access1 {
			t.Errorf("retry Authorization = %q, want the refreshed access token", lastSiteAuth)
		}
	})

	t.Run("returns *APIError without loop when retry also 401", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", clock.Now().Unix()+3600)
		refresh0 := makeJWT("u", clock.Now().Unix()+86400)
		access1 := makeJWT("u", clock.Now().Unix()+7200)

		var siteCalls, refreshCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/refresh":
				refreshCalls++
				writeJSON(t, w, http.StatusOK, map[string]any{"access": access1, "refresh": refresh0})
			case "/v3/sites/":
				siteCalls++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":"still unauthorized; access=%s"}`, access1)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}

		var sites []map[string]any
		err := am.DoJSON(ctx, http.MethodGet, "/v3/sites/", nil, &sites)
		if err == nil {
			t.Fatalf("DoJSON: expected error when both attempts return 401")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error type = %T, want *APIError", err)
		}
		if apiErr.Method != http.MethodGet {
			t.Errorf("APIError.Method = %q, want GET", apiErr.Method)
		}
		if apiErr.Path != "/v3/sites/" {
			t.Errorf("APIError.Path = %q, want /v3/sites/", apiErr.Path)
		}
		if apiErr.StatusCode != http.StatusUnauthorized {
			t.Errorf("APIError.StatusCode = %d, want 401", apiErr.StatusCode)
		}
		if siteCalls != 2 {
			t.Errorf("site calls = %d, want exactly 2 (no infinite retry loop)", siteCalls)
		}
		if refreshCalls != 1 {
			t.Errorf("refresh calls = %d, want 1", refreshCalls)
		}
		if msg := err.Error(); strings.Contains(msg, access1) || strings.Contains(msg, testPassword) {
			t.Errorf("error leaks secrets: %q", msg)
		}
	})
}

// ---------- Test 4 ----------

func TestRefreshFallbackToLoginWithMinInterval(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	t.Run("refresh 400/401/403 falls back to login", func(t *testing.T) {
		for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden} {
			code := code
			t.Run(fmt.Sprintf("%d", code), func(t *testing.T) {
				clock := newFakeClock(baseTime)
				sleeper := &sleepRecorder{}
				access0 := makeJWT("u", baseTime.Unix()+3600)
				access1 := makeJWT("u", baseTime.Unix()+7200)
				refresh1 := makeJWT("u", baseTime.Unix()+172800)

				var loginCalls, refreshCalls int
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v3/login":
						loginCalls++
						writeJSON(t, w, http.StatusOK, map[string]any{
							"id":    "user-uuid-1234",
							"token": map[string]any{"access": access1, "refresh": refresh1},
						})
					case "/v3/refresh":
						refreshCalls++
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(code)
						fmt.Fprintf(w, `{"error":"refresh rejected (status %d)"}`, code)
					default:
						http.Error(w, "unexpected path", http.StatusNotFound)
					}
				}))
				defer srv.Close()

				am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
				if _, err := am.Login(ctx); err != nil {
					t.Fatalf("Login: %v", err)
				}
				got, err := am.InvalidateAndRefresh(ctx, access0)
				if err != nil {
					t.Fatalf("InvalidateAndRefresh: %v", err)
				}
				if got != access1 {
					t.Errorf("InvalidateAndRefresh = %q, want the fallback login access token", got)
				}
				if refreshCalls != 1 {
					t.Errorf("refresh calls = %d, want 1", refreshCalls)
				}
				if loginCalls != 2 {
					t.Errorf("login calls = %d, want 2 (fallback to /v3/login)", loginCalls)
				}
			})
		}
	})

	t.Run("fallback clears stored refresh token", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", baseTime.Unix()+3600)
		refresh0 := makeJWT("u", baseTime.Unix()+86400)
		access1 := makeJWT("u", baseTime.Unix()+7200)
		refresh1 := makeJWT("u", baseTime.Unix()+172800)
		access2 := makeJWT("u", baseTime.Unix()+10800)

		var loginCalls, refreshCalls int
		var lastRefreshAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				loginCalls++
				// A real auth server issues a fresh token pair on every
				// login: the first login seeds the old (access0, refresh0)
				// pair, the fallback login rotates to (access1, refresh1).
				acc, ref := access0, refresh0
				if loginCalls > 1 {
					acc, ref = access1, refresh1
				}
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": acc, "refresh": ref},
				})
			case "/v3/refresh":
				refreshCalls++
				lastRefreshAuth = r.Header.Get("Authorization")
				if lastRefreshAuth == "Bearer "+refresh1 {
					writeJSON(t, w, http.StatusOK, map[string]any{"access": access2, "refresh": refresh1})
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":"expired refresh token"}`)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}
		if _, err := am.InvalidateAndRefresh(ctx, access0); err != nil {
			t.Fatalf("InvalidateAndRefresh #1 (fallback expected): %v", err)
		}
		got2, err := am.InvalidateAndRefresh(ctx, access1)
		if err != nil {
			t.Fatalf("InvalidateAndRefresh #2: %v", err)
		}
		if got2 != access2 {
			t.Errorf("InvalidateAndRefresh #2 = %q, want %q (must use the new refresh token)", got2, access2)
		}
		if lastRefreshAuth != "Bearer "+refresh1 {
			t.Errorf("last refresh Authorization = %q, want Bearer of the new refresh token (old one must be cleared)", lastRefreshAuth)
		}
		if loginCalls != 2 {
			t.Errorf("login calls = %d, want 2", loginCalls)
		}
	})

	t.Run("min login interval >=10s via injectable sleep", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access := makeJWT("u", baseTime.Unix()+3600)
		refresh := makeJWT("u", baseTime.Unix()+86400)
		var loginCalls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/login" {
				http.Error(w, "unexpected path", http.StatusNotFound)
				return
			}
			loginCalls++
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id":    "user-uuid-1234",
				"token": map[string]any{"access": access, "refresh": refresh},
			})
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)

		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login #1: %v", err)
		}
		if d := sleeper.durations(); len(d) != 0 {
			t.Errorf("first login must not sleep, got %v", d)
		}

		clock.Advance(2 * time.Second)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login #2: %v", err)
		}
		ds := sleeper.durations()
		if len(ds) != 1 {
			t.Fatalf("expected exactly one throttling sleep, got %v", ds)
		}
		if ds[0] < 8*time.Second || ds[0] > 9*time.Second {
			t.Errorf("throttling sleep = %v, want ~8s (10s interval minus 2s elapsed)", ds[0])
		}

		clock.Advance(11 * time.Second) // 11s since last login: interval fully elapsed
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login #3: %v", err)
		}
		ds = sleeper.durations()
		if len(ds) != 1 {
			t.Errorf("no additional sleep expected after a full interval, got %v", ds)
		}
		if loginCalls != 3 {
			t.Errorf("login calls = %d, want 3", loginCalls)
		}
	})
}

// ---------- Test 5 ----------

func TestErrorSecretRedaction(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	t.Run("RedactSecrets removes secrets", func(t *testing.T) {
		if got := RedactSecrets("token=abc123 here", "abc123"); strings.Contains(got, "abc123") {
			t.Errorf("RedactSecrets leaked the secret: %q", got)
		}
		out := RedactSecrets("a=firstsecret b=secondsecret", "firstsecret", "secondsecret")
		if strings.Contains(out, "firstsecret") || strings.Contains(out, "secondsecret") {
			t.Errorf("RedactSecrets leaked a secret: %q", out)
		}
		if got := RedactSecrets(""); got != "" {
			t.Errorf("RedactSecrets(\"\") = %q, want empty", got)
		}
	})

	t.Run("APIError format never includes bodies", func(t *testing.T) {
		e := &APIError{Method: "GET", Path: "/v3/sites/", StatusCode: http.StatusInternalServerError}
		want := "kumo: GET /v3/sites/ failed with status 500"
		if got := e.Error(); got != want {
			t.Errorf("APIError.Error() = %q, want %q", got, want)
		}
	})

	t.Run("errors redact echoed secrets (400 body)", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", baseTime.Unix()+3600)
		refresh0 := makeJWT("u", baseTime.Unix()+86400)
		secrets := []string{testPassword, access0, refresh0}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/problem":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"error":"bad request password=%s access=%s refresh=%s"}`, testPassword, access0, refresh0)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}

		var dst any
		err := am.DoJSON(ctx, http.MethodGet, "/v3/problem", nil, &dst)
		if err == nil {
			t.Fatalf("DoJSON: expected error for 400 response")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error type = %T, want *APIError", err)
		}
		if apiErr.StatusCode != http.StatusBadRequest {
			t.Errorf("APIError.StatusCode = %d, want 400", apiErr.StatusCode)
		}
		if msg := err.Error(); !redacted(msg, secrets) {
			t.Errorf("error leaks secrets: %q", msg)
		}
	})

	t.Run("errors redact echoed secrets (500 body)", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", baseTime.Unix()+3600)
		refresh0 := makeJWT("u", baseTime.Unix()+86400)
		secrets := []string{testPassword, access0, refresh0}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    "user-uuid-1234",
					"token": map[string]any{"access": access0, "refresh": refresh0},
				})
			case "/v3/broken":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"detail":"password=%s access=%s refresh=%s"}`, testPassword, access0, refresh0)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		if _, err := am.Login(ctx); err != nil {
			t.Fatalf("Login: %v", err)
		}

		var dst any
		err := am.DoJSON(ctx, http.MethodGet, "/v3/broken", nil, &dst)
		if err == nil {
			t.Fatalf("DoJSON: expected error for 500 response")
		}
		if msg := err.Error(); !redacted(msg, secrets) {
			t.Errorf("error leaks secrets: %q", msg)
		}
	})

	t.Run("login failure redacts echoed secrets", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v3/login" {
				http.Error(w, "unexpected path", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"error":"invalid credentials password=%s"}`, testPassword)
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		_, err := am.Login(ctx)
		if err == nil {
			t.Fatalf("Login: expected error for 401 response")
		}
		if msg := err.Error(); strings.Contains(msg, testPassword) {
			t.Errorf("login error leaks password: %q", msg)
		}
	})

	t.Run("refresh+login both fail redacts echoed secrets", func(t *testing.T) {
		clock := newFakeClock(baseTime)
		sleeper := &sleepRecorder{}
		access0 := makeJWT("u", baseTime.Unix()+3600)
		refresh0 := makeJWT("u", baseTime.Unix()+86400)
		secrets := []string{testPassword, refresh0, access0}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v3/login":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":"invalid credentials password=%s access=%s"}`, testPassword, access0)
			case "/v3/refresh":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":"invalid refresh=%s"}`, refresh0)
			default:
				http.Error(w, "unexpected path", http.StatusNotFound)
			}
		}))
		defer srv.Close()

		am := newTestAuthManager(t, srv, clock, sleeper, DefaultMinLoginInterval, DefaultRefreshSkew)
		// Seed a session state as if a prior login had succeeded.
		am.Login(ctx)
		_, err := am.InvalidateAndRefresh(ctx, access0)
		if err == nil {
			t.Fatalf("InvalidateAndRefresh: expected error when refresh and login both fail")
		}
		if msg := err.Error(); !redacted(msg, secrets) {
			t.Errorf("error leaks secrets: %q", msg)
		}
	})
}

func redacted(msg string, secrets []string) bool {
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			return false
		}
	}
	return true
}
