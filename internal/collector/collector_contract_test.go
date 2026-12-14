// Contract tests for the liveness & REST fallback coordinator
// (docs/specs/0001-kumo-v3-go-exporter.md section 3.8).
package collector

import (
	"context"
	"errors"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/kumo"
)

// The real kumo clients must satisfy the collector's interfaces.
var (
	_ RESTClient    = (*kumo.Client)(nil)
	_ SocketSession = (*kumo.SocketSession)(nil)
)

// Test timing constants (also asserted against below).
const (
	testRefreshInterval = 20 * time.Millisecond
	testInitialBackoff  = 100 * time.Millisecond
	testMaxBackoff      = 1000 * time.Millisecond
)

func fptr[T any](v T) *T { return &v }

func testConfig(sleep *sleepRecorder) Config {
	return Config{
		RefreshInterval: testRefreshInterval,
		InitialBackoff:  testInitialBackoff,
		MaxBackoff:      testMaxBackoff,
		Sleep:           sleep.Call,
	}
}

func mkUnit(serial string, roomTemp float64, connected bool) domain.UnitState {
	return domain.UnitState{
		DeviceSerial: serial,
		UnitName:     "Unit " + serial,
		RoomTemp:     fptr(roomTemp),
		Connected:    connected,
	}
}

func unitOf(snap domain.Snapshot, serial string) (*domain.UnitState, bool) {
	for i := range snap.Units {
		if snap.Units[i].DeviceSerial == serial {
			return &snap.Units[i], true
		}
	}
	return nil, false
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

func expectRunExits(t *testing.T, cancel context.CancelFunc, runErr <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned error on ctx cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not exit promptly after ctx cancel")
	}
}

// sleepRecorder implements Config.Sleep without blocking and records the
// requested durations so backoff sequences can be asserted.
type sleepRecorder struct {
	mu   sync.Mutex
	durs []time.Duration
}

func (s *sleepRecorder) Call(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.durs = append(s.durs, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *sleepRecorder) durations() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.durs))
	copy(out, s.durs)
	return out
}

// fakeREST is a scriptable RESTClient. The first `failures` calls fail
// (optionally blocked on `hold`), and each call returns results[call-1]
// (or the last entry once exhausted).
type fakeREST struct {
	mu       sync.Mutex
	failures int
	err      error
	results  []kumo.BootstrapResult
	calls    int
	hold     chan struct{}
	holds    []chan struct{}
}

func (f *fakeREST) FetchAll(ctx context.Context) (kumo.BootstrapResult, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	fail := n <= f.failures
	var res kumo.BootstrapResult
	if len(f.results) > 0 {
		idx := n - 1
		if idx >= len(f.results) {
			idx = len(f.results) - 1
		}
		res = f.results[idx]
	}
	hold := f.hold
	if n-1 < len(f.holds) && f.holds[n-1] != nil {
		hold = f.holds[n-1]
	}
	f.mu.Unlock()

	if fail {
		if hold != nil {
			select {
			case <-hold:
			case <-ctx.Done():
				return kumo.BootstrapResult{}, ctx.Err()
			}
		}
		err := f.err
		if err == nil {
			err = errors.New("fake REST failure")
		}
		return kumo.BootstrapResult{}, err
	}
	return res, nil
}

func (f *fakeREST) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeSocket is a controllable SocketSession. Events pushed to `pump`
// are delivered to onEvent; closing `hangup` makes Run return a
// non-context error (simulating a server-side disconnect).
type fakeSocket struct {
	pump       chan kumo.SocketEvent
	hangup     chan struct{}
	hangupFast bool

	mu        sync.Mutex
	forceReqs [][]string
}

func newFakeSocket() *fakeSocket {
	return &fakeSocket{
		pump:   make(chan kumo.SocketEvent, 16),
		hangup: make(chan struct{}),
	}
}

func newDeadSocket() *fakeSocket {
	return &fakeSocket{
		pump:       make(chan kumo.SocketEvent, 1),
		hangup:     make(chan struct{}),
		hangupFast: true,
	}
}

func (s *fakeSocket) emit(ev kumo.SocketEvent) { s.pump <- ev }

func (s *fakeSocket) hangupNow() { close(s.hangup) }

func (s *fakeSocket) nudgeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.forceReqs)
}

func (s *fakeSocket) nudges() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.forceReqs))
	copy(out, s.forceReqs)
	return out
}

func (s *fakeSocket) Run(ctx context.Context, onEvent func(kumo.SocketEvent)) error {
	if s.hangupFast {
		return errors.New("fake socket: immediate hangup")
	}
	for {
		select {
		case ev := <-s.pump:
			onEvent(ev)
		case <-s.hangup:
			return errors.New("fake socket: hangup")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *fakeSocket) ForceAdapterRequest(ctx context.Context, serials []string) error {
	cp := make([]string, len(serials))
	copy(cp, serials)
	s.mu.Lock()
	s.forceReqs = append(s.forceReqs, cp)
	s.mu.Unlock()
	return nil
}

// TestBootstrapRetryAndReadyTransition verifies Snapshot().Ready stays false
// while initial FetchAll fails, backs off exponentially, and flips Ready=true
// with populated units once bootstrap succeeds.
func TestBootstrapRetryAndReadyTransition(t *testing.T) {
	if DefaultInitialBackoff != 2*time.Second {
		t.Fatalf("DefaultInitialBackoff = %v, want 2s", DefaultInitialBackoff)
	}
	if DefaultMaxBackoff != 60*time.Second {
		t.Fatalf("DefaultMaxBackoff = %v, want 60s", DefaultMaxBackoff)
	}
	if StaleMultiplier != 5 {
		t.Fatalf("StaleMultiplier = %d, want 5", StaleMultiplier)
	}

	sleep := &sleepRecorder{}
	hold1 := make(chan struct{})
	hold2 := make(chan struct{})
	rest := &fakeREST{
		failures: 2,
		err:      errors.New("fake REST bootstrap failure"),
		holds:    []chan struct{}{hold1, hold2},
		results: []kumo.BootstrapResult{
			{}, // call 1: fails (placeholder, never returned)
			{}, // call 2: fails (placeholder, never returned)
			{
				UserID: "user-123",
				Units: []domain.UnitState{
					mkUnit("AAA", 20.0, true),
					mkUnit("BBB", 19.5, false),
				},
			},
		},
	}
	var dials int32
	dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
		atomic.AddInt32(&dials, 1)
		return newFakeSocket(), nil
	}

	c, err := New(rest, dial, testConfig(sleep))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()

	// First bootstrap attempt is in flight (blocked on hold1).
	waitFor(t, 2*time.Second, "first bootstrap attempt", func() bool { return rest.callCount() >= 1 })
	if got := c.Snapshot().Ready; got {
		t.Fatalf("Snapshot().Ready = true while initial FetchAll is failing, want false")
	}
	close(hold1)

	// Second attempt started (blocked on hold2); success has not happened yet.
	waitFor(t, 2*time.Second, "second bootstrap attempt", func() bool { return rest.callCount() >= 2 })
	if got := c.Snapshot().Ready; got {
		t.Fatalf("Snapshot().Ready = true after two failed attempts, want false")
	}
	close(hold2)

	waitFor(t, 2*time.Second, "Ready=true after successful bootstrap", func() bool {
		s := c.Snapshot()
		return s.Ready && len(s.Units) == 2
	})
	snap := c.Snapshot()
	if u, ok := unitOf(snap, "AAA"); !ok || u.RoomTemp == nil || *u.RoomTemp != 20.0 {
		t.Fatalf("unit AAA missing or wrong after bootstrap: %+v", snap.Units)
	}
	if u, ok := unitOf(snap, "BBB"); !ok || u.Connected {
		t.Fatalf("unit BBB missing or wrong Connected after bootstrap: %+v", snap.Units)
	}

	// Backoff must double: InitialBackoff, 2*InitialBackoff.
	durs := sleep.durations()
	if len(durs) < 2 {
		t.Fatalf("recorded backoff sleeps = %v, want at least two", durs)
	}
	b0 := testInitialBackoff
	if durs[0] != b0 || durs[1] != 2*b0 {
		t.Fatalf("bootstrap backoff sequence = %v, want [%v %v] (exponential doubling)", durs, b0, 2*b0)
	}
	for _, d := range durs {
		if d > testMaxBackoff {
			t.Fatalf("backoff sleep %v exceeds MaxBackoff %v", d, testMaxBackoff)
		}
	}

	expectRunExits(t, cancel, runErr)
}

// TestLiveSocketEventsAndReconnectBackoff verifies device_update,
// adapter_update, sensor_update, and device_status_v2 update Snapshot()
// live, and socket disconnect triggers exponential backoff reconnects.
func TestLiveSocketEventsAndReconnectBackoff(t *testing.T) {
	sleep := &sleepRecorder{}
	rest := &fakeREST{
		results: []kumo.BootstrapResult{{
			UserID: "user-123",
			Units: []domain.UnitState{
				mkUnit("AAA", 20.0, true),
				mkUnit("BBB", 19.5, false),
			},
		}},
	}
	s1 := newFakeSocket()
	var (
		dials       int32
		dialMu      sync.Mutex
		dialUser    string
		dialSerials []string
	)
	dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
		n := atomic.AddInt32(&dials, 1)
		dialMu.Lock()
		dialUser = userID
		dialSerials = append([]string(nil), serials...)
		dialMu.Unlock()
		if n == 1 {
			return s1, nil
		}
		return newDeadSocket(), nil
	}

	c, err := New(rest, dial, testConfig(sleep))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()

	waitFor(t, 2*time.Second, "bootstrap complete", func() bool { return c.Snapshot().Ready })

	// Deliver all four event kinds and verify the live merge.
	s1.emit(kumo.SocketEvent{
		Kind:         kumo.EventDeviceUpdate,
		DeviceUpdate: &domain.DeviceUpdate{DeviceSerial: "AAA", RoomTemp: fptr(22.5)},
	})
	s1.emit(kumo.SocketEvent{
		Kind:          kumo.EventAdapterUpdate,
		AdapterUpdate: &domain.AdapterUpdate{DeviceSerial: "AAA", RouterRSSI: fptr(-55.0), ZoneName: "Kitchen"},
	})
	s1.emit(kumo.SocketEvent{
		Kind:         kumo.EventSensorUpdate,
		SensorUpdate: &domain.SensorUpdate{DeviceSerial: "AAA", Temperature: fptr(21.0), Battery: fptr(85.0)},
	})
	s1.emit(kumo.SocketEvent{
		Kind:         kumo.EventDeviceStatus,
		DeviceStatus: &domain.DeviceStatusUpdate{DeviceSerial: "AAA", Status: "connected"},
	})

	waitFor(t, 2*time.Second, "socket events merged into Snapshot", func() bool {
		u, ok := unitOf(c.Snapshot(), "AAA")
		return ok &&
			u.RoomTemp != nil && *u.RoomTemp == 22.5 &&
			u.UnitName == "Kitchen" &&
			u.RouterRSSI != nil && *u.RouterRSSI == -55.0 &&
			u.SensorTemp != nil && *u.SensorTemp == 21.0 &&
			u.SensorBattery != nil && *u.SensorBattery == 85.0 &&
			u.Connected
	})

	// Dial must have received the bootstrap user id and all unit serials.
	dialMu.Lock()
	gotUser := dialUser
	gotSerials := append([]string(nil), dialSerials...)
	dialMu.Unlock()
	if gotUser != "user-123" {
		t.Fatalf("dial userID = %q, want %q", gotUser, "user-123")
	}
	sort.Strings(gotSerials)
	if len(gotSerials) != 2 || gotSerials[0] != "AAA" || gotSerials[1] != "BBB" {
		t.Fatalf("dial serials = %v, want [AAA BBB]", gotSerials)
	}

	// Disconnect: the collector must redial with exponential backoff.
	s1.hangupNow()
	waitFor(t, 3*time.Second, "reconnect after disconnect", func() bool { return atomic.LoadInt32(&dials) >= 2 })

	durs := sleep.durations()
	if len(durs) < 2 {
		t.Fatalf("recorded reconnect sleeps = %v, want at least two", durs)
	}
	b0 := testInitialBackoff
	has := func(d time.Duration) bool {
		for _, x := range durs {
			if x == d {
				return true
			}
		}
		return false
	}
	if !has(b0) || !has(2*b0) {
		t.Fatalf("reconnect backoff %v must include initial %v and doubled %v", durs, b0, 2*b0)
	}
	doubled := false
	for i := 0; i+1 < len(durs); i++ {
		if durs[i+1] == 2*durs[i] {
			doubled = true
			break
		}
	}
	if !doubled {
		t.Fatalf("reconnect backoff %v shows no exponential doubling", durs)
	}
	for _, d := range durs {
		if d > testMaxBackoff {
			t.Fatalf("reconnect backoff sleep %v exceeds MaxBackoff %v", d, testMaxBackoff)
		}
	}

	expectRunExits(t, cancel, runErr)
}

// TestPeriodicNudgeOnlyConnectedAdapters verifies each RefreshInterval tick
// sends ForceAdapterRequest only for units with Connected==true while the
// socket is active and device_update events stay fresh, and that no REST
// fallback runs.
func TestPeriodicNudgeOnlyConnectedAdapters(t *testing.T) {
	sleep := &sleepRecorder{}
	rest := &fakeREST{
		results: []kumo.BootstrapResult{{
			UserID: "user-123",
			Units: []domain.UnitState{
				mkUnit("AAA", 20.0, true),
				mkUnit("BBB", 19.5, false),
			},
		}},
	}
	s1 := newFakeSocket()
	dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
		return s1, nil
	}

	c, err := New(rest, dial, testConfig(sleep))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()

	waitFor(t, 2*time.Second, "bootstrap complete", func() bool { return c.Snapshot().Ready })

	// Keep device_update events fresh so the staleness fallback must not fire.
	var pumpWG sync.WaitGroup
	pumpWG.Add(1)
	go func() {
		defer pumpWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			ev := kumo.SocketEvent{
				Kind:         kumo.EventDeviceUpdate,
				DeviceUpdate: &domain.DeviceUpdate{DeviceSerial: "AAA", RoomTemp: fptr(20.0)},
			}
			select {
			case s1.pump <- ev:
			case <-ctx.Done():
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	waitFor(t, 3*time.Second, "at least two ForceAdapterRequest nudges", func() bool {
		return s1.nudgeCount() >= 2
	})

	for i, nudge := range s1.nudges() {
		if len(nudge) != 1 || nudge[0] != "AAA" {
			t.Fatalf("nudge[%d] = %v, want exactly [AAA] (connected units only)", i, nudge)
		}
	}
	if n := rest.callCount(); n != 1 {
		t.Fatalf("REST FetchAll calls = %d, want 1 (no fallback while socket active and fresh)", n)
	}

	cancel()
	done := make(chan struct{})
	go func() { pumpWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("pump goroutine did not exit after ctx cancel")
	}
	expectRunExits(t, cancel, runErr)
}

// TestRESTFallbackOnDisconnectAndStalenessPreservesSensorData verifies a
// full REST FetchAll triggers when Socket.IO is disconnected OR after
// StaleMultiplier * RefreshInterval without device_update, while preserving
// existing SensorTemp, SensorBattery, and RouterRSSI.
func TestRESTFallbackOnDisconnectAndStalenessPreservesSensorData(t *testing.T) {
	t.Run("disconnect_triggers_fallback_and_preserves_sensor_fields", func(t *testing.T) {
		sleep := &sleepRecorder{}
		rest := &fakeREST{
			results: []kumo.BootstrapResult{
				{ // bootstrap scrape
					UserID: "user-123",
					Units:  []domain.UnitState{mkUnit("AAA", 20.0, true)},
				},
				{ // fallback scrape: updated room temp, no sensor fields
					UserID: "user-123",
					Units:  []domain.UnitState{mkUnit("AAA", 20.5, true)},
				},
			},
		}
		s1 := newFakeSocket()
		var dials int32
		dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
			n := atomic.AddInt32(&dials, 1)
			if n == 1 {
				return s1, nil
			}
			return newDeadSocket(), nil
		}

		c, err := New(rest, dial, testConfig(sleep))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runErr := make(chan error, 1)
		go func() { runErr <- c.Run(ctx) }()

		waitFor(t, 2*time.Second, "bootstrap complete", func() bool { return c.Snapshot().Ready })

		// Socket.IO-only fields that must survive the REST merge.
		s1.emit(kumo.SocketEvent{
			Kind:         kumo.EventSensorUpdate,
			SensorUpdate: &domain.SensorUpdate{DeviceSerial: "AAA", Temperature: fptr(21.0), Battery: fptr(85.0)},
		})
		s1.emit(kumo.SocketEvent{
			Kind:          kumo.EventAdapterUpdate,
			AdapterUpdate: &domain.AdapterUpdate{DeviceSerial: "AAA", RouterRSSI: fptr(-55.0)},
		})
		waitFor(t, 2*time.Second, "sensor + router fields visible", func() bool {
			u, ok := unitOf(c.Snapshot(), "AAA")
			return ok &&
				u.SensorTemp != nil && *u.SensorTemp == 21.0 &&
				u.SensorBattery != nil && *u.SensorBattery == 85.0 &&
				u.RouterRSSI != nil && *u.RouterRSSI == -55.0
		})

		s1.hangupNow()
		waitFor(t, 3*time.Second, "REST fallback after disconnect", func() bool {
			return rest.callCount() >= 2
		})

		snap := c.Snapshot()
		u, ok := unitOf(snap, "AAA")
		if !ok {
			t.Fatalf("unit AAA missing after fallback: %+v", snap.Units)
		}
		if u.RoomTemp == nil || *u.RoomTemp != 20.5 {
			t.Fatalf("RoomTemp = %v after fallback, want 20.5 (REST merge applied)", u.RoomTemp)
		}
		if u.SensorTemp == nil || *u.SensorTemp != 21.0 {
			t.Fatalf("SensorTemp = %v after fallback, want 21.0 preserved", u.SensorTemp)
		}
		if u.SensorBattery == nil || *u.SensorBattery != 85.0 {
			t.Fatalf("SensorBattery = %v after fallback, want 85.0 preserved", u.SensorBattery)
		}
		if u.RouterRSSI == nil || *u.RouterRSSI != -55.0 {
			t.Fatalf("RouterRSSI = %v after fallback, want -55.0 preserved", u.RouterRSSI)
		}

		expectRunExits(t, cancel, runErr)
	})

	t.Run("stale_events_trigger_fallback_while_connected", func(t *testing.T) {
		sleep := &sleepRecorder{}
		rest := &fakeREST{
			results: []kumo.BootstrapResult{
				{
					UserID: "user-123",
					Units:  []domain.UnitState{mkUnit("AAA", 20.0, true)},
				},
				{
					UserID: "user-123",
					Units:  []domain.UnitState{mkUnit("AAA", 20.5, true)},
				},
			},
		}
		s1 := newFakeSocket() // stays connected but never emits device_update
		var dials int32
		dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
			atomic.AddInt32(&dials, 1)
			return s1, nil
		}

		c, err := New(rest, dial, testConfig(sleep))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runErr := make(chan error, 1)
		go func() { runErr <- c.Run(ctx) }()

		waitFor(t, 2*time.Second, "bootstrap complete", func() bool { return c.Snapshot().Ready })

		// No device_update arrives; after StaleMultiplier * RefreshInterval the
		// collector must fall back to REST even though the session is active.
		waitFor(t, 5*time.Second, "REST fallback on staleness", func() bool {
			return rest.callCount() >= 2
		})

		if got := atomic.LoadInt32(&dials); got != 1 {
			t.Fatalf("dial count = %d, want 1 (session stayed active, no reconnect)", got)
		}
		u, ok := unitOf(c.Snapshot(), "AAA")
		if !ok || u.RoomTemp == nil || *u.RoomTemp != 20.5 {
			t.Fatalf("unit AAA = %+v after staleness fallback, want RoomTemp 20.5", c.Snapshot().Units)
		}

		expectRunExits(t, cancel, runErr)
	})
}

// TestGracefulShutdownAndConcurrentSnapshots verifies concurrent Snapshot()
// reads during active socket updates and immediate clean Run(ctx) exit on
// context cancellation with zero goroutine leaks (run with -race).
func TestGracefulShutdownAndConcurrentSnapshots(t *testing.T) {
	sleep := &sleepRecorder{}
	rest := &fakeREST{
		results: []kumo.BootstrapResult{{
			UserID: "user-123",
			Units:  []domain.UnitState{mkUnit("AAA", 20.0, true)},
		}},
	}
	s1 := newFakeSocket()
	dial := func(ctx context.Context, userID string, serials []string) (SocketSession, error) {
		return s1, nil
	}

	c, err := New(rest, dial, testConfig(sleep))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	base := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- c.Run(ctx) }()

	waitFor(t, 2*time.Second, "bootstrap complete", func() bool { return c.Snapshot().Ready })

	var readerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				snap := c.Snapshot()
				if !snap.Ready {
					continue
				}
				for i := range snap.Units {
					u := snap.Units[i]
					_ = u.EffectiveName()
				}
			}
		}()
	}

	var pumpWG sync.WaitGroup
	pumpWG.Add(1)
	go func() {
		defer pumpWG.Done()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			ev := kumo.SocketEvent{
				Kind:         kumo.EventDeviceUpdate,
				DeviceUpdate: &domain.DeviceUpdate{DeviceSerial: "AAA", RoomTemp: fptr(20.0)},
			}
			select {
			case s1.pump <- ev:
			case <-ctx.Done():
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Let reads, updates, and nudges interleave.
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned error on ctx cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not exit promptly after ctx cancel")
	}

	done := make(chan struct{})
	go func() { readerWG.Wait(); pumpWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("helper goroutines did not exit after ctx cancel")
	}

	// Allow residual scheduler work to settle, then check for leaks.
	time.Sleep(100 * time.Millisecond)
	if got := runtime.NumGoroutine(); got > base {
		t.Fatalf("goroutine leak: %d goroutines after Run exit, baseline %d", got, base)
	}
}
