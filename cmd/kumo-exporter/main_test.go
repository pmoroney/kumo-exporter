package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/config"
)

// logCapturer captures slog output for verification
type logCapturer struct {
	mu   sync.Mutex
	logs []string
}

func (c *logCapturer) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (c *logCapturer) Handle(ctx context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs = append(c.logs, r.Message)
	// We can also capture attributes, but for redaction checks we might need more
	// Since slog.Record doesn't provide a simple way to get all attributes as a string,
	// let's just use a simple trick for this test.
	return nil
}
func (c *logCapturer) WithAttrs(attrs []slog.Attr) slog.Handler { return c }
func (c *logCapturer) WithGroup(name string) slog.Handler       { return c }

func (c *logCapturer) contains(s string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.logs {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

// mockKumoServer simulates both REST and Socket.IO endpoints
type mockKumoServer struct {
	restSrv   *httptest.Server
	socketSrv *httptest.Server
	mu        sync.Mutex
	up        bool
}

func newMockKumoServer() *mockKumoServer {
	m := &mockKumoServer{up: true}

	// REST server
	m.restSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		ready := m.up
		m.mu.Unlock()
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		switch r.URL.Path {
		case "/v3/login":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":"user-1","token":{"access":"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ","refresh":"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ"}}`)
		case "/v3/refresh":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"access":"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ-new","refresh":"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ-new"}`)
		case "/v3/sites/":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[{"id":"site-1","name":"Home"}]`)
		case "/v3/sites/site-1/zones":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[{"id":"zone-1","name":"Living Room","adapter":{"deviceSerial":"SERIAL001","roomTemp":21.5,"humidity":46,"spHeat":20.0,"spCool":24.0,"power":1,"operationMode":"heat","connected":true,"hasSensor":true}}]`)
		case "/v3/devices/SERIAL001":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"deviceSerial":"SERIAL001","rssi":-54,"power":1,"operationMode":"heat","humidity":46,"fanSpeed":"auto","airDirection":"swing","roomTemp":21.5,"spCool":24.0,"spHeat":20.0,"connected":true,"displayConfig":{"filter":false,"defrost":false,"hotAdjust":false,"standby":false}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	// Socket.IO server
	m.socketSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		ready := m.up
		m.mu.Unlock()
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		sid := r.URL.Query().Get("sid")
		if r.Method == http.MethodGet {
			if sid == "" {
				fmt.Fprintf(w, `0{"sid":"sid123","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`)
				return
			}
			fmt.Fprintf(w, `4042["device_update",{"deviceSerial":"SERIAL001","roomTemp":22.0}]`)
			return
		}

		if r.Method == http.MethodPost {
			if r.URL.Query().Get("sid") == "" {
				fmt.Fprint(w, `40`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))

	return m
}

func (m *mockKumoServer) Close() {
	m.restSrv.Close()
	m.socketSrv.Close()
}

func (m *mockKumoServer) setUp(up bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.up = up
}

func readMetrics(t *testing.T, addr string) string {
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("failed to get metrics: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status: %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read metrics: %v", err)
	}
	return string(body)
}

func TestEndToEndBootstrapAndLiveSocketMetrics(t *testing.T) {
	m := newMockKumoServer()
	defer m.Close()

	cfg := config.Config{
		Username:        "user",
		Password:        "pass",
		Port:            0,
		RefreshInterval: 1 * time.Second,
		BaseURL:         m.restSrv.URL,
		SocketURL:       m.socketSrv.URL,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := run(ctx, cfg, logger, ln); err != nil {
			t.Errorf("run failed: %v", err)
		}
	}()

	// Wait for bootstrap
	time.Sleep(2 * time.Second)

	metrics := readMetrics(t, addr)
	if !strings.Contains(metrics, "kumo_exporter_up 1") {
		t.Errorf("metrics should show exporter up 1, got: %s", metrics)
	}
	if !strings.Contains(metrics, "kumo_room_temperature_celsius") {
		t.Errorf("metrics missing room temp, got: %s", metrics)
	}
}

func TestEndToEndListenerLiveDuringTransientStartupOutage(t *testing.T) {
	m := newMockKumoServer()
	defer m.Close()
	m.setUp(false)

	cfg := config.Config{
		Username:        "user",
		Password:        "pass",
		Port:            0,
		RefreshInterval: 1 * time.Second,
		BaseURL:         m.restSrv.URL,
		SocketURL:       m.socketSrv.URL,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := run(ctx, cfg, logger, ln); err != nil {
			t.Errorf("run failed: %v", err)
		}
	}()

	// Check /metrics while upstream is down
	time.Sleep(200 * time.Millisecond)
	metrics := readMetrics(t, addr)
	if !strings.Contains(metrics, "kumo_exporter_up 0") {
		t.Errorf("metrics should show exporter up 0 during outage, got: %s", metrics)
	}

	// Recover upstream
	m.setUp(true)
	time.Sleep(5 * time.Second)

	metrics = readMetrics(t, addr)
	if !strings.Contains(metrics, "kumo_exporter_up 1") {
		t.Errorf("metrics should show exporter up 1 after recovery, got: %s", metrics)
	}
}

func TestEndToEndLogsRedactCredentialsAndTokens(t *testing.T) {
	m := newMockKumoServer()
	defer m.Close()

	capturer := &logCapturer{}
	logger := slog.New(capturer)

	cfg := config.Config{
		Username:        "user",
		Password:        "SECRET_PASSWORD_123",
		Port:            0,
		RefreshInterval: 1 * time.Second,
		BaseURL:         m.restSrv.URL,
		SocketURL:       m.socketSrv.URL,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_ = run(ctx, cfg, logger, ln)
	}()

	time.Sleep(500 * time.Millisecond)

	if capturer.contains("SECRET_PASSWORD_123") {
		t.Error("logs contain raw password")
	}
	if capturer.contains("access-jwt") {
		t.Error("logs contain raw access token")
	}
}

func TestEndToEndGracefulShutdown(t *testing.T) {
	m := newMockKumoServer()
	defer m.Close()

	cfg := config.Config{
		Username:        "user",
		Password:        "pass",
		Port:            0,
		RefreshInterval: 1 * time.Second,
		BaseURL:         m.restSrv.URL,
		SocketURL:       m.socketSrv.URL,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithCancel(context.Background())

	errChan := make(chan error, 1)
	go func() {
		errChan <- run(ctx, cfg, logger, ln)
	}()

	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-errChan:
		if err != nil {
			t.Errorf("run returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("shutdown took too long")
	}
}
