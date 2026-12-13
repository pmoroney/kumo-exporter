package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaultsAndOverrides(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		expected Config
	}{
		{
			name: "minimal required",
			env: map[string]string{
				"KUMO_USERNAME": "user@example.com",
				"KUMO_PASSWORD": "password123",
			},
			expected: Config{
				Username:        "user@example.com",
				Password:        "password123",
				Port:            DefaultPort,
				RefreshInterval: DefaultRefreshInterval,
				BaseURL:         DefaultBaseURL,
				SocketURL:       DefaultSocketURL,
			},
		},
		{
			name: "full overrides with trailing slashes",
			env: map[string]string{
				"KUMO_USERNAME":         "  user@example.com  ",
				"KUMO_PASSWORD":         "password123",
				"EXPORTER_PORT":         "8080",
				"KUMO_REFRESH_INTERVAL": "30",
				"KUMO_BASE_URL":         "https://custom.base.com///",
				"KUMO_SOCKET_URL":       "http://custom.socket.com////",
			},
			expected: Config{
				Username:        "user@example.com",
				Password:        "password123",
				Port:            8080,
				RefreshInterval: 30 * time.Second,
				BaseURL:         "https://custom.base.com",
				SocketURL:       "http://custom.socket.com",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				val, ok := tt.env[key]
				return val, ok
			}
			cfg, err := Load(lookup)
			if err != nil {
				t.Fatalf("Load failed unexpectedly: %v", err)
			}
			if cfg != tt.expected {
				t.Errorf("Config mismatch\nexpected: %+v\ngot:      %+v", tt.expected, cfg)
			}
		})
	}
}

func TestLoadMissingRequiredCredentials(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"missing username", map[string]string{"KUMO_PASSWORD": "pw"}},
		{"empty username", map[string]string{"KUMO_USERNAME": " ", "KUMO_PASSWORD": "pw"}},
		{"missing password", map[string]string{"KUMO_USERNAME": "user"}},
		{"empty password", map[string]string{"KUMO_USERNAME": "user", "KUMO_PASSWORD": ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				val, ok := tt.env[key]
				return val, ok
			}
			_, err := Load(lookup)
			if err == nil {
				t.Fatal("expected error for missing required credentials, got nil")
			}
			// Verify raw password doesn't leak in error
			for k, v := range tt.env {
				if k == "KUMO_PASSWORD" && v != "" && strings.Contains(err.Error(), v) {
					t.Errorf("error string leaks password: %v", err)
				}
			}
		})
	}
}

func TestLoadInvalidPortAndRefreshInterval(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"port too low", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "EXPORTER_PORT": "0"}},
		{"port too high", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "EXPORTER_PORT": "65536"}},
		{"port non-numeric", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "EXPORTER_PORT": "abc"}},
		{"refresh too low", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_REFRESH_INTERVAL": "14"}},
		{"refresh too high", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_REFRESH_INTERVAL": "9999999999"}},
		{"refresh non-numeric", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_REFRESH_INTERVAL": "abc"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				val, ok := tt.env[key]
				return val, ok
			}
			_, err := Load(lookup)
			if err == nil {
				t.Fatal("expected error for invalid port/interval, got nil")
			}
		})
	}
}

func TestLoadInvalidURLs(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"invalid base url scheme", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_BASE_URL": "ftp://example.com"}},
		{"empty base url host", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_BASE_URL": "https://"}},
		{"malformed base url", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_BASE_URL": " ://bad"}},
		{"invalid socket url scheme", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_SOCKET_URL": "ws://example.com"}},
		{"empty socket url host", map[string]string{"KUMO_USERNAME": "u", "KUMO_PASSWORD": "p", "KUMO_SOCKET_URL": "https://"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				val, ok := tt.env[key]
				return val, ok
			}
			_, err := Load(lookup)
			if err == nil {
				t.Fatal("expected error for invalid URL, got nil")
			}
		})
	}
}

func TestConfigSecretRedaction(t *testing.T) {
	cfg := Config{
		Username:        "user",
		Password:        "super-secret-password",
		Port:            9555,
		RefreshInterval: 60 * time.Second,
		BaseURL:         "https://base.com",
		SocketURL:       "https://socket.com",
	}

	// Test String()
	s := cfg.String()
	if strings.Contains(s, "super-secret-password") {
		t.Errorf("Config.String() leaked password: %s", s)
	}
	if !strings.Contains(s, "[REDACTED]") {
		t.Errorf("Config.String() should contain [REDACTED]: %s", s)
	}

	// Test LogValue() via slog
	var logOutput string

	// Use a real logger with a buffer
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("config", "cfg", cfg)

	logOutput = buf.String()
	if strings.Contains(logOutput, "super-secret-password") {
		t.Errorf("slog output leaked password: %s", logOutput)
	}
	if !strings.Contains(logOutput, "[REDACTED]") {
		t.Errorf("slog output should contain [REDACTED]: %s", logOutput)
	}

}
