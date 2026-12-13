// Package kumo implements the Comfort V3 Cloud REST and Socket.IO clients.
//
// This file is a compile-only stub for Forgejo Issue #7 (Red phase).
// Signatures and exported identifiers follow docs/specs/0001-kumo-v3-go-exporter.md
// section 3.3. Behavior is intentionally unimplemented.
package kumo

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	AppVersion              = "3.2.4"
	AppEnv                  = "prd"
	DefaultMinLoginInterval = 10 * time.Second
	DefaultRefreshSkew      = 60 * time.Second
	MaxResponseBodyBytes    = 4 << 20
)

// ErrUnauthorized is returned when the API rejects the supplied token.
var ErrUnauthorized = errors.New("kumo: unauthorized")

// APIError describes a non-2xx Comfort V3 API response.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
}

// Error renders only method, path and status code; never response bodies.
func (e *APIError) Error() string {
	return "kumo: not implemented"
}

// JWTClaims is the decoded payload of a Comfort V3 JWT.
type JWTClaims struct {
	ID  string `json:"id"`
	Exp int64  `json:"exp"`
}

// ParseJWTClaims decodes the base64.RawURLEncoding JWT payload into JWTClaims.
func ParseJWTClaims(token string) (JWTClaims, error) {
	return JWTClaims{}, errors.New("not implemented")
}

// ApplyV3Headers sets the required Comfort V3 REST headers on h.
func ApplyV3Headers(h http.Header, bearerToken string) {
}

// RedactSecrets removes every non-empty secret from s.
func RedactSecrets(s string, secrets ...string) string {
	return s
}

// TokenProvider provides and refreshes Comfort V3 access tokens.
type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
	InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error)
}

var _ TokenProvider = (*AuthManager)(nil)

// AuthConfig configures an AuthManager.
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

// AuthManager manages Comfort V3 login, JWT refresh and authenticated requests.
//
// Zero value is not usable; construct via NewAuthManager.
type AuthManager struct {
	cfg AuthConfig
}

// NewAuthManager builds an AuthManager from cfg.
func NewAuthManager(cfg AuthConfig) (*AuthManager, error) {
	return &AuthManager{cfg: cfg}, nil
}

// Login performs POST /v3/login and returns the access token.
func (a *AuthManager) Login(ctx context.Context) (string, error) {
	return "", errors.New("not implemented")
}

// UserID returns the authenticated user id.
func (a *AuthManager) UserID() string {
	return ""
}

// AccessToken returns a valid access token, proactively refreshing before expiry.
func (a *AuthManager) AccessToken(ctx context.Context) (string, error) {
	return "", errors.New("not implemented")
}

// InvalidateAndRefresh discards failedToken and returns a fresh access token.
func (a *AuthManager) InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error) {
	return "", errors.New("not implemented")
}

// DoJSON performs an authenticated V3 request and decodes the JSON response into dst.
func (a *AuthManager) DoJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error {
	return errors.New("not implemented")
}
