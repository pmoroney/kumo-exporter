# Review Guidelines for `pmoroney/kumo-exporter`

All changes must satisfy these repository invariants:

1. **Go Standard Library Only (`go 1.25.0`):**
   - `go.mod` must remain zero-dependency (pure Go standard library) so offline builds and tests succeed inside network-isolated `bwrap` sandboxes.
   - No new `.py` files may be introduced; legacy `exporter.py` and `requirements.txt` must be removed once the Go implementation is wired cleanly.

2. **Secret Hygiene:**
   - Never log, format into HTTP responses, or include in returned error strings any raw `KUMO_PASSWORD`, JWT `access`/`refresh` tokens, `cryptoSerial`, or device local passwords.

3. **Prometheus & Grafana Backward Compatibility:**
   - `GET /metrics` on `:EXPORTER_PORT` (default `9555`) must emit valid Prometheus text exposition format `0.0.4` (`text/plain; version=0.0.4; charset=utf-8`).
   - All existing metric names and label schemas expected by Telegraf/Grafana must be preserved:
     - `kumo_room_temperature_celsius{unit_name}`
     - `kumo_sensor_temperature_celsius{unit_name}`
     - `kumo_humidity_percent{unit_name}`
     - `kumo_setpoint_heat_celsius{unit_name}`
     - `kumo_setpoint_cool_celsius{unit_name}`
     - `kumo_standby_status{unit_name}`
     - `kumo_filter_dirty{unit_name}`
     - `kumo_defrost_active{unit_name}`
     - `kumo_sensor_battery_percent{unit_name}`
     - `kumo_wifi_rssi{unit_name}`
     - Single-active-series `_info` gauges: `kumo_mode_info{mode,unit_name}`, `kumo_fan_speed_info{fan_speed,unit_name}`, `kumo_vane_direction_info{unit_name,vane_direction}`, `kumo_runstate_info{runstate,unit_name}`.

4. **Hermetic & Race-Clean Tests:**
   - All unit/contract tests must be hermetic using `net/http/httptest` servers (never real network calls), contain zero `t.Skip`, and pass `go test -race -count=1 ./...`.

5. **Container Runtime:**
   - Multi-stage `Dockerfile` using `CGO_ENABLED=0` static compilation must include root CA certificates (`ca-certificates`) in the final runtime image so HTTPS calls to `app-prod.kumocloud.com` and `socket-prod.kumocloud.com` verify properly.
