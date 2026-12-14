package metrics

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

func fp64(v float64) *float64 { return &v }
func pint(v int) *int         { return &v }

// fullUnitSnapshot is the single-unit snapshot matching the spec 3.5 fixture.
func fullUnitSnapshot() domain.Snapshot {
	return domain.Snapshot{
		Ready: true,
		Units: []domain.UnitState{
			{
				DeviceSerial:  "SERIAL001",
				UnitName:      "Living Room",
				RoomTemp:      fp64(21.5),
				SensorTemp:    fp64(21.2),
				Humidity:      fp64(48),
				SPHeat:        fp64(20),
				SPCool:        fp64(24.5),
				Power:         pint(1),
				OperationMode: "heat",
				FanSpeed:      "auto",
				AirDirection:  "swing",
				RSSI:          fp64(-54),
				SensorBattery: fp64(92),
				Connected:     true,
			},
		},
	}
}

// wantFullFixture is the verbatim /metrics output fixture from spec section 3.5.
const wantFullFixture = `# HELP kumo_room_temperature_celsius Current room temperature
# TYPE kumo_room_temperature_celsius gauge
kumo_room_temperature_celsius{unit_name="Living Room"} 21.5
# HELP kumo_sensor_temperature_celsius Remote sensor temperature
# TYPE kumo_sensor_temperature_celsius gauge
kumo_sensor_temperature_celsius{unit_name="Living Room"} 21.2
# HELP kumo_humidity_percent Remote sensor humidity
# TYPE kumo_humidity_percent gauge
kumo_humidity_percent{unit_name="Living Room"} 48
# HELP kumo_setpoint_heat_celsius Heat setpoint
# TYPE kumo_setpoint_heat_celsius gauge
kumo_setpoint_heat_celsius{unit_name="Living Room"} 20
# HELP kumo_setpoint_cool_celsius Cool setpoint
# TYPE kumo_setpoint_cool_celsius gauge
kumo_setpoint_cool_celsius{unit_name="Living Room"} 24.5
# HELP kumo_standby_status Standby status (1 if standby, 0 otherwise)
# TYPE kumo_standby_status gauge
kumo_standby_status{unit_name="Living Room"} 0
# HELP kumo_filter_dirty Filter dirty status (1 if dirty, 0 otherwise)
# TYPE kumo_filter_dirty gauge
kumo_filter_dirty{unit_name="Living Room"} 0
# HELP kumo_defrost_active Defrost status (1 if active, 0 otherwise)
# TYPE kumo_defrost_active gauge
kumo_defrost_active{unit_name="Living Room"} 0
# HELP kumo_sensor_battery_percent Sensor battery percentage
# TYPE kumo_sensor_battery_percent gauge
kumo_sensor_battery_percent{unit_name="Living Room"} 92
# HELP kumo_wifi_rssi WiFi signal strength (dBm)
# TYPE kumo_wifi_rssi gauge
kumo_wifi_rssi{unit_name="Living Room"} -54
# HELP kumo_mode_info Current operating mode
# TYPE kumo_mode_info gauge
kumo_mode_info{mode="heat",unit_name="Living Room"} 1
# HELP kumo_fan_speed_info Current fan speed
# TYPE kumo_fan_speed_info gauge
kumo_fan_speed_info{fan_speed="auto",unit_name="Living Room"} 1
# HELP kumo_vane_direction_info Current vane direction
# TYPE kumo_vane_direction_info gauge
kumo_vane_direction_info{unit_name="Living Room",vane_direction="swing"} 1
# HELP kumo_runstate_info Current run state
# TYPE kumo_runstate_info gauge
kumo_runstate_info{runstate="normal",unit_name="Living Room"} 1
# HELP kumo_unit_connected Unit cloud connection status (1 if connected, 0 otherwise)
# TYPE kumo_unit_connected gauge
kumo_unit_connected{unit_name="Living Room"} 1
# HELP kumo_exporter_up Exporter bootstrap status (1 after initial bootstrap succeeds, 0 otherwise)
# TYPE kumo_exporter_up gauge
kumo_exporter_up 1
`

func TestRenderFullUnitSnapshotExactFormat(t *testing.T) {
	snap := fullUnitSnapshot()
	var buf bytes.Buffer
	if err := Render(&buf, snap); err != nil {
		t.Fatalf("Render returned error: %v", err)
	}
	if got, want := buf.String(), wantFullFixture; got != want {
		t.Errorf("Render output does not match spec fixture verbatim.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

const wantPreBootstrap = `# HELP kumo_exporter_up Exporter bootstrap status (1 after initial bootstrap succeeds, 0 otherwise)
# TYPE kumo_exporter_up gauge
kumo_exporter_up 0
`

const wantOmission = `# HELP kumo_standby_status Standby status (1 if standby, 0 otherwise)
# TYPE kumo_standby_status gauge
kumo_standby_status{unit_name="U1"} 0
# HELP kumo_filter_dirty Filter dirty status (1 if dirty, 0 otherwise)
# TYPE kumo_filter_dirty gauge
kumo_filter_dirty{unit_name="U1"} 0
# HELP kumo_defrost_active Defrost status (1 if active, 0 otherwise)
# TYPE kumo_defrost_active gauge
kumo_defrost_active{unit_name="U1"} 0
# HELP kumo_runstate_info Current run state
# TYPE kumo_runstate_info gauge
kumo_runstate_info{runstate="normal",unit_name="U1"} 1
# HELP kumo_unit_connected Unit cloud connection status (1 if connected, 0 otherwise)
# TYPE kumo_unit_connected gauge
kumo_unit_connected{unit_name="U1"} 0
# HELP kumo_exporter_up Exporter bootstrap status (1 after initial bootstrap succeeds, 0 otherwise)
# TYPE kumo_exporter_up gauge
kumo_exporter_up 1
`

func TestRenderOmissionRulesAndPreBootstrap(t *testing.T) {
	// Ready=false with zero units emits only kumo_exporter_up 0.
	var buf bytes.Buffer
	if err := Render(&buf, domain.Snapshot{Ready: false}); err != nil {
		t.Fatalf("Render returned error: %v", err)
	}
	if got, want := buf.String(), wantPreBootstrap; got != want {
		t.Errorf("pre-bootstrap output mismatch.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}

	// nil optional pointers, empty fanSpeed/airDirection, NaN/Inf floats omitted.
	roomNaN := math.NaN()
	humidityInf := math.Inf(1)
	snap := domain.Snapshot{
		Ready: true,
		Units: []domain.UnitState{
			{
				DeviceSerial: "S1",
				UnitName:     "U1",
				RoomTemp:     &roomNaN,
				Humidity:     &humidityInf,
				// SensorTemp, SPHeat, SPCool, Power, SensorBattery, RSSI,
				// RouterRSSI are all nil; OperationMode, FanSpeed, AirDirection empty.
			},
		},
	}
	var buf2 bytes.Buffer
	if err := Render(&buf2, snap); err != nil {
		t.Fatalf("Render returned error: %v", err)
	}
	got := buf2.String()
	if got != wantOmission {
		t.Errorf("omission-rules output mismatch.\n--- got ---\n%s\n--- want ---\n%s", got, wantOmission)
	}
	for _, omitted := range []string{
		"kumo_room_temperature_celsius",
		"kumo_sensor_temperature_celsius",
		"kumo_humidity_percent",
		"kumo_setpoint_heat_celsius",
		"kumo_setpoint_cool_celsius",
		"kumo_sensor_battery_percent",
		"kumo_wifi_rssi",
		"kumo_mode_info",
		"kumo_fan_speed_info",
		"kumo_vane_direction_info",
	} {
		if strings.Contains(got, omitted) {
			t.Errorf("family %q should be omitted (nil pointer, NaN/Inf, or empty string)", omitted)
		}
	}
}

func TestRenderDeterministicSortingAndLabelEscaping(t *testing.T) {
	// Unsorted input with label values needing 0.0.4 escaping:
	//   back\slash -> back\\slash
	//   quote"name -> quote\"name
	//   new\nline  -> new\nline
	byName := map[string]float64{
		`back\slash`:  22,
		"quote\"name": 21,
		"new\nline":   23,
	}
	units := make([]domain.UnitState, 0, len(byName))
	for name, temp := range byName {
		units = append(units, domain.UnitState{
			DeviceSerial: "S-" + name,
			UnitName:     name,
			RoomTemp:     fp64(temp),
		})
	}
	input := make([]domain.UnitState, len(units))
	copy(input, units)

	snap := domain.Snapshot{Ready: true, Units: units}
	var buf bytes.Buffer
	if err := Render(&buf, snap); err != nil {
		t.Fatalf("Render returned error: %v", err)
	}
	// Render must not mutate the caller's slice.
	if len(units) != len(input) {
		t.Fatalf("Render mutated units slice length: got %d want %d", len(units), len(input))
	}
	for i := range units {
		if units[i] != input[i] {
			t.Fatalf("Render mutated units slice element %d: got %+v want %+v", i, units[i], input[i])
		}
	}

	// Deterministic: rendering a copy in different input order yields identical output.
	var bufCopy bytes.Buffer
	rev := make([]domain.UnitState, len(input))
	for i, u := range input {
		rev[len(input)-1-i] = u
	}
	if err := Render(&bufCopy, domain.Snapshot{Ready: true, Units: rev}); err != nil {
		t.Fatalf("Render on reversed copy returned error: %v", err)
	}
	if bufCopy.String() != buf.String() {
		t.Errorf("output is not deterministic across input orderings.\n--- first ---\n%s\n--- reversed ---\n%s", buf.String(), bufCopy.String())
	}

	got := buf.String()
	// Exact escaped sample lines.
	for _, wantLine := range []string{
		`kumo_room_temperature_celsius{unit_name="back\\slash"} 22`,
		`kumo_room_temperature_celsius{unit_name="new\nline"} 23`,
		`kumo_room_temperature_celsius{unit_name="quote\"name"} 21`,
	} {
		if !strings.Contains(got, wantLine) {
			t.Errorf("missing escaped sample line %q in output:\n%s", wantLine, got)
		}
	}

	// Samples must be sorted by EffectiveName ascending:
	// "back\slash" < "new\nline" < "quote\"name"
	order := []string{
		`kumo_room_temperature_celsius{unit_name="back\\slash"} 22`,
		`kumo_room_temperature_celsius{unit_name="new\nline"} 23`,
		`kumo_room_temperature_celsius{unit_name="quote\"name"} 21`,
	}
	last := -1
	for _, line := range order {
		idx := strings.Index(got, line)
		if idx < 0 {
			continue // already reported above
		}
		if idx < last {
			t.Errorf("samples are not sorted by unit_name ascending (line %q out of order)", line)
		}
		last = idx
	}
}

func TestRenderInfoModesAndRunStates(t *testing.T) {
	t.Run("powerZeroYieldsModeOffAndRunstateOff", func(t *testing.T) {
		snap := domain.Snapshot{
			Ready: true,
			Units: []domain.UnitState{
				{UnitName: "U", Power: pint(0), OperationMode: "cool"},
			},
		}
		var buf bytes.Buffer
		if err := Render(&buf, snap); err != nil {
			t.Fatalf("Render returned error: %v", err)
		}
		got := buf.String()
		for _, want := range []string{
			`kumo_mode_info{mode="off",unit_name="U"} 1`,
			`kumo_runstate_info{runstate="off",unit_name="U"} 1`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing line %q in output:\n%s", want, got)
			}
		}
	})

	for _, tc := range []struct {
		name string
		unit domain.UnitState
		want string
	}{
		{
			name: "defrost",
			unit: domain.UnitState{
				UnitName:      "U",
				Power:         pint(1),
				OperationMode: "heat",
				DisplayConfig: domain.DisplayConfig{Defrost: true},
			},
			want: `kumo_runstate_info{runstate="defrost",unit_name="U"} 1`,
		},
		{
			name: "hotAdjust",
			unit: domain.UnitState{
				UnitName:      "U",
				Power:         pint(1),
				OperationMode: "heat",
				DisplayConfig: domain.DisplayConfig{HotAdjust: true},
			},
			want: `kumo_runstate_info{runstate="hotAdjust",unit_name="U"} 1`,
		},
		{
			name: "standby",
			unit: domain.UnitState{
				UnitName:      "U",
				Power:         pint(1),
				OperationMode: "heat",
				DisplayConfig: domain.DisplayConfig{Standby: true},
			},
			want: `kumo_runstate_info{runstate="standby",unit_name="U"} 1`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Render(&buf, domain.Snapshot{Ready: true, Units: []domain.UnitState{tc.unit}}); err != nil {
				t.Fatalf("Render returned error: %v", err)
			}
			got := buf.String()
			if !strings.Contains(got, tc.want) {
				t.Errorf("missing line %q in output:\n%s", tc.want, got)
			}
			// Single active series: exactly one kumo_runstate_info sample per unit.
			if n := strings.Count(got, "kumo_runstate_info{"); n != 1 {
				t.Errorf("expected exactly 1 active kumo_runstate_info series, got %d:\n%s", n, got)
			}
		})
	}
}

type fakeProvider struct{ snap domain.Snapshot }

func (p fakeProvider) Snapshot() domain.Snapshot { return p.snap }

func TestHTTPHandlerEndpointsAndMethods(t *testing.T) {
	h := NewHandler(fakeProvider{snap: fullUnitSnapshot()})

	t.Run("GET /metrics", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want %d (body: %q)", rec.Code, http.StatusOK, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != ContentType {
			t.Errorf("Content-Type = %q, want %q", ct, ContentType)
		}
		if got, want := rec.Body.String(), wantFullFixture; got != want {
			t.Errorf("body mismatch.\n--- got ---\n%s\n--- want ---\n%s", got, want)
		}
	})

	t.Run("GET /healthz", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /healthz status = %d, want %d", rec.Code, http.StatusOK)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
			t.Errorf("Content-Type = %q, want %q", ct, "text/plain; charset=utf-8")
		}
		if got, want := rec.Body.String(), "ok\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})

	t.Run("HEAD /metrics allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/metrics", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD /metrics status = %d, want %d", rec.Code, http.StatusOK)
		}
	})

	t.Run("POST /metrics 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/metrics", strings.NewReader("x"))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /metrics status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("GET /unknown 404", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/unknown", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /unknown status = %d, want %d", rec.Code, http.StatusNotFound)
		}
	})
}
