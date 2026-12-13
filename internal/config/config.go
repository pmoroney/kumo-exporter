package config

import (
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPort            = 9555
	DefaultRefreshInterval = 60 * time.Second
	MinRefreshInterval     = 15 * time.Second
	DefaultBaseURL         = "https://app-prod.kumocloud.com"
	DefaultSocketURL       = "https://socket-prod.kumocloud.com"
)

type Config struct {
	Username        string
	Password        string
	Port            int
	RefreshInterval time.Duration
	BaseURL         string
	SocketURL       string
}

// LoadFromEnv loads configuration from environment variables.
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load loads configuration using the provided lookup function.
func Load(lookupEnv func(string) (string, bool)) (Config, error) {
	cfg := Config{}

	// KUMO_USERNAME: required; trimmed; error if missing or empty.
	if val, ok := lookupEnv("KUMO_USERNAME"); !ok || strings.TrimSpace(val) == "" {
		return Config{}, fmt.Errorf("missing required environment variable KUMO_USERNAME")
	} else {
		cfg.Username = strings.TrimSpace(val)
	}

	// KUMO_PASSWORD: required; not trimmed; error if missing or "".
	// Raw password must never appear in any error string.
	if val, ok := lookupEnv("KUMO_PASSWORD"); !ok || val == "" {
		return Config{}, fmt.Errorf("missing required environment variable KUMO_PASSWORD")
	} else {
		cfg.Password = val
	}

	// EXPORTER_PORT: optional integer; defaults to 9555; must be in [1, 65535].
	if val, ok := lookupEnv("EXPORTER_PORT"); ok {
		port, err := strconv.Atoi(val)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("invalid EXPORTER_PORT: %q (must be an integer between 1 and 65535)", val)
		}
		cfg.Port = port
	} else {
		cfg.Port = DefaultPort
	}

	// KUMO_REFRESH_INTERVAL: optional integer seconds; defaults to 60s; error if non-integer or < 15.
	if val, ok := lookupEnv("KUMO_REFRESH_INTERVAL"); ok {
		secs, err := strconv.Atoi(val)
		if err != nil || secs < 15 || secs > int(math.MaxInt64/1000000000) {
			return Config{}, fmt.Errorf("invalid KUMO_REFRESH_INTERVAL: %q (must be an integer between 15 and %d)", val, int(math.MaxInt64/1000000000))
		}
		cfg.RefreshInterval = time.Duration(secs) * time.Second
	} else {
		cfg.RefreshInterval = DefaultRefreshInterval
	}

	// KUMO_BASE_URL: optional URL; defaults to DefaultBaseURL; must have http/https and non-empty host; trailing / stripped.
	if val, ok := lookupEnv("KUMO_BASE_URL"); ok {
		parsed, err := validateURL(val)
		if err != nil {
			return Config{}, fmt.Errorf("invalid KUMO_BASE_URL: %w", err)
		}
		cfg.BaseURL = parsed
	} else {
		cfg.BaseURL = DefaultBaseURL
	}

	// KUMO_SOCKET_URL: optional URL; defaults to DefaultSocketURL; must have http/https and non-empty host; trailing / stripped.
	if val, ok := lookupEnv("KUMO_SOCKET_URL"); ok {
		parsed, err := validateURL(val)
		if err != nil {
			return Config{}, fmt.Errorf("invalid KUMO_SOCKET_URL: %w", err)
		}
		cfg.SocketURL = parsed
	} else {
		cfg.SocketURL = DefaultSocketURL
	}

	return cfg, nil
}

func validateURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("could not parse URL %q: %v", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("URL %q must use http or https scheme", rawURL)
	}
	if u.Host == "" {
		return "", fmt.Errorf("URL %q must have a non-empty host", rawURL)
	}

	// Strip trailing slashes from the final string
	res := u.String()
	res = strings.TrimRight(res, "/")
	return res, nil
}

func (c Config) ListenAddr() string {
	return fmt.Sprintf(":%d", c.Port)
}

func (c Config) String() string {
	return fmt.Sprintf(
		"Config{Username: %q, Password: %q, Port: %d, RefreshInterval: %s, BaseURL: %q, SocketURL: %q}",
		c.Username, "[REDACTED]", c.Port, c.RefreshInterval, c.BaseURL, c.SocketURL,
	)
}

func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("username", c.Username),
		slog.String("password", "[REDACTED]"),
		slog.Int("port", c.Port),
		slog.Duration("refresh_interval", c.RefreshInterval),
		slog.String("base_url", c.BaseURL),
		slog.String("socket_url", c.SocketURL),
	)
}
