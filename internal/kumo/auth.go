package kumo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var jwtRegex = regexp.MustCompile(`eyJ[a-zA-Z0-9_-]+\.eyJ[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+`)

const (
	AppVersion              = "3.2.4"
	AppEnv                  = "prd"
	DefaultMinLoginInterval = 10 * time.Second
	DefaultRefreshSkew      = 60 * time.Second
	MaxResponseBodyBytes    = 4 << 20
)

var ErrUnauthorized = errors.New("kumo: unauthorized")

type APIError struct {
	Method     string
	Path       string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("kumo: %s %s failed with status %d", e.Method, e.Path, e.StatusCode)
}

type JWTClaims struct {
	ID  string `json:"id"`
	Exp int64  `json:"exp"`
}

func ParseJWTClaims(token string) (JWTClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return JWTClaims{}, errors.New("invalid JWT: expected 3 parts")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return JWTClaims{}, fmt.Errorf("decode JWT payload: %w", err)
	}
	var claims JWTClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return JWTClaims{}, fmt.Errorf("unmarshal JWT claims: %w", err)
	}
	return claims, nil
}

func ApplyV3Headers(h http.Header, bearerToken string) {
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("x-app-version", AppVersion)
	h.Set("app-env", AppEnv)
	h.Set("x-allow-cache", "false")
	h.Set("Cache-Control", "no-cache, no-store")
	if bearerToken != "" {
		h.Set("Authorization", fmt.Sprintf("Bearer %s", bearerToken))
	}
}

func RedactSecrets(s string, secrets ...string) string {
	sortedSecrets := make([]string, len(secrets))
	copy(sortedSecrets, secrets)
	sort.Slice(sortedSecrets, func(i, j int) bool {
		return len(sortedSecrets[i]) > len(sortedSecrets[j])
	})

	for _, secret := range sortedSecrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	s = jwtRegex.ReplaceAllString(s, "[REDACTED]")
	return s
}

type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
	InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error)
}

type AuthConfig struct {
	BaseURL          string
	Username         string
	Password         string
	HTTPClient       *http.Client
	Now              func() time.Time
	Sleep            func(ctx context.Context, d time.Duration) error
	MinLoginInterval time.Duration
	RefreshSkew      time.Duration
}

type AuthManager struct {
	cfg AuthConfig

	mu           sync.Mutex
	userID       string
	accessToken  string
	refreshToken string
	accessExp    int64
	lastLogin    time.Time
}

func NewAuthManager(cfg AuthConfig) (*AuthManager, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if cfg.BaseURL != "" {
		cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	}
	if cfg.MinLoginInterval < DefaultMinLoginInterval {
		cfg.MinLoginInterval = DefaultMinLoginInterval
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = DefaultRefreshSkew
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	return &AuthManager{cfg: cfg}, nil
}

func (a *AuthManager) Login(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loginLocked(ctx)
}

func (a *AuthManager) loginLocked(ctx context.Context) (string, error) {
	now := a.cfg.Now()
	if !a.lastLogin.IsZero() {
		elapsed := now.Sub(a.lastLogin)
		if elapsed < a.cfg.MinLoginInterval {
			remaining := a.cfg.MinLoginInterval - elapsed
			if err := a.cfg.Sleep(ctx, remaining); err != nil {
				return "", err
			}
		}
	}

	body := map[string]any{
		"username":   a.cfg.Username,
		"password":   a.cfg.Password,
		"appVersion": AppVersion,
	}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/v3/login", bytes.NewReader(jsonBody))
	if err != nil {
		return "", err
	}
	h := req.Header
	ApplyV3Headers(h, "")

	a.lastLogin = a.cfg.Now()
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", a.redactErrorLocked(err, "")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", &APIError{
			Method:     http.MethodPost,
			Path:       "/v3/login",
			StatusCode: resp.StatusCode,
		}
	}

	var res struct {
		ID    string `json:"id"`
		Token struct {
			Access  string `json:"access"`
			Refresh string `json:"refresh"`
		} `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxResponseBodyBytes)).Decode(&res); err != nil {
		return "", err
	}

	claims, err := ParseJWTClaims(res.Token.Access)
	if err != nil {
		return "", err
	}

	a.userID = res.ID
	if a.userID == "" {
		a.userID = claims.ID
	}
	a.accessToken = res.Token.Access
	a.refreshToken = res.Token.Refresh
	a.accessExp = claims.Exp
	a.lastLogin = a.cfg.Now()

	return a.accessToken, nil
}

func (a *AuthManager) UserID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.userID
}

func (a *AuthManager) AccessToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.accessToken == "" {
		return a.loginLocked(ctx)
	}

	if a.accessExp > 0 && a.cfg.Now().Add(a.cfg.RefreshSkew).Unix() >= a.accessExp {
		// Proactive refresh
		return a.refreshLocked(ctx)
	}

	return a.accessToken, nil
}

func (a *AuthManager) InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.refreshLocked(ctx)
}

func (a *AuthManager) refreshLocked(ctx context.Context) (string, error) {
	if a.refreshToken == "" {
		return a.loginLocked(ctx)
	}

	body := map[string]string{"refresh": a.refreshToken}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/v3/refresh", bytes.NewReader(jsonBody))
	if err != nil {
		return "", err
	}
	h := req.Header
	ApplyV3Headers(h, a.refreshToken)

	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", a.redactErrorLocked(err, a.refreshToken)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var res struct {
			Access  string `json:"access"`
			Refresh string `json:"refresh"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, MaxResponseBodyBytes)).Decode(&res); err != nil {
			return "", err
		}
		claims, err := ParseJWTClaims(res.Access)
		if err != nil {
			return "", err
		}
		a.accessToken = res.Access
		a.accessExp = claims.Exp
		if res.Refresh != "" {
			a.refreshToken = res.Refresh
		}
		return a.accessToken, nil
	}

	// 400/401/403 from /v3/refresh falls back to /v3/login
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.refreshToken = "" // Clear stored refresh token
		return a.loginLocked(ctx)
	}

	return "", &APIError{
		Method:     http.MethodPost,
		Path:       "/v3/refresh",
		StatusCode: resp.StatusCode,
	}
}

func (a *AuthManager) DoJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error {
	token, err := a.AccessToken(ctx)
	if err != nil {
		return err
	}

	res, err := a.doRequest(ctx, method, path, reqBody, token)
	if err != nil {
		return err
	}

	if res.StatusCode == http.StatusUnauthorized {
		res.Body.Close()
		// Single retry
		token, err = a.InvalidateAndRefresh(ctx, token)
		if err != nil {
			return err
		}
		res, err = a.doRequest(ctx, method, path, reqBody, token)
		if err != nil {
			return err
		}
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return &APIError{
			Method:     method,
			Path:       path,
			StatusCode: res.StatusCode,
		}
	}

	if dst != nil {
		if err := json.NewDecoder(io.LimitReader(res.Body, MaxResponseBodyBytes)).Decode(dst); err != nil {
			return err
		}
	}

	return nil
}

func (a *AuthManager) doRequest(ctx context.Context, method, path string, reqBody []byte, token string) (*http.Response, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, a.cfg.BaseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	ApplyV3Headers(req.Header, token)

	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, a.redactError(err, token)
	}
	return resp, nil
}

func (a *AuthManager) redactError(err error, token string) error {
	if err == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.redactErrorLocked(err, token)
}

func (a *AuthManager) redactErrorLocked(err error, token string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	secrets := []string{a.cfg.Password, a.accessToken, a.refreshToken, token}
	return errors.New(RedactSecrets(msg, secrets...))
}
