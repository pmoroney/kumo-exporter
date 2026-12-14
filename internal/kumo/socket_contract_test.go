package kumo

// Contract tests for Forgejo Issue #14 (Red phase), per
// docs/specs/0001-kumo-v3-go-exporter.md section 3.7 (Socket.IO v4 HTTP
// long-poll streaming client).
//
// All tests are hermetic (httptest only, fake TokenProvider) and must pass
// with -race. They are expected to FAIL against the compile-only stubs.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// openPacket is the verbatim Engine.IO open fixture from the spec.
const openPacket = `0{"sid":"abc123sid","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`

const (
	testUserID  = "user-uuid-1234"
	testSerial  = "SERIAL001"
	initialTokn = "access-token-1"
)

// wantSubscribeBatch is the exact initial subscription/nudge POST body for
// one user and one serial, per spec section 3.7 step 3.
const wantSubscribeBatch = `42["subscribe","","user-uuid-1234"]` + "\x1e" +
	`42["subscribe","SERIAL001"]` + "\x1e" +
	`42["device_status_v2","SERIAL001"]` + "\x1e" +
	`42["force_adapter_request","SERIAL001","iuStatus"]`

type recordedRequest struct {
	method string
	path   string
	query  url.Values
	body   string
	header http.Header
}

// getStep is a single scripted GET response. Pairing the body and status in
// one step keeps the script deterministic: each GET is answered by exactly
// the step that was queued for it, in order.
type getStep struct {
	body   string
	status int
}

// scriptedServer scripts ordered GET responses and records all POST bodies.
type scriptedServer struct {
	mu           sync.Mutex
	getSteps     []getStep
	posts        []recordedRequest
	gets         []recordedRequest
	pingMode     bool
	stopPing     chan struct{}
	blockMode    bool
	blockEntered chan struct{}
	ts           *httptest.Server
}

func newScriptedSocketServer(t *testing.T) *scriptedServer {
	t.Helper()
	s := &scriptedServer{
		stopPing:     make(chan struct{}),
		blockEntered: make(chan struct{}),
	}
	s.ts = httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(s.ts.Close)
	return s
}

func (s *scriptedServer) handler(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.mu.Lock()
		s.gets = append(s.gets, recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			header: r.Header.Clone(),
		})
		var body string
		status := http.StatusOK
		var block bool
		switch {
		case len(s.getSteps) > 0:
			step := s.getSteps[0]
			s.getSteps = s.getSteps[1:]
			body = step.body
			status = step.status
		case s.pingMode:
			select {
			case <-s.stopPing:
				body = "1" // terminate the Run loop
			default:
				body = "2" // Engine.IO ping
			}
		case s.blockMode:
			block = true
		}
		s.mu.Unlock()

		if block {
			select {
			case s.blockEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "text/plain;charset=UTF-8")
		w.WriteHeader(status)
		if body != "" {
			_, _ = w.Write([]byte(body))
		}
		return
	}

	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		rec := recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.Query(),
			body:   string(raw),
			header: r.Header.Clone(),
		}
		s.mu.Lock()
		s.posts = append(s.posts, rec)
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}

	http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
}

func (s *scriptedServer) pushGet(body string) {
	s.mu.Lock()
	s.getSteps = append(s.getSteps, getStep{body: body, status: http.StatusOK})
	s.mu.Unlock()
}

func (s *scriptedServer) pushGetStatus(status int, body string) {
	s.mu.Lock()
	s.getSteps = append(s.getSteps, getStep{body: body, status: status})
	s.mu.Unlock()
}

func (s *scriptedServer) enablePingMode() {
	s.mu.Lock()
	s.pingMode = true
	s.mu.Unlock()
}

func (s *scriptedServer) stopPinging() {
	close(s.stopPing)
}

func (s *scriptedServer) postsCopy() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.posts...)
}

func (s *scriptedServer) getsCopy() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.gets...)
}

// fakeTokenProvider records InvalidateAndRefresh calls.
type fakeTokenProvider struct {
	mu         sync.Mutex
	token      string
	refreshes  int
	lastFailed string
}

func newFakeTokenProvider() *fakeTokenProvider {
	return &fakeTokenProvider{token: initialTokn}
}

func (f *fakeTokenProvider) AccessToken(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, nil
}

func (f *fakeTokenProvider) InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshes++
	f.lastFailed = failedToken
	f.token = "refreshed-token"
	return f.token, nil
}

func (f *fakeTokenProvider) snapshot() (refreshes int, lastFailed string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes, f.lastFailed
}

func newTestSocketClient(t *testing.T, srv *scriptedServer, tokens *fakeTokenProvider) *SocketClient {
	t.Helper()
	client, err := NewSocketClient(SocketConfig{
		SocketURL:  srv.ts.URL,
		Tokens:     tokens,
		HTTPClient: srv.ts.Client(),
		Now:        time.Now,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewSocketClient returned error: %v", err)
	}
	return client
}

// requireAuthHeaders checks the Bearer Authorization and Content-Type
// contracts for a socket.io request.
func requireAuthHeaders(t *testing.T, rec recordedRequest, withContentType bool) {
	t.Helper()
	if got := rec.header.Get("Authorization"); got == "" {
		t.Errorf("%s %s: missing Authorization: Bearer header", rec.method, rec.path)
	}
	if withContentType {
		if got := rec.header.Get("Content-Type"); got != "text/plain;charset=UTF-8" {
			t.Errorf("POST %s: Content-Type = %q, want %q", rec.path, got, "text/plain;charset=UTF-8")
		}
	}
}

// TestSocketConnectSubscribeAndEventDispatch verifies the EIO handshake,
// "40" namespace connect, batched initial subscribe/device_status_v2/
// force_adapter_request POSTs, and \x1e-delimited event delivery.
func TestSocketConnectSubscribeAndEventDispatch(t *testing.T) {
	srv := newScriptedSocketServer(t)
	srv.pushGet(openPacket) // Engine.IO open
	srv.pushGet("40")       // namespace connect ack
	srv.pushGet(strings.Join([]string{
		`42["device_update",{"deviceSerial":"SERIAL001","roomTemp":21.5,"humidity":47,"spHeat":20.0,"spCool":24.5,"power":1,"operationMode":"heat","fanSpeed":"auto","airDirection":"swing","rssi":-54,"connected":true,"displayConfig":{"filter":false,"defrost":false,"hotAdjust":false,"standby":false}}]`,
		`42["sensor_update",{"deviceSerial":"SERIAL001","temperature":21.2,"humidity":48,"battery":92}]`,
		`42["adapter_update",{"deviceSerial":"SERIAL001","routerRssi":-58,"zoneName":"Living Room"}]`,
		`42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`,
	}, "\x1e")) // \x1e-delimited event batch
	srv.pushGet("1") // terminate Run

	tokens := newFakeTokenProvider()
	client := newTestSocketClient(t, srv, tokens)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	session, err := client.Connect(ctx, testUserID, []string{testSerial})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if sid := session.SID(); sid != "abc123sid" {
		t.Fatalf("SID() = %q, want %q", sid, "abc123sid")
	}

	var (
		evMu   sync.Mutex
		events []SocketEvent
	)
	onEvent := func(ev SocketEvent) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	}

	err = session.Run(ctx, onEvent)
	if !errors.Is(err, ErrSocketDisconnected) {
		t.Fatalf("Run returned %v, want ErrSocketDisconnected", err)
	}

	// --- Handshake GET: GET /socket.io/?EIO=4&transport=polling + Bearer ---
	gets := srv.getsCopy()
	posts := srv.postsCopy()
	if len(gets) < 3 {
		t.Fatalf("expected at least 3 GETs (open, connect ack, first poll), got %d", len(gets))
	}
	if len(posts) < 2 {
		t.Fatalf("expected at least 2 POSTs (40 connect, initial subscriptions), got %d", len(posts))
	}

	open := gets[0]
	if open.path != "/socket.io/" {
		t.Errorf("handshake GET path = %q, want %q", open.path, "/socket.io/")
	}
	if got := open.query.Get("EIO"); got != "4" {
		t.Errorf("handshake GET EIO = %q, want %q", got, "4")
	}
	if got := open.query.Get("transport"); got != "polling" {
		t.Errorf("handshake GET transport = %q, want %q", got, "polling")
	}
	if got := open.header.Get("Authorization"); got != "Bearer "+initialTokn {
		t.Errorf("handshake GET Authorization = %q, want %q", got, "Bearer "+initialTokn)
	}

	// --- Namespace connect POST "40" ---
	connect := posts[0]
	if connect.body != "40" {
		t.Errorf("first POST body = %q, want %q", connect.body, "40")
	}
	if got := connect.query.Get("sid"); got != "abc123sid" {
		t.Errorf("connect POST sid = %q, want %q", got, "abc123sid")
	}
	requireAuthHeaders(t, connect, true)

	// --- Connect ack GET carries sid ---
	ack := gets[1]
	if got := ack.query.Get("sid"); got != "abc123sid" {
		t.Errorf("connect ack GET sid = %q, want %q", got, "abc123sid")
	}
	requireAuthHeaders(t, ack, false)

	// --- Batched initial subscriptions / nudges in a single POST ---
	sub := posts[1]
	if got := sub.query.Get("sid"); got != "abc123sid" {
		t.Errorf("subscribe POST sid = %q, want %q", got, "abc123sid")
	}
	requireAuthHeaders(t, sub, true)
	if sub.body != wantSubscribeBatch {
		t.Errorf("subscribe POST body = %q\nwant        %q", sub.body, wantSubscribeBatch)
	}

	// --- \x1e-delimited event delivery via onEvent ---
	evMu.Lock()
	defer evMu.Unlock()
	if len(events) != 4 {
		t.Fatalf("delivered %d events, want 4 (kinds: %v)", len(events), kindsOf(events))
	}
	if events[0].Kind != EventDeviceUpdate || events[0].DeviceUpdate == nil {
		t.Fatalf("event[0] = %+v, want EventDeviceUpdate", events[0])
	}
	du := events[0].DeviceUpdate
	if du.DeviceSerial != testSerial {
		t.Errorf("device_update.DeviceSerial = %q, want %q", du.DeviceSerial, testSerial)
	}
	if du.RoomTemp == nil || *du.RoomTemp != 21.5 {
		t.Errorf("device_update.RoomTemp = %v, want 21.5", du.RoomTemp)
	}
	if du.OperationMode == nil || *du.OperationMode != "heat" {
		t.Errorf("device_update.OperationMode = %v, want heat", du.OperationMode)
	}

	if events[1].Kind != EventSensorUpdate || events[1].SensorUpdate == nil {
		t.Fatalf("event[1] = %+v, want EventSensorUpdate", events[1])
	}
	su := events[1].SensorUpdate
	if su.Temperature == nil || *su.Temperature != 21.2 {
		t.Errorf("sensor_update.Temperature = %v, want 21.2", su.Temperature)
	}
	if su.Battery == nil || *su.Battery != 92 {
		t.Errorf("sensor_update.Battery = %v, want 92", su.Battery)
	}

	if events[2].Kind != EventAdapterUpdate || events[2].AdapterUpdate == nil {
		t.Fatalf("event[2] = %+v, want EventAdapterUpdate", events[2])
	}
	au := events[2].AdapterUpdate
	if au.RouterRSSI == nil || *au.RouterRSSI != -58 {
		t.Errorf("adapter_update.RouterRSSI = %v, want -58", au.RouterRSSI)
	}
	if au.ZoneName != "Living Room" {
		t.Errorf("adapter_update.ZoneName = %q, want %q", au.ZoneName, "Living Room")
	}

	if events[3].Kind != EventDeviceStatus || events[3].DeviceStatus == nil {
		t.Fatalf("event[3] = %+v, want EventDeviceStatus", events[3])
	}
	if events[3].DeviceStatus.Status != "connected" {
		t.Errorf("device_status_v2.Status = %q, want %q", events[3].DeviceStatus.Status, "connected")
	}
}

func kindsOf(events []SocketEvent) []EventKind {
	out := make([]EventKind, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Kind)
	}
	return out
}

// TestSocketPingPongAndDisconnect verifies EIO ping "2" triggers an immediate
// "3" pong POST and that "1" or "41" terminates Run with
// ErrSocketDisconnected.
func TestSocketPingPongAndDisconnect(t *testing.T) {
	t.Run("ping then engine close packet", func(t *testing.T) {
		srv := newScriptedSocketServer(t)
		srv.pushGet(openPacket)
		srv.pushGet("40") // connect ack
		srv.pushGet("2")  // Engine.IO ping
		srv.pushGet("1")  // Engine.IO close

		tokens := newFakeTokenProvider()
		client := newTestSocketClient(t, srv, tokens)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		session, err := client.Connect(ctx, testUserID, nil)
		if err != nil {
			t.Fatalf("Connect failed: %v", err)
		}
		err = session.Run(ctx, nil)
		if !errors.Is(err, ErrSocketDisconnected) {
			t.Fatalf("Run returned %v, want ErrSocketDisconnected", err)
		}

		posts := srv.postsCopy()
		if len(posts) != 3 {
			t.Fatalf("expected 3 POSTs (40, subscribe, 3), got %d: %v", len(posts), postBodies(posts))
		}
		if posts[0].body != "40" {
			t.Errorf("first POST body = %q, want %q", posts[0].body, "40")
		}
		wantUserSub := `42["subscribe","","user-uuid-1234"]`
		if posts[1].body != wantUserSub {
			t.Errorf("second POST body = %q, want %q", posts[1].body, wantUserSub)
		}
		if posts[2].body != "3" {
			t.Errorf("pong POST body = %q, want %q", posts[2].body, "3")
		}
		requireAuthHeaders(t, posts[2], true)
	})

	t.Run("ping then 41 namespace disconnect", func(t *testing.T) {
		srv := newScriptedSocketServer(t)
		srv.pushGet(openPacket)
		srv.pushGet("40") // connect ack
		srv.pushGet("2")  // Engine.IO ping
		srv.pushGet("41") // Socket.IO disconnect

		tokens := newFakeTokenProvider()
		client := newTestSocketClient(t, srv, tokens)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		session, err := client.Connect(ctx, testUserID, nil)
		if err != nil {
			t.Fatalf("Connect failed: %v", err)
		}
		err = session.Run(ctx, nil)
		if !errors.Is(err, ErrSocketDisconnected) {
			t.Fatalf("Run returned %v, want ErrSocketDisconnected", err)
		}

		posts := srv.postsCopy()
		foundPong := false
		for _, p := range posts {
			if p.body == "3" {
				foundPong = true
			}
		}
		if !foundPong {
			t.Errorf("expected a pong POST with body %q among %v", "3", postBodies(posts))
		}
	})
}

// TestSocketAuthRejection44TriggersRefresh verifies 44... connect_error or
// HTTP 401/403 during namespace connect or polling invokes
// TokenProvider.InvalidateAndRefresh and returns ErrSocketAuthRejected.
func TestSocketAuthRejection44TriggersRefresh(t *testing.T) {
	t.Run("44 during namespace connect", func(t *testing.T) {
		srv := newScriptedSocketServer(t)
		srv.pushGet(openPacket)
		srv.pushGet(`44[403]`) // connect_error

		tokens := newFakeTokenProvider()
		client := newTestSocketClient(t, srv, tokens)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		_, err := client.Connect(ctx, testUserID, []string{testSerial})
		if !errors.Is(err, ErrSocketAuthRejected) {
			t.Fatalf("Connect returned %v, want ErrSocketAuthRejected", err)
		}
		refreshes, lastFailed := tokens.snapshot()
		if refreshes != 1 {
			t.Errorf("InvalidateAndRefresh called %d times, want 1", refreshes)
		}
		if lastFailed != initialTokn {
			t.Errorf("InvalidateAndRefresh failedToken = %q, want %q", lastFailed, initialTokn)
		}
	})

	t.Run("44 during long-poll", func(t *testing.T) {
		srv := newScriptedSocketServer(t)
		srv.pushGet(openPacket)
		srv.pushGet("40") // connect ack
		srv.pushGet(`44[403]`)

		tokens := newFakeTokenProvider()
		client := newTestSocketClient(t, srv, tokens)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		session, err := client.Connect(ctx, testUserID, []string{testSerial})
		if err != nil {
			t.Fatalf("Connect failed: %v", err)
		}
		err = session.Run(ctx, nil)
		if !errors.Is(err, ErrSocketAuthRejected) {
			t.Fatalf("Run returned %v, want ErrSocketAuthRejected", err)
		}
		refreshes, lastFailed := tokens.snapshot()
		if refreshes != 1 {
			t.Errorf("InvalidateAndRefresh called %d times, want 1", refreshes)
		}
		if lastFailed != initialTokn {
			t.Errorf("InvalidateAndRefresh failedToken = %q, want %q", lastFailed, initialTokn)
		}
	})

	t.Run("HTTP 401 during long-poll", func(t *testing.T) {
		srv := newScriptedSocketServer(t)
		srv.pushGet(openPacket)
		srv.pushGet("40")          // connect ack
		srv.pushGetStatus(401, "") // unauthorized poll

		tokens := newFakeTokenProvider()
		client := newTestSocketClient(t, srv, tokens)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		session, err := client.Connect(ctx, testUserID, []string{testSerial})
		if err != nil {
			t.Fatalf("Connect failed: %v", err)
		}
		err = session.Run(ctx, nil)
		if !errors.Is(err, ErrSocketAuthRejected) {
			t.Fatalf("Run returned %v, want ErrSocketAuthRejected", err)
		}
		refreshes, _ := tokens.snapshot()
		if refreshes != 1 {
			t.Errorf("InvalidateAndRefresh called %d times, want 1", refreshes)
		}
	})
}

// TestSocketForceAdapterRequestConcurrency verifies concurrent
// ForceAdapterRequest calls serialize safely with active EIO ping/pong
// polling (must pass under go test -race).
func TestSocketForceAdapterRequestConcurrency(t *testing.T) {
	srv := newScriptedSocketServer(t)
	srv.pushGet(openPacket)
	srv.pushGet("40") // connect ack; remaining polls ping "2" until stopped
	srv.enablePingMode()

	tokens := newFakeTokenProvider()
	client := newTestSocketClient(t, srv, tokens)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	session, err := client.Connect(ctx, testUserID, []string{testSerial})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- session.Run(ctx, nil)
	}()

	const workers = 8
	const callsPerWorker = 5
	wantBody := `42["force_adapter_request","SERIAL001","iuStatus"]` + "\x1e" +
		`42["force_adapter_request","SERIAL002","iuStatus"]`

	var (
		errMu sync.Mutex
		errs  []string
	)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < callsPerWorker; j++ {
				if err := session.ForceAdapterRequest(ctx, []string{"SERIAL001", "SERIAL002"}); err != nil {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("worker %d call %d: %v", worker, j, err))
					errMu.Unlock()
					return
				}
			}
		}(i)
	}
	wg.Wait()
	srv.stopPinging()

	runErr := <-done
	if !errors.Is(runErr, ErrSocketDisconnected) {
		t.Fatalf("Run returned %v, want ErrSocketDisconnected", runErr)
	}

	errMu.Lock()
	if len(errs) > 0 {
		t.Errorf("ForceAdapterRequest errors: %s", strings.Join(errs, "; "))
	}
	errMu.Unlock()

	posts := srv.postsCopy()
	forceCount, pongCount := 0, 0
	for _, p := range posts {
		switch p.body {
		case wantBody:
			forceCount++
			requireAuthHeaders(t, p, true)
		case "3":
			pongCount++
		}
	}
	if forceCount != workers*callsPerWorker {
		t.Errorf("recorded %d force_adapter_request POSTs, want %d (bodies seen: %v)",
			forceCount, workers*callsPerWorker, postBodies(posts))
	}
	if pongCount == 0 {
		t.Errorf("expected at least one ping/pong POST (body %q) during polling", "3")
	}
}

// TestSocketContextCancellationCleanExit verifies canceling ctx while blocked
// on a long-poll GET aborts promptly without goroutine leaks.
func TestSocketContextCancellationCleanExit(t *testing.T) {
	srv := newScriptedSocketServer(t)
	srv.pushGet(openPacket)
	srv.pushGet("40") // connect ack
	srv.mu.Lock()
	srv.blockMode = true // subsequent polls block until the request ctx is canceled
	srv.mu.Unlock()

	baseline := runtime.NumGoroutine()

	tokens := newFakeTokenProvider()
	client := newTestSocketClient(t, srv, tokens)

	ctx, cancel := context.WithCancel(context.Background())

	session, err := client.Connect(ctx, testUserID, []string{testSerial})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- session.Run(ctx, nil)
	}()

	// Wait until Run is blocked on the long-poll GET, then cancel.
	select {
	case <-srv.blockEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Run to enter a long-poll GET")
	}
	cancel()

	select {
	case runErr := <-done:
		if runErr == nil {
			t.Fatal("Run returned nil after context cancellation, want a non-nil error")
		}
		if !errors.Is(runErr, context.Canceled) {
			t.Errorf("Run error = %v, want errors.Is(err, context.Canceled)", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return promptly after context cancellation")
	}

	// No goroutine leaks after clean exit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if n := runtime.NumGoroutine(); n <= baseline {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("goroutine leak: %d goroutines remain (baseline %d)", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func postBodies(posts []recordedRequest) []string {
	out := make([]string, 0, len(posts))
	for _, p := range posts {
		out = append(out, p.body)
	}
	return out
}
