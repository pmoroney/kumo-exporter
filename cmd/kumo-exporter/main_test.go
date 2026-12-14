package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	mu     sync.Mutex
	buffer *bytes.Buffer
}

func newLogCapturer() *logCapturer {
	return &logCapturer{
		buffer: new(bytes.Buffer),
	}
}

func (c *logCapturer) Write(p []byte) (n int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buffer.Write(p)
}

func (c *logCapturer) Handler() slog.Handler {
	return slog.NewTextHandler(c, nil)
}

func (c *logCapturer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buffer.String()
}

func (c *logCapturer) contains(s string) bool {
	return strings.Contains(c.String(), s)
}

// mockKumoServer simulates both REST and Socket.IO endpoints
type mockKumoServer struct {
	restSrv   *httptest.Server
	socketSrv *httptest.Server
	mu        sync.Mutex
	up        bool
	sessions  map[string]*sessionState
}

type sessionState struct {
	pollCount int
	done      chan struct{}
}

func newMockKumoServer() *mockKumoServer {
	m := &mockKumoServer{
		up:       true,
		sessions: make(map[string]*sessionState),
	}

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
			var req struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Username != "user" || (req.Password != "pass" && req.Password != "SECRET_PASSWORD_123") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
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

			m.mu.Lock()
			state, ok := m.sessions[sid]
			if !ok {
				state = &sessionState{done: make(chan struct{})}
				m.sessions[sid] = state
			}
			state.pollCount++
			count := state.pollCount
			m.mu.Unlock()

			switch count {
			case 1:
				fmt.Fprint(w, `40`)
			case 2:
				// Use \x1e as separator
				fmt.Fprint(w, "42[\"device_update\",{\"deviceSerial\":\"SERIAL001\",\"roomTemp\":22.0}]\x1e42[\"sensor_update\",{\"deviceSerial\":\"SERIAL001\",\"temperature\":21.2,\"humidity\":48,\"battery\":92}]\x1e42[\"adapter_update\",{\"deviceSerial\":\"SERIAL001\",\"routerRssi\":-58,\"zoneName\":\"Living Room\"}]")
			default:
				<-state.done
			}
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
	m.mu.Lock()
	for _, s := range m.sessions {
		close(s.done)
	}
	m.mu.Unlock()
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

func checkHealthz(t *testing.T, addr string) (int, string) {
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func pollUntil(t *testing.T, timeout time.Duration, interval time.Duration, predicate func() bool, name string) {
	start := time.Now()
	for time.Since(start) < timeout {
		if predicate() {
			return
		}
		time.Sleep(interval)
	}
	t.Fatalf("timeout waiting for %s", name)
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

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, cfg, logger, ln)
	}()

	// Verify healthz
	pollUntil(t, 5*time.Second, 100*time.Millisecond, func() bool {
		code, body := checkHealthz(t, addr)
		return code == http.StatusOK && body == "ok\n"
	}, "/healthz 200 ok")

	// Verify metrics bootstrap
	pollUntil(t, 5*time.Second, 100*time.Millisecond, func() bool {
		metrics := readMetrics(t, addr)
		return strings.Contains(metrics, "kumo_exporter_up 1")
	}, "kumo_exporter_up 1")

	// Verify full metrics including Socket.IO updates
	pollUntil(t, 10*time.Second, 200*time.Millisecond, func() bool {
		metrics := readMetrics(t, addr)
		required := []string{
			"kumo_room_temperature_celsius",
			"kumo_sensor_temperature_celsius",
			"kumo_humidity_percent",
			"kumo_setpoint_heat_celsius",
			"kumo_setpoint_cool_celsius",
			"kumo_standby_status",
			"kumo_filter_dirty",
			"kumo_defrost_active",
			"kumo_sensor_battery_percent",
			"kumo_wifi_rssi",
			"kumo_mode_info",
			"kumo_fan_speed_info",
			"kumo_vane_direction_info",
			"kumo_runstate_info",
			"kumo_unit_connected",
		}
		for _, r := range required {
			if !strings.Contains(metrics, r) {
				return false
			}
		}
		// Check for a specific value from Socket.IO mock
		return strings.Contains(metrics, `kumo_room_temperature_celsius{unit_name="Living Room"} 22`)
	}, "full metrics with live updates")

	cancel()
	if err := <-errCh; err != nil {
		t.Errorf("run returned error: %v", err)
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

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, cfg, logger, ln)
	}()

	// 1. Verify /healthz is 200 and /metrics shows up 0 while upstream is 503
	pollUntil(t, 5*time.Second, 100*time.Millisecond, func() bool {
		code, body := checkHealthz(t, addr)
		if code != http.StatusOK || body != "ok\n" {
			return false
		}
		metrics := readMetrics(t, addr)
		return strings.Contains(metrics, "kumo_exporter_up 0")
	}, "metrics up 0 during outage")

	// 2. Recover upstream
	m.setUp(true)

	// 3. Poll until kumo_exporter_up 1 (expecting recovery after ~10s due to MinLoginInterval)
	pollUntil(t, 15*time.Second, 200*time.Millisecond, func() bool {
		metrics := readMetrics(t, addr)
		return strings.Contains(metrics, "kumo_exporter_up 1")
	}, "metrics up 1 after recovery")

	cancel()
	if err := <-errCh; err != nil {
		t.Errorf("run returned error: %v", err)
	}
}

func TestEndToEndLogsRedactCredentialsAndTokens(t *testing.T) {
	m := newMockKumoServer()
	defer m.Close()

	capturer := newLogCapturer()
	logger := slog.New(capturer.Handler())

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
	addr := ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, cfg, logger, ln)
	}()

	// Trigger some logs: wait for bootstrap and perform a scrape
	pollUntil(t, 5*time.Second, 100*time.Millisecond, func() bool {
		metrics := readMetrics(t, addr)
		return strings.Contains(metrics, "kumo_exporter_up 1")
	}, "bootstrap for logs")

	cancel()
	<-errCh

	logs := capturer.String()
	if logs == "" {
		t.Error("captured logs are empty")
	}

	if capturer.contains("SECRET_PASSWORD_123") {
		t.Error("logs contain raw password")
	}

	// Check that neither the original nor the mock JWT tokens appear
	// Mock server returns "eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ"
	forbidden := []string{
		"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ",
		"eyJ.eyJpZCI6InVzZXItMSIsImV4cCI6OTk5OTk5OTk5OX0.eyJ-new",
	}
	for _, token := range forbidden {
		if capturer.contains(token) {
			t.Errorf("logs contain raw token: %s", token)
		}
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
	addr := ln.Addr().String()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, cfg, logger, ln)
	}()

	// Wait until exporter is up and running
	pollUntil(t, 5*time.Second, 100*time.Millisecond, func() bool {
		metrics := readMetrics(t, addr)
		return strings.Contains(metrics, "kumo_exporter_up 1")
	}, "exporter up for shutdown test")

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("run returned error on shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("shutdown took too long")
	}

	// Verify listener is closed
	_, err = http.Get("http://" + addr + "/healthz")
	if err == nil {
		t.Error("expected request to fail after shutdown, but it succeeded")
	}
}
