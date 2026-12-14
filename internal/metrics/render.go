package metrics

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

const ContentType = "text/plain; version=0.0.4; charset=utf-8"

type SnapshotProvider interface {
	Snapshot() domain.Snapshot
}

type metricDef struct {
	name string
	help string
	fn   func(u domain.UnitState) (string, float64, bool)
}

var metrics = []metricDef{
	{"kumo_room_temperature_celsius", "Current room temperature", func(u domain.UnitState) (string, float64, bool) {
		if u.RoomTemp == nil || math.IsNaN(*u.RoomTemp) || math.IsInf(*u.RoomTemp, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.RoomTemp, true
	}},
	{"kumo_sensor_temperature_celsius", "Remote sensor temperature", func(u domain.UnitState) (string, float64, bool) {
		if u.SensorTemp == nil || math.IsNaN(*u.SensorTemp) || math.IsInf(*u.SensorTemp, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.SensorTemp, true
	}},
	{"kumo_humidity_percent", "Remote sensor humidity", func(u domain.UnitState) (string, float64, bool) {
		if u.Humidity == nil || math.IsNaN(*u.Humidity) || math.IsInf(*u.Humidity, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.Humidity, true
	}},
	{"kumo_setpoint_heat_celsius", "Heat setpoint", func(u domain.UnitState) (string, float64, bool) {
		if u.SPHeat == nil || math.IsNaN(*u.SPHeat) || math.IsInf(*u.SPHeat, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.SPHeat, true
	}},
	{"kumo_setpoint_cool_celsius", "Cool setpoint", func(u domain.UnitState) (string, float64, bool) {
		if u.SPCool == nil || math.IsNaN(*u.SPCool) || math.IsInf(*u.SPCool, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.SPCool, true
	}},
	{"kumo_standby_status", "Standby status (1 if standby, 0 otherwise)", func(u domain.UnitState) (string, float64, bool) {
		val := 0.0
		if u.DisplayConfig.Standby {
			val = 1.0
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), val, true
	}},
	{"kumo_filter_dirty", "Filter dirty status (1 if dirty, 0 otherwise)", func(u domain.UnitState) (string, float64, bool) {
		val := 0.0
		if u.DisplayConfig.Filter {
			val = 1.0
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), val, true
	}},
	{"kumo_defrost_active", "Defrost status (1 if active, 0 otherwise)", func(u domain.UnitState) (string, float64, bool) {
		val := 0.0
		if u.DisplayConfig.Defrost {
			val = 1.0
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), val, true
	}},
	{"kumo_sensor_battery_percent", "Sensor battery percentage", func(u domain.UnitState) (string, float64, bool) {
		if u.SensorBattery == nil || math.IsNaN(*u.SensorBattery) || math.IsInf(*u.SensorBattery, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *u.SensorBattery, true
	}},
	{"kumo_wifi_rssi", "WiFi signal strength (dBm)", func(u domain.UnitState) (string, float64, bool) {
		rssi := u.EffectiveRSSI()
		if rssi == nil || math.IsNaN(*rssi) || math.IsInf(*rssi, 0) {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), *rssi, true
	}},
	{"kumo_mode_info", "Current operating mode", func(u domain.UnitState) (string, float64, bool) {
		mode := u.Mode()
		if mode == "" {
			return "", 0, false
		}
		return fmt.Sprintf(`{mode="%s",unit_name="%s"}`, escape(mode), escape(u.EffectiveName())), 1.0, true
	}},
	{"kumo_fan_speed_info", "Current fan speed", func(u domain.UnitState) (string, float64, bool) {
		fan := u.FanSpeed
		if fan == "" {
			return "", 0, false
		}
		return fmt.Sprintf(`{fan_speed="%s",unit_name="%s"}`, escape(fan), escape(u.EffectiveName())), 1.0, true
	}},
	{"kumo_vane_direction_info", "Current vane direction", func(u domain.UnitState) (string, float64, bool) {
		dir := u.AirDirection
		if dir == "" {
			return "", 0, false
		}
		return fmt.Sprintf(`{unit_name="%s",vane_direction="%s"}`, escape(u.EffectiveName()), escape(dir)), 1.0, true
	}},
	{"kumo_runstate_info", "Current run state", func(u domain.UnitState) (string, float64, bool) {
		rs := u.RunState()
		return fmt.Sprintf(`{runstate="%s",unit_name="%s"}`, escape(rs), escape(u.EffectiveName())), 1.0, true
	}},
	{"kumo_unit_connected", "Unit cloud connection status (1 if connected, 0 otherwise)", func(u domain.UnitState) (string, float64, bool) {
		val := 0.0
		if u.Connected {
			val = 1.0
		}
		return fmt.Sprintf(`{unit_name="%s"}`, escape(u.EffectiveName())), val, true
	}},
}

func escape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func Render(w io.Writer, snap domain.Snapshot) error {
	units := make([]domain.UnitState, len(snap.Units))
	copy(units, snap.Units)
	domain.SortUnits(units)

	for _, m := range metrics {
		var samples []string
		for _, u := range units {
			if labels, val, ok := m.fn(u); ok {
				samples = append(samples, fmt.Sprintf("%s%s %s", m.name, labels, strconv.FormatFloat(val, 'g', -1, 64)))
			}
		}
		if len(samples) > 0 {
			if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", m.name, m.help, m.name); err != nil {
				return err
			}
			for _, s := range samples {
				if _, err := fmt.Fprintln(w, s); err != nil {
					return err
				}
			}
		}
	}

	upVal := 0.0
	if snap.Ready {
		upVal = 1.0
	}
	if _, err := fmt.Fprintf(w, "# HELP kumo_exporter_up Exporter bootstrap status (1 after initial bootstrap succeeds, 0 otherwise)\n# TYPE kumo_exporter_up gauge\nkumo_exporter_up %s\n", strconv.FormatFloat(upVal, 'g', -1, 64)); err != nil {
		return err
	}

	return nil
}

func NewHandler(provider SnapshotProvider) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				w.Write([]byte("ok\n"))
			}
			return
		}

		if r.URL.Path == "/metrics" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}

			var body []byte
			if r.Method == http.MethodGet {
				snap := provider.Snapshot()
				var buf strings.Builder
				if err := Render(&buf, snap); err != nil {
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				body = []byte(buf.String())
			}

			w.Header().Set("Content-Type", ContentType)
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				w.Write(body)
			}
			return
		}

		http.NotFound(w, r)
	})
}
