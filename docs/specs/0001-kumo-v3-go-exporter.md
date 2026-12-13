# Spec 0001: Rewrite `kumo-exporter` in Pure Go (Mitsubishi Comfort V3 Cloud REST + Socket.IO)

- **Epic Issue:** `#1`
- **Module:** `forgejo.moroney.house/pmoroney/kumo-exporter`
- **Go Toolchain:** `go 1.25.0` (standard library only — zero external dependencies in `go.mod`)
- **Status:** Proposed (Contract-Grade Architecture Spec)

---

## 1. Context & Goals

`pykumo` (`0.4.0`–`0.5.6`) depends on local LAN HTTP polling requiring `password` and `cryptoSerial`, which Mitsubishi permanently removed from Comfort V3 REST and Socket.IO responses (`dlarrick/pykumo#78`), while legacy V2 (`geo-c.kumocloud.com`) returns `null`. Consequently, `exporter.py` emits zero `kumo_*` metrics.

Mitsubishi's Comfort V3 Cloud REST API (`https://app-prod.kumocloud.com`) and Engine.IO v4 / Socket.IO v4 stream (`https://socket-prod.kumocloud.com`) directly serve complete live indoor-unit telemetry (`roomTemp`, `humidity`, `spHeat`, `spCool`, `power`, `operationMode`, `fanSpeed`, `airDirection`, `rssi`, `connected`, `displayConfig.{filter, defrost, hotAdjust, standby}` and wireless `sensor_update` temperature/humidity/battery).

### Hard Constraints
1. **Pure Go 1.25.0 Standard Library Only:** `go.mod` must contain zero `require` directives so `CGO_ENABLED=0 go build ./...`, `go vet ./...`, and `go test -race -count=1 ./...` pass offline inside network-isolated `bwrap` sandboxes.
2. **Drop-In Swarm / Telegraf / Grafana Compatibility:** Preserve all existing environment variables (`KUMO_USERNAME`, `KUMO_PASSWORD`, `EXPORTER_PORT`, `KUMO_REFRESH_INTERVAL`, plus new optional `KUMO_BASE_URL`, `KUMO_SOCKET_URL`) and all Prometheus metric names, label sets, and single-active-series `_info` semantics.
3. **Secret Hygiene:** Never log, render into HTTP responses, or embed in returned errors any raw `KUMO_PASSWORD`, JWT `access`/`refresh` tokens, `Authorization` headers, `cryptoSerial`, or device local passwords.
4. **Hermetic, Race-Clean Tests:** All tests use `net/http/httptest` servers and/or in-process fakes — zero real network calls, zero `t.Skip`, passing `go test -race -count=1 ./...`.
5. **Legacy Python Removal & Static Container:** Final cutover slice replaces `Dockerfile` with a multi-stage `CGO_ENABLED=0` static build (`golang:1.25-alpine` -> `alpine:3.21` with `ca-certificates`, non-root user, `EXPOSE 9555`) and deletes `exporter.py` and `requirements.txt`. Do **not** modify `.forge-team.yaml` or `REVIEW.md`.

---

## 2. System Architecture & Package Layout

```mermaid
flowchart LR
    ENV["Env Config\n(internal/config)"] --> MAIN["Binary Entrypoint\n(cmd/kumo-exporter)"]
    MAIN --> AUTH["V3 Auth & JWT\n(internal/kumo/auth.go)"]
    AUTH --> REST["V3 REST Client\n(internal/kumo/client.go)"]
    AUTH --> SOCK["EIO/SIO v4 Client\n(internal/kumo/socket.go)"]
    PROTO["EIO/SIO Codec\n(internal/kumo/socket_protocol.go)"] --> SOCK
    REST --> COLL["Coordinator\n(internal/collector)"]
    SOCK --> COLL
    DOMAIN["UnitState & Merge Rules\n(internal/domain)"] --> REST
    DOMAIN --> PROTO
    DOMAIN --> COLL
    DOMAIN --> METRICS["Prometheus 0.0.4 & HTTP\n(internal/metrics)"]
    COLL --> METRICS
    MAIN --> METRICS
```

### Repository Layout
```text
go.mod
internal/
  config/
    config.go
    config_test.go
  domain/
    unit.go
    unit_contract_test.go
  kumo/
    auth.go
    auth_contract_test.go
    socket_protocol.go
    socket_protocol_contract_test.go
    client.go
    client_contract_test.go
    socket.go
    socket_contract_test.go
  metrics/
    render.go
    render_contract_test.go
  collector/
    collector.go
    collector_contract_test.go
cmd/
  kumo-exporter/
    main.go
    main_test.go
Dockerfile
```

---

## 3. Package Contracts

### 3.1 `go.mod` & `internal/config` (Task 1)

`go.mod`:
```gomod
module forgejo.moroney.house/pmoroney/kumo-exporter

go 1.25.0
```

Exported API in `internal/config/config.go`:
```go
package config

import (
	"log/slog"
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

func LoadFromEnv() (Config, error)
func Load(lookupEnv func(string) (string, bool)) (Config, error)
func (c Config) ListenAddr() string
func (c Config) String() string
func (c Config) LogValue() slog.Value
```

Validation & Hygiene Contract:
- `KUMO_USERNAME`: required; trimmed via `strings.TrimSpace`; error if missing or empty.
- `KUMO_PASSWORD`: required; **not** trimmed; error if missing or `""`. Raw password must never appear in any error string.
- `EXPORTER_PORT`: optional integer; defaults to `9555`; must be in `[1, 65535]`.
- `KUMO_REFRESH_INTERVAL`: optional integer seconds; defaults to `60s`; error if non-integer or `< 15`.
- `KUMO_BASE_URL`: optional URL; defaults to `https://app-prod.kumocloud.com`; must have `http` or `https` scheme and non-empty host; trailing `/` stripped.
- `KUMO_SOCKET_URL`: optional URL; defaults to `https://socket-prod.kumocloud.com`; must have `http` or `https` scheme and non-empty host; trailing `/` stripped.
- `Config.String()` and `Config.LogValue()` MUST replace `Password` with `"[REDACTED]"`.
- `Config.ListenAddr()` returns `fmt.Sprintf(":%d", c.Port)`.

---

### 3.2 `internal/domain` (Task 2)

Exported API in `internal/domain/unit.go`:
```go
package domain

import "time"

type DisplayConfig struct {
	Filter    bool `json:"filter"`
	Defrost   bool `json:"defrost"`
	HotAdjust bool `json:"hotAdjust"`
	Standby   bool `json:"standby"`
}

type DisplayConfigPatch struct {
	Filter    *bool `json:"filter,omitempty"`
	Defrost   *bool `json:"defrost,omitempty"`
	HotAdjust *bool `json:"hotAdjust,omitempty"`
	Standby   *bool `json:"standby,omitempty"`
}

type UnitState struct {
	DeviceSerial  string
	ZoneID        string
	UnitName      string
	RoomTemp      *float64
	SensorTemp    *float64
	Humidity      *float64
	SPHeat        *float64
	SPCool        *float64
	Power         *int
	OperationMode string
	FanSpeed      string
	AirDirection  string
	RSSI          *float64
	RouterRSSI    *float64
	SensorBattery *float64
	Connected     bool
	HasSensor     bool
	DisplayConfig DisplayConfig
	UpdatedAt     time.Time
}

type DeviceUpdate struct {
	DeviceSerial  string              `json:"deviceSerial"`
	ZoneID        string              `json:"-"`
	UnitName      string              `json:"-"`
	RoomTemp      *float64            `json:"roomTemp,omitempty"`
	Humidity      *float64            `json:"humidity,omitempty"`
	SPHeat        *float64            `json:"spHeat,omitempty"`
	SPCool        *float64            `json:"spCool,omitempty"`
	Power         *int                `json:"power,omitempty"`
	OperationMode *string             `json:"operationMode,omitempty"`
	FanSpeed      *string             `json:"fanSpeed,omitempty"`
	AirDirection  *string             `json:"airDirection,omitempty"`
	RSSI          *float64            `json:"rssi,omitempty"`
	Connected     *bool               `json:"connected,omitempty"`
	HasSensor     *bool               `json:"hasSensor,omitempty"`
	DisplayConfig *DisplayConfigPatch `json:"displayConfig,omitempty"`
	UpdatedAt     time.Time           `json:"-"`
}

type AdapterUpdate struct {
	DeviceSerial string    `json:"deviceSerial"`
	RouterRSSI   *float64  `json:"routerRssi,omitempty"`
	ZoneName     string    `json:"zoneName,omitempty"`
	UpdatedAt    time.Time `json:"-"`
}

type SensorUpdate struct {
	DeviceSerial string    `json:"deviceSerial"`
	Temperature  *float64  `json:"temperature,omitempty"`
	Humidity     *float64  `json:"humidity,omitempty"`
	Battery      *float64  `json:"battery,omitempty"`
	UpdatedAt    time.Time `json:"-"`
}

type DeviceStatusUpdate struct {
	DeviceSerial string    `json:"deviceSerial"`
	Status       string    `json:"status"`
	UpdatedAt    time.Time `json:"-"`
}

type Snapshot struct {
	Ready bool
	Units []UnitState
}

func (u *UnitState) ApplyDeviceUpdate(upd DeviceUpdate)
func (u *UnitState) ApplyAdapterUpdate(upd AdapterUpdate)
func (u *UnitState) ApplySensorUpdate(upd SensorUpdate)
func (u *UnitState) ApplyDeviceStatus(upd DeviceStatusUpdate)
func (u UnitState) EffectiveRSSI() *float64
func (u UnitState) EffectiveName() string
func (u UnitState) Mode() string
func (u UnitState) RunState() string
func (u UnitState) Clone() UnitState
func SortUnits(units []UnitState)
```

Merge & Derivation Invariants:
- **Pointer isolation:** All `Apply*` methods and `Clone()` deep-copy `*float64` and `*int` values so callers and concurrent readers never alias mutable pointers.
- **Partial-update safety:** `ApplyDeviceUpdate` only overwrites fields whose patch pointers are non-nil (and non-empty strings for `DeviceSerial`, `ZoneID`, `UnitName`, `*OperationMode`, `*FanSpeed`, `*AirDirection`). `DisplayConfigPatch` only updates individual non-nil flags (`Filter`, `Defrost`, `HotAdjust`, `Standby`). Never clears wireless `SensorTemp`, `SensorBattery`, or `RouterRSSI`.
- `ApplyAdapterUpdate`: merges `RouterRSSI` if non-nil, updates `UnitName` if `ZoneName != ""`, updates `UpdatedAt` if newer/non-zero.
- `ApplySensorUpdate`: merges `Temperature` -> `SensorTemp`, `Humidity` -> `Humidity`, `Battery` -> `SensorBattery` when non-nil; sets `HasSensor = true`.
- `ApplyDeviceStatus`: sets `Connected = (upd.Status == "connected")`.
- `EffectiveRSSI()`: returns copy of `RSSI` if non-nil, else copy of `RouterRSSI` if non-nil, else `nil`.
- `EffectiveName()`: returns `UnitName` if non-empty, else `DeviceSerial`.
- `Mode()`: returns `"off"` when `Power != nil && *Power == 0`, else `OperationMode` (may be `""` if unknown).
- `RunState()`: precedence order:
  1. `DisplayConfig.Defrost` -> `"defrost"`
  2. `DisplayConfig.HotAdjust` -> `"hotAdjust"`
  3. `DisplayConfig.Standby` -> `"standby"`
  4. `Power != nil && *Power == 0` -> `"off"`
  5. otherwise -> `"normal"`
- `SortUnits(units)`: sorts in-place by `EffectiveName()` ascending, breaking ties by `DeviceSerial` ascending.

---

### 3.3 `internal/kumo` — Auth & V3 Request Layer (`auth.go`, Task 3)

Exported API in `internal/kumo/auth.go`:
```go
package kumo

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	AppVersion              = "3.2.4"
	AppEnv                  = "prd"
	DefaultMinLoginInterval = 10 * time.Second
	DefaultRefreshSkew      = 60 * time.Second
	MaxResponseBodyBytes    = 4 << 20
)

var ErrUnauthorized = errors.New("kumo: unauthorized")

type APIError struct {
	Method     string
	Path       string
	StatusCode int
}

func (e *APIError) Error() string

type JWTClaims struct {
	ID  string `json:"id"`
	Exp int64  `json:"exp"`
}

func ParseJWTClaims(token string) (JWTClaims, error)
func ApplyV3Headers(h http.Header, bearerToken string)
func RedactSecrets(s string, secrets ...string) string

type TokenProvider interface {
	AccessToken(ctx context.Context) (string, error)
	InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error)
}

type AuthConfig struct {
	BaseURL          string
	Username         string
	Password         string
	HTTPClient       *http.Client
	Now              func() time.Time
	Sleep            func(ctx context.Context, d time.Duration) error
	MinLoginInterval time.Duration
	RefreshSkew      time.Duration
}

type AuthManager struct { /* unexported fields protected by sync.Mutex */ }

func NewAuthManager(cfg AuthConfig) (*AuthManager, error)
func (a *AuthManager) Login(ctx context.Context) (string, error)
func (a *AuthManager) UserID() string
func (a *AuthManager) AccessToken(ctx context.Context) (string, error)
func (a *AuthManager) InvalidateAndRefresh(ctx context.Context, failedToken string) (string, error)
func (a *AuthManager) DoJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error
```

Protocol & Security Contract:
- **Required V3 REST Headers** (`ApplyV3Headers`):
  - `Accept: application/json`
  - `Content-Type: application/json`
  - `x-app-version: 3.2.4`
  - `app-env: prd`
  - `x-allow-cache: false`
  - `Cache-Control: no-cache, no-store`
  - `Authorization: Bearer <bearerToken>` (when `bearerToken != ""`)
- **`POST /v3/login`** (no `Authorization` header):
  - Request JSON fixture:
    ```json
    {"username":"user@example.com","password":"secret-password","appVersion":"3.2.4"}
    ```
  - Response JSON fixture (`200 OK`):
    ```json
    {
      "id": "user-uuid-1234",
      "token": {
        "access": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxODkzNDU2MDAwfQ.sig",
        "refresh": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxOTAwMDAwMDAwfQ.sig"
      }
    }
    ```
  - Parse access JWT payload (`strings.Split(token, ".")[1]`) using `base64.RawURLEncoding.DecodeString` into `JWTClaims{ID, Exp}`. Prefer response `id` if non-empty, else `claims.ID`.
- **`POST /v3/refresh`** (`Authorization: Bearer <refreshToken>`):
  - Request JSON fixture:
    ```json
    {"refresh":"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxOTAwMDAwMDAwfQ.sig"}
    ```
  - Response JSON fixture (`200 OK`):
    ```json
    {
      "access": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxODkzNDU5NjAwfQ.sig2",
      "refresh": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJpZCI6InVzZXItdXVpZC0xMjM0IiwiZXhwIjoxOTAwMDAzNjAwfQ.sig2"
    }
    ```
  - If response `refresh` is empty, retain previous refresh token.
  - On HTTP `400`, `401`, or `403` from `/v3/refresh`, clear stored refresh token and fall back to `/v3/login`.
- **Proactive Refresh:** `AccessToken(ctx)` triggers `/v3/refresh` when `accessExp` is known and `now.Add(refreshSkew) >= accessExp`.
- **Single 401 Retry:** `DoJSON` retries **once** on HTTP `401` after calling `InvalidateAndRefresh(ctx, usedToken)`. If the retry also returns `401`, return `*APIError`.
- **Minimum Login Interval:** Consecutive `/v3/login` requests enforce `MinLoginInterval` (default `10s`) via `cfg.Sleep(ctx, remaining)` before issuing the HTTP request.
- **Secret Redaction:** `APIError.Error()` formats only `kumo: <METHOD> <PATH> failed with status <CODE>` (never response bodies). All transport errors pass through `RedactSecrets` scrubbing password, access token, and refresh token.

---

### 3.4 `internal/kumo` — Engine.IO v4 / Socket.IO v4 Protocol Codec (`socket_protocol.go`, Task 4)

Exported API in `internal/kumo/socket_protocol.go`:
```go
package kumo

import (
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

const FrameSeparator = "\x1e"

type OpenPacket struct {
	SID            string `json:"sid"`
	PingIntervalMs int    `json:"pingInterval"`
	PingTimeoutMs  int    `json:"pingTimeout"`
}

type EventKind string

const (
	EventDeviceUpdate  EventKind = "device_update"
	EventAdapterUpdate EventKind = "adapter_update"
	EventSensorUpdate  EventKind = "sensor_update"
	EventDeviceStatus  EventKind = "device_status_v2"
)

type SocketEvent struct {
	Kind          EventKind
	DeviceUpdate  *domain.DeviceUpdate
	AdapterUpdate *domain.AdapterUpdate
	SensorUpdate  *domain.SensorUpdate
	DeviceStatus  *domain.DeviceStatusUpdate
}

func SplitFrames(payload string) []string
func EncodeFrames(frames []string) string
func ParseOpenPacket(packet string) (OpenPacket, error)
func ParseEventPacket(packet string, now time.Time) (SocketEvent, bool, error)
func EncodeSubscribeUser(userID string) (string, error)
func EncodeSubscribeDevice(serial string) (string, error)
func EncodeDeviceStatusRequest(serial string) (string, error)
func EncodeForceAdapterRequest(serial string) (string, error)
```

Verbatim Wire Fixtures:
- **Engine.IO Open (`0`):**
  ```text
  0{"sid":"abc123sid","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}
  ```
- **Multi-frame polling response (`\x1e` delimited):**
  ```text
  2\x1e42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]
  ```
- **Outbound subscription & nudge frames:**
  - `42["subscribe","","user-uuid-1234"]`
  - `42["subscribe","SERIAL001"]`
  - `42["device_status_v2","SERIAL001"]`
  - `42["force_adapter_request","SERIAL001","iuStatus"]`
- **Inbound `device_update`:**
  ```text
  42["device_update",{"deviceSerial":"SERIAL001","roomTemp":21.5,"humidity":47,"spHeat":20.0,"spCool":24.5,"power":1,"operationMode":"heat","fanSpeed":"auto","airDirection":"swing","rssi":-54,"connected":true,"displayConfig":{"filter":false,"defrost":false,"hotAdjust":false,"standby":false}}]
  ```
- **Inbound `adapter_update`:**
  ```text
  42["adapter_update",{"deviceSerial":"SERIAL001","routerRssi":-58,"zoneName":"Living Room"}]
  ```
- **Inbound `sensor_update`:**
  ```text
  42["sensor_update",{"deviceSerial":"SERIAL001","temperature":21.2,"humidity":48,"battery":92}]
  ```
- **Inbound `device_status_v2`** (supports object payload and 3-element array form):
  ```text
  42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]
  ```
  or:
  ```text
  42["device_status_v2","SERIAL001","disconnected"]
  ```

Unknown `42["other_event",...]` returns `(SocketEvent{}, false, nil)`.

---

### 3.5 `internal/metrics` — Prometheus 0.0.4 Renderer & HTTP Handler (`render.go`, Task 5)

Exported API in `internal/metrics/render.go`:
```go
package metrics

import (
	"io"
	"net/http"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

const ContentType = "text/plain; version=0.0.4; charset=utf-8"

type SnapshotProvider interface {
	Snapshot() domain.Snapshot
}

func Render(w io.Writer, snap domain.Snapshot) error
func NewHandler(provider SnapshotProvider) http.Handler
```

Exact Metric Families (in canonical output order, all `gauge`, samples sorted by `unit_name` ascending):
1. `kumo_room_temperature_celsius{unit_name="..."}` (omit if `RoomTemp == nil` or NaN/Inf)
2. `kumo_sensor_temperature_celsius{unit_name="..."}` (omit if `SensorTemp == nil` or NaN/Inf)
3. `kumo_humidity_percent{unit_name="..."}` (omit if `Humidity == nil` or NaN/Inf)
4. `kumo_setpoint_heat_celsius{unit_name="..."}` (omit if `SPHeat == nil` or NaN/Inf)
5. `kumo_setpoint_cool_celsius{unit_name="..."}` (omit if `SPCool == nil` or NaN/Inf)
6. `kumo_standby_status{unit_name="..."}` (`1` or `0`)
7. `kumo_filter_dirty{unit_name="..."}` (`1` or `0`)
8. `kumo_defrost_active{unit_name="..."}` (`1` or `0`)
9. `kumo_sensor_battery_percent{unit_name="..."}` (omit if `SensorBattery == nil` or NaN/Inf)
10. `kumo_wifi_rssi{unit_name="..."}` (omit if `EffectiveRSSI() == nil` or NaN/Inf)
11. `kumo_mode_info{mode="...",unit_name="..."} 1` (omit if `Mode() == ""`; single active label pair per unit)
12. `kumo_fan_speed_info{fan_speed="...",unit_name="..."} 1` (omit if `FanSpeed == ""`)
13. `kumo_vane_direction_info{unit_name="...",vane_direction="..."} 1` (omit if `AirDirection == ""`)
14. `kumo_runstate_info{runstate="...",unit_name="..."} 1` (`"defrost"`, `"hotAdjust"`, `"standby"`, `"off"`, or `"normal"`)
15. `kumo_unit_connected{unit_name="..."}` (`1` or `0`)
16. `kumo_exporter_up` (`1` when `snap.Ready == true`, `0` otherwise — always emitted)

Formatting & HTTP Contract:
- Unit families with zero emitted samples omit their `# HELP` and `# TYPE` lines.
- Label values escape `\` -> `\\`, `"` -> `\"`, `\n` -> `\n`.
- Floats formatted with `strconv.FormatFloat(v, 'g', -1, 64)`.
- `GET /metrics` sets `Content-Type: text/plain; version=0.0.4; charset=utf-8`, renders into a buffer before writing `200 OK`.
- `GET /healthz` returns `200 OK`, `Content-Type: text/plain; charset=utf-8`, body `ok\n`.
- Non-GET/HEAD methods return `405 Method Not Allowed`; unknown paths return `404 Not Found`.

Verbatim `/metrics` Output Fixture (1 unit):
```text
# HELP kumo_room_temperature_celsius Current room temperature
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
```

---

### 3.6 `internal/kumo` — V3 REST Client (`client.go`, Task 6)

Exported API in `internal/kumo/client.go`:
```go
package kumo

import (
	"context"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

type Site struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ZoneAdapter struct {
	DeviceSerial  string   `json:"deviceSerial"`
	RoomTemp      *float64 `json:"roomTemp"`
	Humidity      *float64 `json:"humidity"`
	SPHeat        *float64 `json:"spHeat"`
	SPCool        *float64 `json:"spCool"`
	Power         *int     `json:"power"`
	OperationMode *string  `json:"operationMode"`
	Connected     *bool    `json:"connected"`
	HasSensor     *bool    `json:"hasSensor"`
	UpdatedAt     string   `json:"updatedAt"`
}

type Zone struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Adapter *ZoneAdapter `json:"adapter"`
}

type DeviceSnapshot struct {
	DeviceSerial  string                     `json:"deviceSerial"`
	RSSI          *float64                   `json:"rssi"`
	Power         *int                       `json:"power"`
	OperationMode *string                    `json:"operationMode"`
	Humidity      *float64                   `json:"humidity"`
	FanSpeed      *string                    `json:"fanSpeed"`
	AirDirection  *string                    `json:"airDirection"`
	RoomTemp      *float64                   `json:"roomTemp"`
	SPCool        *float64                   `json:"spCool"`
	SPHeat        *float64                   `json:"spHeat"`
	Connected     *bool                      `json:"connected"`
	DisplayConfig *domain.DisplayConfigPatch `json:"displayConfig"`
}

type BootstrapResult struct {
	UserID       string
	Units        []domain.UnitState
	DeviceErrors map[string]error
}

type Client struct { /* wraps *AuthManager */ }

func NewClient(auth *AuthManager) *Client
func (c *Client) Auth() *AuthManager
func (c *Client) ListSites(ctx context.Context) ([]Site, error)
func (c *Client) ListZones(ctx context.Context, siteID string) ([]Zone, error)
func (c *Client) GetDevice(ctx context.Context, deviceSerial string) (DeviceSnapshot, error)
func (c *Client) FetchAll(ctx context.Context) (BootstrapResult, error)
```

Verbatim REST Fixtures:
- `GET /v3/sites/`:
  ```json
  [{"id":"site-1","name":"Home"}]
  ```
- `GET /v3/sites/site-1/zones`:
  ```json
  [
    {
      "id": "zone-1",
      "name": "Living Room",
      "adapter": {
        "deviceSerial": "SERIAL001",
        "roomTemp": 21.5,
        "humidity": 46,
        "spHeat": 20.0,
        "spCool": 24.0,
        "power": 1,
        "operationMode": "heat",
        "connected": true,
        "hasSensor": true,
        "updatedAt": "2026-01-02T15:04:05Z"
      }
    }
  ]
  ```
- `GET /v3/devices/SERIAL001`:
  ```json
  {
    "deviceSerial": "SERIAL001",
    "rssi": -54,
    "power": 1,
    "operationMode": "heat",
    "humidity": 46,
    "fanSpeed": "auto",
    "airDirection": "swing",
    "roomTemp": 21.5,
    "spCool": 24.0,
    "spHeat": 20.0,
    "connected": true,
    "displayConfig": {
      "filter": false,
      "defrost": false,
      "hotAdjust": false,
      "standby": false
    }
  }
  ```

Behavior:
- `ListSites` calls `GET /v3/sites/`.
- `ListZones` calls `GET /v3/sites/{url.PathEscape(siteID)}/zones`.
- `GetDevice` calls `GET /v3/devices/{url.PathEscape(deviceSerial)}`.
- `FetchAll`:
  1. Calls `ListSites(ctx)` (which authenticates via `AuthManager` if needed and populates `UserID`).
  2. For each site, calls `ListZones(ctx, site.ID)`.
  3. Skips zones where `zone.Adapter == nil || zone.Adapter.DeviceSerial == ""`.
  4. Builds initial `domain.UnitState` from zone + adapter fields, then calls `GetDevice(ctx, serial)` and merges via `ApplyDeviceUpdate`.
  5. If `GetDevice` fails for one device, preserves the zone-level `UnitState` and records the error in `BootstrapResult.DeviceErrors[serial]` rather than failing the entire site scrape.
  6. Sorts `BootstrapResult.Units` via `domain.SortUnits` and sets `UserID: c.auth.UserID()`.

---

### 3.7 `internal/kumo` — Socket.IO v4 HTTP Long-Poll Client (`socket.go`, Task 7)

Exported API in `internal/kumo/socket.go`:
```go
package kumo

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

var (
	ErrSocketAuthRejected = errors.New("kumo: socket authentication rejected")
	ErrSocketDisconnected = errors.New("kumo: socket disconnected by server")
)

type SocketConfig struct {
	SocketURL  string
	Tokens     TokenProvider
	HTTPClient *http.Client
	Now        func() time.Time
	Logger     *slog.Logger
}

type SocketClient struct { /* unexported fields */ }
type SocketSession struct { /* unexported fields */ }

func NewSocketClient(cfg SocketConfig) (*SocketClient, error)
func (c *SocketClient) Connect(ctx context.Context, userID string, serials []string) (*SocketSession, error)
func (s *SocketSession) SID() string
func (s *SocketSession) Run(ctx context.Context, onEvent func(SocketEvent)) error
func (s *SocketSession) ForceAdapterRequest(ctx context.Context, serials []string) error
```

Session Lifecycle Contract:
1. **Handshake:** `GET {SocketURL}/socket.io/?EIO=4&transport=polling` with `Authorization: Bearer <accessToken>`. Parse `0{...}` via `ParseOpenPacket`. On HTTP `401`/`403`, call `Tokens.InvalidateAndRefresh(ctx, token)` and return `ErrSocketAuthRejected`.
2. **Namespace Connect:** `POST {SocketURL}/socket.io/?EIO=4&transport=polling&sid={sid}` (`Content-Type: text/plain;charset=UTF-8`, `Authorization: Bearer <accessToken>`) with body `"40"`. Then `GET` poll with `sid={sid}`:
   - `"2"` -> immediately POST `"3"` and re-poll for `"40"`.
   - Prefix `"44"` -> call `Tokens.InvalidateAndRefresh(ctx, token)` and return `ErrSocketAuthRejected`.
   - `"1"` or prefix `"41"` -> return `ErrSocketDisconnected`.
   - Prefix `"40"` -> connected; buffer any trailing `"42..."` packets from the same response for delivery at the start of `Run`.
3. **Initial Subscriptions & Nudge:** Immediately POST `\x1e`-delimited frames:
   - `EncodeSubscribeUser(userID)` (when `userID != ""`)
   - For each `serial` in `serials`: `EncodeSubscribeDevice(serial)`, `EncodeDeviceStatusRequest(serial)`, `EncodeForceAdapterRequest(serial)`.
4. **Long-Poll Loop (`Run`):**
   - Delivers any buffered `42` events first.
   - Repeatedly `GET ...&sid={sid}` with `Authorization: Bearer <accessToken>` (using a per-poll timeout derived from `pingInterval + pingTimeout + 10s`, bounded to `[5s, 120s]`, unless `ctx` has a shorter deadline):
     - Split body on `\x1e`.
     - `"2"` -> immediately POST `"3"` (serialized under `postMu`).
     - `"1"` or prefix `"41"` -> return `ErrSocketDisconnected`.
     - Prefix `"44"` or HTTP `401`/`403` -> call `Tokens.InvalidateAndRefresh(ctx, token)` and return `ErrSocketAuthRejected`.
     - Prefix `"42"` -> `ParseEventPacket(pkt, now())`; if handled and `onEvent != nil`, invoke `onEvent(ev)`; log warning and continue on malformed event JSON.
5. **Active Nudge (`ForceAdapterRequest`):**
   - No-op returning `nil` if `len(serials) == 0`.
   - Encodes `EncodeForceAdapterRequest(serial)` for each serial joined by `\x1e` and POSTs to `...&sid={sid}` under `postMu`.

---

### 3.8 `internal/collector` — Liveness & Fallback Coordinator (`collector.go`, Task 8)

Exported API in `internal/collector/collector.go`:
```go
package collector

import (
	"context"
	"log/slog"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/kumo"
)

const (
	DefaultInitialBackoff = 2 * time.Second
	DefaultMaxBackoff     = 60 * time.Second
	StaleMultiplier       = 5
)

type RESTClient interface {
	FetchAll(ctx context.Context) (kumo.BootstrapResult, error)
}

type SocketSession interface {
	Run(ctx context.Context, onEvent func(kumo.SocketEvent)) error
	ForceAdapterRequest(ctx context.Context, serials []string) error
}

type SocketDialFunc func(ctx context.Context, userID string, serials []string) (SocketSession, error)

type Config struct {
	RefreshInterval time.Duration
	InitialBackoff  time.Duration
	MaxBackoff      time.Duration
	Now             func() time.Time
	Sleep           func(ctx context.Context, d time.Duration) error
	Logger          *slog.Logger
}

type Collector struct { /* unexported fields protected by sync.RWMutex */ }

func New(rest RESTClient, dialSocket SocketDialFunc, cfg Config) (*Collector, error)
func (c *Collector) Run(ctx context.Context) error
func (c *Collector) Snapshot() domain.Snapshot
```

Coordination Invariants:
- **Pre-Bootstrap State:** `Snapshot()` returns `domain.Snapshot{Ready: false}` until initial `rest.FetchAll(ctx)` succeeds.
- **Bootstrap Retry Loop:** On transient bootstrap errors, retries with exponential backoff (`InitialBackoff`..`MaxBackoff`, doubling each attempt, capped at `MaxBackoff`), exiting immediately on `ctx.Done()`.
- **Post-Bootstrap Loops:** Once initial `FetchAll` succeeds, stores `userID`, populates `units`, marks `ready = true`, initializes `lastDeviceUpdate = now()`, and runs two goroutines tracked by `sync.WaitGroup`:
  1. **Socket Loop:** Calls `dialSocket(ctx, userID, allSerials)`. On success, registers `activeSession`, runs `session.Run(ctx, c.handleEvent)`. On exit, clears `activeSession`. Resets backoff to `InitialBackoff` if the session delivered at least one event or lasted `>= InitialBackoff`, otherwise doubles backoff up to `MaxBackoff`. Sleeps before reconnecting.
  2. **Periodic Tick Loop (every `RefreshInterval`):**
     - If `activeSession != nil`: calls `activeSession.ForceAdapterRequest(ctx, connectedSerials)` (only units with `Connected == true`).
     - If `activeSession == nil` **or** `now().Sub(lastDeviceUpdate) >= StaleMultiplier * RefreshInterval`: executes `rest.FetchAll(ctx)` and merges fetched units via `ApplyDeviceUpdate` (preserving wireless `SensorTemp`, `SensorBattery`, and `RouterRSSI` from prior Socket.IO events).
- **Event Handling (`handleEvent`):**
  - `EventDeviceUpdate`: applies `ApplyDeviceUpdate` and sets `lastDeviceUpdate = now()`.
  - `EventAdapterUpdate`: applies `ApplyAdapterUpdate`.
  - `EventSensorUpdate`: applies `ApplySensorUpdate`.
  - `EventDeviceStatus`: applies `ApplyDeviceStatus`.
- **Clean Shutdown:** `Run(ctx)` cancels internal work on `ctx.Done()`, waits for all internal goroutines to exit, and returns `nil`.

---

### 3.9 `cmd/kumo-exporter` — Binary Entrypoint (`main.go`, Task 9)

Entrypoint Contract:
- `main()` loads `config.LoadFromEnv()`, initializes `slog.New(slog.NewTextHandler(os.Stderr, nil))`, logs startup parameters using `cfg` (`slog.LogValuer` ensures password is `[REDACTED]`), opens TCP listener on `cfg.ListenAddr()`, sets up `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`, and delegates to:
  ```go
  func run(ctx context.Context, cfg config.Config, logger *slog.Logger, ln net.Listener) error
  ```
- `run` starts `http.Server` (`ReadHeaderTimeout: 10s`, `WriteTimeout: 30s`, `IdleTimeout: 60s`) serving `metrics.NewHandler(coll)` **before** waiting for Kumo Cloud login so `/healthz` (`200 ok`) and `/metrics` (`kumo_exporter_up 0`) are available immediately during transient upstream outages.
- Launches `coll.Run(collCtx)` in a background goroutine.
- On `ctx.Done()`, cancels `collCtx`, invokes `srv.Shutdown` with a `10s` deadline, waits for the collector goroutine to exit, and returns `nil`.

---

### 3.10 Multi-Stage `Dockerfile` & Legacy Python Cutover (Task 10)

- Delete `exporter.py` and `requirements.txt`.
- Replace `Dockerfile`:
  ```dockerfile
  FROM golang:1.25-alpine AS builder

  WORKDIR /src
  COPY go.mod ./
  COPY cmd ./cmd
  COPY internal ./internal

  RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kumo-exporter ./cmd/kumo-exporter

  FROM alpine:3.21

  RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 kumo
  COPY --from=builder /out/kumo-exporter /usr/local/bin/kumo-exporter

  USER kumo
  EXPOSE 9555

  ENTRYPOINT ["/usr/local/bin/kumo-exporter"]
  ```

---

## 4. Implementation Slice DAG

| Task ID | Title | Depends On | Target Files | Test Mode | Risk Tier |
|---------|-------|------------|--------------|-----------|-----------|
| `1` | Bootstrap Go module and env config | — | `go.mod`, `internal/config/config.go`, `internal/config/config_test.go` | `implementation_tests` | `standard` |
| `2` | Implement domain unit state and merge rules | `1` | `internal/domain/unit.go`, `internal/domain/unit_contract_test.go` | `contract_tdd` | `standard` |
| `3` | Implement Comfort V3 auth, JWT refresh, and redaction | `2` | `internal/kumo/auth.go`, `internal/kumo/auth_contract_test.go` | `contract_tdd` | `high` |
| `4` | Implement Engine.IO and Socket.IO v4 packet codec | `2` | `internal/kumo/socket_protocol.go`, `internal/kumo/socket_protocol_contract_test.go` | `contract_tdd` | `standard` |
| `5` | Implement Prometheus 0.0.4 renderer and HTTP handler | `2` | `internal/metrics/render.go`, `internal/metrics/render_contract_test.go` | `contract_tdd` | `standard` |
| `6` | Implement Comfort V3 REST sites, zones, and devices client | `3` | `internal/kumo/client.go`, `internal/kumo/client_contract_test.go` | `contract_tdd` | `standard` |
| `7` | Implement Socket.IO v4 HTTP long-poll streaming client | `3`, `4` | `internal/kumo/socket.go`, `internal/kumo/socket_contract_test.go` | `contract_tdd` | `standard` |
| `8` | Implement periodic liveness and REST fallback collector | `6`, `7` | `internal/collector/collector.go`, `internal/collector/collector_contract_test.go` | `contract_tdd` | `standard` |
| `9` | Wire kumo-exporter CLI entrypoint and E2E verification | `5`, `8` | `cmd/kumo-exporter/main.go`, `cmd/kumo-exporter/main_test.go` | `implementation_tests` | `standard` |
| `10` | Replace Dockerfile with static Go build and delete Python | `9` | `Dockerfile`, `exporter.py`, `requirements.txt` | `regression_only` | `standard` |
