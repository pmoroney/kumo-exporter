package kumo

// Contract tests for Forgejo Issue #13 (Red phase), per
// docs/specs/0001-kumo-v3-go-exporter.md section 3.6.
//
// All tests are hermetic (httptest only, injectable clock/sleep) and must
// pass with -race. They are expected to FAIL against the compile-only stubs
// in client.go until the Green phase implements the behavior contract.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

const clientTestUserID = "user-uuid-1234"

// ---------- shared helpers ----------

func newClientForTest(t *testing.T, base *httptest.Server, clock *fakeClock) *Client {
	t.Helper()
	am := newTestAuthManager(t, base, clock, &sleepRecorder{}, 0, time.Second)
	c := NewClient(am)
	if c == nil {
		t.Fatal("NewClient returned nil")
	}
	if c.Auth() != am {
		t.Fatal("Client.Auth() must return the AuthManager passed to NewClient")
	}
	return c
}

type recordedReq struct {
	path string
	auth string
}

type requestLog struct {
	mu   sync.Mutex
	reqs []recordedReq
}

func (l *requestLog) add(path, auth string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, recordedReq{path: path, auth: auth})
}

func (l *requestLog) all() []recordedReq {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]recordedReq, len(l.reqs))
	copy(out, l.reqs)
	return out
}

func sawPath(l *requestLog, p string) bool {
	for _, rq := range l.all() {
		if rq.path == p {
			return true
		}
	}
	return false
}

func isSitesPath(p string) bool {
	return p == "/v3/sites/" || p == "/v3/sites"
}

func findUnit(t *testing.T, units []domain.UnitState, serial string) domain.UnitState {
	t.Helper()
	for _, u := range units {
		if u.DeviceSerial == serial {
			return u
		}
	}
	t.Fatalf("no unit with DeviceSerial %q (have %d units)", serial, len(units))
	return domain.UnitState{}
}

// ---------- Test 1: full site/zone/device merge ----------

func TestFetchAllFullSiteZoneDeviceMerge(t *testing.T) {
	loginTok := makeJWT(clientTestUserID, 1893456000)
	rec := &requestLog{}

	h := func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.EscapedPath(), r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/login":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id":    clientTestUserID,
				"token": map[string]string{"access": loginTok, "refresh": "refresh-1"},
			})
		case r.URL.EscapedPath() == "/v3/sites/" || r.URL.EscapedPath() == "/v3/sites":
			checkV3Headers(t, r.Header)
			if got := r.Header.Get("Authorization"); got != "Bearer "+loginTok {
				t.Errorf("sites Authorization = %q, want Bearer <login token>", got)
			}
			writeJSON(t, w, http.StatusOK, []map[string]string{
				{"id": "site-1", "name": "Home"},
			})
		case r.URL.EscapedPath() == "/v3/sites/site-1/zones":
			checkV3Headers(t, r.Header)
			writeJSON(t, w, http.StatusOK, []map[string]any{
				{
					"id":   "zone-1",
					"name": "Living Room",
					"adapter": map[string]any{
						"deviceSerial":  "SERIAL001",
						"roomTemp":      21.5,
						"humidity":      46,
						"spHeat":        20.0,
						"spCool":        24.0,
						"power":         1,
						"operationMode": "heat",
						"connected":     true,
						"hasSensor":     true,
						"updatedAt":     "2026-01-02T15:04:05Z",
					},
				},
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL001":
			checkV3Headers(t, r.Header)
			writeJSON(t, w, http.StatusOK, map[string]any{
				"deviceSerial":  "SERIAL001",
				"rssi":          -54,
				"power":         1,
				"operationMode": "heat",
				"humidity":      46,
				"fanSpeed":      "auto",
				"airDirection":  "swing",
				"roomTemp":      21.5,
				"spCool":        24.0,
				"spHeat":        20.0,
				"connected":     true,
				"displayConfig": map[string]bool{
					"filter":    false,
					"defrost":   false,
					"hotAdjust": false,
					"standby":   false,
				},
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}
	base := httptest.NewServer(http.HandlerFunc(h))
	defer base.Close()

	c := newClientForTest(t, base, newFakeClock(testNow))
	res, err := c.FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll: %v", err)
	}

	if res.UserID != clientTestUserID {
		t.Errorf("UserID = %q, want %q", res.UserID, clientTestUserID)
	}
	if len(res.Units) != 1 {
		t.Fatalf("len(Units) = %d, want 1", len(res.Units))
	}
	u := res.Units[0]

	if u.DeviceSerial != "SERIAL001" {
		t.Errorf("DeviceSerial = %q, want SERIAL001", u.DeviceSerial)
	}
	if u.ZoneID != "zone-1" {
		t.Errorf("ZoneID = %q, want zone-1", u.ZoneID)
	}
	if u.UnitName != "Living Room" {
		t.Errorf("UnitName = %q, want Living Room", u.UnitName)
	}
	checkPtr(t, "RoomTemp", u.RoomTemp, 21.5)
	checkPtr(t, "Humidity", u.Humidity, 46)
	checkPtr(t, "SPHeat", u.SPHeat, 20.0)
	checkPtr(t, "SPCool", u.SPCool, 24.0)
	checkIntPtr(t, "Power", u.Power, 1)
	if u.OperationMode != "heat" {
		t.Errorf("OperationMode = %q, want heat", u.OperationMode)
	}
	if u.FanSpeed != "auto" {
		t.Errorf("FanSpeed = %q, want auto", u.FanSpeed)
	}
	if u.AirDirection != "swing" {
		t.Errorf("AirDirection = %q, want swing", u.AirDirection)
	}
	checkPtr(t, "RSSI", u.RSSI, -54)
	if !u.Connected {
		t.Error("Connected = false, want true")
	}
	if !u.HasSensor {
		t.Error("HasSensor = false, want true")
	}
	if want := (domain.DisplayConfig{Filter: false, Defrost: false, HotAdjust: false, Standby: false}); u.DisplayConfig != want {
		t.Errorf("DisplayConfig = %+v, want %+v", u.DisplayConfig, want)
	}
	if want := time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC); !u.UpdatedAt.Equal(want) {
		t.Errorf("UpdatedAt = %v, want %v", u.UpdatedAt, want)
	}

	// Endpoint contract and ordering.
	reqs := rec.all()
	if len(reqs) != 4 {
		t.Fatalf("request count = %d, want 4: %+v", len(reqs), reqs)
	}
	if reqs[0].path != "/v3/login" {
		t.Errorf("first request = %q, want /v3/login", reqs[0].path)
	}
	if !isSitesPath(reqs[1].path) {
		t.Errorf("second request = %q, want /v3/sites/", reqs[1].path)
	}
	if reqs[2].path != "/v3/sites/site-1/zones" {
		t.Errorf("third request = %q, want /v3/sites/site-1/zones", reqs[2].path)
	}
	if reqs[3].path != "/v3/devices/SERIAL001" {
		t.Errorf("fourth request = %q, want /v3/devices/SERIAL001", reqs[3].path)
	}
}

// ---------- Test 2: nil-adapter / empty-serial skip + unknown fields ----------

func TestFetchAllSkipsNilAdapterAndIgnoresUnknownFields(t *testing.T) {
	loginTok := makeJWT(clientTestUserID, 1893456000)
	rec := &requestLog{}

	h := func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.EscapedPath(), r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/login":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id":    clientTestUserID,
				"token": map[string]string{"access": loginTok, "refresh": "refresh-1"},
			})
		case r.URL.EscapedPath() == "/v3/sites/" || r.URL.EscapedPath() == "/v3/sites":
			writeJSON(t, w, http.StatusOK, []map[string]string{
				{"id": "site-1", "name": "Home"},
				{"id": "site-2", "name": "Office"},
			})
		case r.URL.EscapedPath() == "/v3/sites/site-1/zones":
			writeJSON(t, w, http.StatusOK, []map[string]string{
				{"id": "zone-1", "name": "No Adapter"},
			})
		case r.URL.EscapedPath() == "/v3/sites/site-2/zones":
			writeJSON(t, w, http.StatusOK, []map[string]any{
				{
					"id":      "zone-2",
					"name":    "Empty Serial",
					"adapter": map[string]any{"deviceSerial": "", "roomTemp": 30.0},
				},
				{
					"id":   "zone-3",
					"name": "Good",
					"adapter": map[string]any{
						"deviceSerial":  "SERIAL002",
						"roomTemp":      22.5,
						"humidity":      40,
						"power":         1,
						"operationMode": "cool",
						"connected":     true,
						"hasSensor":     false,
					},
				},
				{
					"id":   "zone-4",
					"name": "Unknown",
					"adapter": map[string]any{
						// Unknown fields must be tolerated, not rejected.
						"deviceSerial":  "SERIAL003",
						"cryptoSerial":  "cs-1",
						"password":      "pw",
						"firmware":      "9.9",
						"roomTemp":      19.5,
						"humidity":      33,
						"power":         0,
						"operationMode": "off",
						"connected":     false,
						"hasSensor":     true,
					},
				},
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL002":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"deviceSerial": "SERIAL002",
				"fanSpeed":     "high",
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL003":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"deviceSerial": "SERIAL003",
				"firmware":     "9.9",
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}
	base := httptest.NewServer(http.HandlerFunc(h))
	defer base.Close()

	c := newClientForTest(t, base, newFakeClock(testNow))
	res, err := c.FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll: %v", err)
	}

	if len(res.Units) != 2 {
		t.Fatalf("len(Units) = %d, want 2 (zones without a usable adapter must be skipped)", len(res.Units))
	}
	// Sorted via domain.SortUnits: "Good" < "Unknown".
	if res.Units[0].UnitName != "Good" || res.Units[1].UnitName != "Unknown" {
		t.Errorf("units not sorted as expected: %q, %q", res.Units[0].UnitName, res.Units[1].UnitName)
	}

	for _, u := range res.Units {
		if u.ZoneID == "zone-1" || u.ZoneID == "zone-2" {
			t.Errorf("skipped zone %q produced a unit: %+v", u.ZoneID, u)
		}
	}

	good := findUnit(t, res.Units, "SERIAL002")
	if good.ZoneID != "zone-3" {
		t.Errorf("good unit ZoneID = %q, want zone-3", good.ZoneID)
	}
	checkPtr(t, "good.RoomTemp", good.RoomTemp, 22.5)
	checkPtr(t, "good.Humidity", good.Humidity, 40)
	checkIntPtr(t, "good.Power", good.Power, 1)
	if good.OperationMode != "cool" {
		t.Errorf("good unit OperationMode = %q, want cool", good.OperationMode)
	}
	if good.FanSpeed != "high" {
		t.Errorf("good unit FanSpeed = %q, want high (merged from device)", good.FanSpeed)
	}
	if !good.Connected {
		t.Error("good unit Connected = false, want true")
	}
	if good.HasSensor {
		t.Error("good unit HasSensor = true, want false (zone-level value)")
	}

	unknown := findUnit(t, res.Units, "SERIAL003")
	if unknown.ZoneID != "zone-4" {
		t.Errorf("unknown unit ZoneID = %q, want zone-4", unknown.ZoneID)
	}
	checkPtr(t, "unknown.RoomTemp", unknown.RoomTemp, 19.5)
	checkPtr(t, "unknown.Humidity", unknown.Humidity, 33)
	checkIntPtr(t, "unknown.Power", unknown.Power, 0)
	if unknown.OperationMode != "off" {
		t.Errorf("unknown unit OperationMode = %q, want off", unknown.OperationMode)
	}
	if !unknown.HasSensor {
		t.Error("unknown unit HasSensor = false, want true (zone-level value)")
	}

	if res.DeviceErrors != nil {
		for s := range res.DeviceErrors {
			t.Errorf("unexpected DeviceErrors entry for %q", s)
		}
	}
}

// ---------- Test 3: per-device failure resilience ----------

func TestFetchAllPartialDeviceFailureResilience(t *testing.T) {
	loginTok := makeJWT(clientTestUserID, 1893456000)
	rec := &requestLog{}

	h := func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.URL.EscapedPath(), r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/login":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id":    clientTestUserID,
				"token": map[string]string{"access": loginTok, "refresh": "refresh-1"},
			})
		case r.URL.EscapedPath() == "/v3/sites/" || r.URL.EscapedPath() == "/v3/sites":
			writeJSON(t, w, http.StatusOK, []map[string]string{
				{"id": "site-1", "name": "Home"},
			})
		case r.URL.EscapedPath() == "/v3/sites/site-1/zones":
			writeJSON(t, w, http.StatusOK, []map[string]any{
				{
					"id":   "zone-1",
					"name": "A",
					"adapter": map[string]any{
						"deviceSerial": "SERIAL001",
						"roomTemp":     21.5,
						"humidity":     40,
						"connected":    true,
						"hasSensor":    false,
					},
				},
				{
					"id":   "zone-2",
					"name": "B",
					"adapter": map[string]any{
						"deviceSerial":  "SERIAL002",
						"roomTemp":      25.0,
						"humidity":      50,
						"power":         1,
						"operationMode": "heat",
						"connected":     true,
						"hasSensor":     true,
					},
				},
				{
					"id":   "zone-3",
					"name": "C",
					"adapter": map[string]any{
						"deviceSerial":  "SERIAL003",
						"roomTemp":      18.0,
						"humidity":      35,
						"power":         0,
						"operationMode": "off",
						"connected":     false,
						"hasSensor":     false,
					},
				},
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL001":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"deviceSerial": "SERIAL001",
				"rssi":         -50,
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL002":
			writeJSON(t, w, http.StatusInternalServerError, map[string]string{
				"message": "boom",
			})
		case r.URL.EscapedPath() == "/v3/devices/SERIAL003":
			writeJSON(t, w, http.StatusOK, map[string]any{
				"deviceSerial": "SERIAL003",
				"rssi":         -60,
				"fanSpeed":     "low",
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	}
	base := httptest.NewServer(http.HandlerFunc(h))
	defer base.Close()

	c := newClientForTest(t, base, newFakeClock(testNow))
	res, err := c.FetchAll(context.Background())
	if err != nil {
		t.Fatalf("FetchAll must not fail when a single device errors, got: %v", err)
	}

	if len(res.Units) != 3 {
		t.Fatalf("len(Units) = %d, want 3 (failed device keeps its zone-level state)", len(res.Units))
	}

	failed := findUnit(t, res.Units, "SERIAL002")
	if failed.ZoneID != "zone-2" {
		t.Errorf("failed unit ZoneID = %q, want zone-2", failed.ZoneID)
	}
	if failed.UnitName != "B" {
		t.Errorf("failed unit UnitName = %q, want B", failed.UnitName)
	}
	checkPtr(t, "failed.RoomTemp", failed.RoomTemp, 25.0)
	checkPtr(t, "failed.Humidity", failed.Humidity, 50)
	checkIntPtr(t, "failed.Power", failed.Power, 1)
	if failed.OperationMode != "heat" {
		t.Errorf("failed unit OperationMode = %q, want heat (zone-level preserved)", failed.OperationMode)
	}
	if !failed.Connected {
		t.Error("failed unit Connected = false, want true (zone-level preserved)")
	}
	if !failed.HasSensor {
		t.Error("failed unit HasSensor = false, want true (zone-level preserved)")
	}

	// Siblings still fetched and merged.
	sib1 := findUnit(t, res.Units, "SERIAL001")
	checkPtr(t, "sibling1.RSSI", sib1.RSSI, -50)
	sib3 := findUnit(t, res.Units, "SERIAL003")
	checkPtr(t, "sibling3.RSSI", sib3.RSSI, -60)
	if sib3.FanSpeed != "low" {
		t.Errorf("sibling3.FanSpeed = %q, want low", sib3.FanSpeed)
	}

	if res.DeviceErrors == nil {
		t.Fatal("DeviceErrors map must be non-nil when a device fetch failed")
	}
	if derr, ok := res.DeviceErrors["SERIAL002"]; !ok || derr == nil {
		t.Errorf("DeviceErrors[SERIAL002] missing or nil: %v", res.DeviceErrors)
	}
	if _, ok := res.DeviceErrors["SERIAL001"]; ok {
		t.Error("DeviceErrors must not contain SERIAL001 (fetch succeeded)")
	}
	if _, ok := res.DeviceErrors["SERIAL003"]; ok {
		t.Error("DeviceErrors must not contain SERIAL003 (fetch succeeded)")
	}
}

// ---------- Test 4: 401 refresh + path escaping ----------

func TestClientPropagates401RefreshAndPathEscaping(t *testing.T) {
	ctx := context.Background()

	t.Run("401 triggers exactly one refresh then succeeds", func(t *testing.T) {
		tok1 := makeJWT(clientTestUserID, 1893456000)
		tok2 := makeJWT(clientTestUserID, 1893456000+3600)
		rec := &requestLog{}
		var refreshHits int
		var lastRefreshAuth string
		var sitesAuth []string

		h := func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.URL.EscapedPath(), r.Header.Get("Authorization"))
			switch {
			case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    clientTestUserID,
					"token": map[string]string{"access": tok1, "refresh": "refresh-1"},
				})
			case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/refresh":
				refreshHits++
				lastRefreshAuth = r.Header.Get("Authorization")
				writeJSON(t, w, http.StatusOK, map[string]string{
					"access":  tok2,
					"refresh": "refresh-2",
				})
			case r.URL.EscapedPath() == "/v3/sites/" || r.URL.EscapedPath() == "/v3/sites":
				sitesAuth = append(sitesAuth, r.Header.Get("Authorization"))
				if r.Header.Get("Authorization") == "Bearer "+tok2 {
					writeJSON(t, w, http.StatusOK, []map[string]string{
						{"id": "site-1", "name": "Home"},
					})
					return
				}
				writeJSON(t, w, http.StatusUnauthorized, map[string]string{
					"message": "invalid token",
				})
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.EscapedPath())
				http.NotFound(w, r)
			}
		}
		base := httptest.NewServer(http.HandlerFunc(h))
		defer base.Close()

		c := newClientForTest(t, base, newFakeClock(testNow))
		sites, err := c.ListSites(ctx)
		if err != nil {
			t.Fatalf("ListSites after 401: %v", err)
		}
		if len(sites) != 1 || sites[0].ID != "site-1" {
			t.Fatalf("sites = %+v, want one site site-1", sites)
		}

		if refreshHits != 1 {
			t.Errorf("refresh calls = %d, want exactly 1 (single retry)", refreshHits)
		}
		if lastRefreshAuth != "Bearer refresh-1" {
			t.Errorf("refresh Authorization = %q, want Bearer refresh-1", lastRefreshAuth)
		}
		if len(sitesAuth) != 2 {
			t.Fatalf("sites requests = %d, want 2 (original 401 + retry): %+v", len(sitesAuth), sitesAuth)
		}
		if sitesAuth[0] != "Bearer "+tok1 {
			t.Errorf("first sites Authorization = %q, want Bearer <login token>", sitesAuth[0])
		}
		if sitesAuth[1] != "Bearer "+tok2 {
			t.Errorf("retry sites Authorization = %q, want Bearer <refreshed token>", sitesAuth[1])
		}
	})

	t.Run("siteID and deviceSerial are path-escaped", func(t *testing.T) {
		id := "a b/c"
		wantZones := "/v3/sites/" + url.PathEscape(id) + "/zones"
		wantDevice := "/v3/devices/" + url.PathEscape(id)
		rec := &requestLog{}
		loginTok := makeJWT(clientTestUserID, 1893456000)

		h := func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.URL.EscapedPath(), r.Header.Get("Authorization"))
			switch {
			case r.Method == http.MethodPost && r.URL.EscapedPath() == "/v3/login":
				writeJSON(t, w, http.StatusOK, map[string]any{
					"id":    clientTestUserID,
					"token": map[string]string{"access": loginTok, "refresh": "refresh-1"},
				})
			case r.URL.EscapedPath() == wantZones:
				writeJSON(t, w, http.StatusOK, []map[string]any{
					{
						"id":      "zone-9",
						"name":    "Esc",
						"adapter": map[string]any{"deviceSerial": "ESC"},
					},
				})
			case r.URL.EscapedPath() == wantDevice:
				writeJSON(t, w, http.StatusOK, map[string]any{
					"deviceSerial": id,
					"roomTemp":     21.5,
				})
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.EscapedPath())
				http.NotFound(w, r)
			}
		}
		base := httptest.NewServer(http.HandlerFunc(h))
		defer base.Close()

		c := newClientForTest(t, base, newFakeClock(testNow))

		zones, err := c.ListZones(ctx, id)
		if err != nil {
			t.Fatalf("ListZones(%q): %v", id, err)
		}
		if len(zones) != 1 || zones[0].ID != "zone-9" {
			t.Fatalf("zones = %+v, want one zone zone-9", zones)
		}

		dev, err := c.GetDevice(ctx, id)
		if err != nil {
			t.Fatalf("GetDevice(%q): %v", id, err)
		}
		if dev.DeviceSerial != id {
			t.Errorf("DeviceSerial = %q, want %q", dev.DeviceSerial, id)
		}
		checkPtr(t, "dev.RoomTemp", dev.RoomTemp, 21.5)

		if !sawPath(rec, wantZones) {
			t.Errorf("no request reached %q: %+v", wantZones, rec.all())
		}
		if !sawPath(rec, wantDevice) {
			t.Errorf("no request reached %q: %+v", wantDevice, rec.all())
		}
		// An unescaped raw path must never reach the server.
		for _, rq := range rec.all() {
			if rq.path == "/v3/sites/"+id+"/zones" || rq.path == "/v3/devices/"+id {
				t.Errorf("unescaped path %q reached the server", rq.path)
			}
		}
	})
}
