package kumo

import (
	"context"
	"net/url"
	"time"

	"forgejo.moroney.house/pmoroney/kumo-exporter/internal/domain"
)

// Site is a Comfort V3 site as returned by GET /v3/sites/.
type Site struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ZoneAdapter carries the zone's adapter identity and last-known telemetry
// as returned inside a Zone by GET /v3/sites/{siteID}/zones.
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

// Zone is a single Comfort V3 zone.
type Zone struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Adapter *ZoneAdapter `json:"adapter"`
}

// DeviceSnapshot is the REST device detail as returned by
// GET /v3/devices/{deviceSerial}.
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

// BootstrapResult is the outcome of a full FetchAll scrape: merged unit
// states plus per-device errors that must not fail the whole scrape.
type BootstrapResult struct {
	UserID       string
	Units        []domain.UnitState
	DeviceErrors map[string]error
}

// Client wraps *AuthManager and speaks the Comfort V3 REST API
// (spec section 3.6).
type Client struct {
	auth *AuthManager
}

// NewClient builds a Client backed by the given AuthManager.
func NewClient(auth *AuthManager) *Client {
	return &Client{auth: auth}
}

// Auth exposes the underlying AuthManager.
func (c *Client) Auth() *AuthManager {
	return c.auth
}

// ListSites lists the caller's sites.
func (c *Client) ListSites(ctx context.Context) ([]Site, error) {
	var sites []Site
	err := c.auth.DoJSON(ctx, "GET", "/v3/sites/", nil, &sites)
	return sites, err
}

// ListZones lists the zones of a site.
func (c *Client) ListZones(ctx context.Context, siteID string) ([]Zone, error) {
	var zones []Zone
	path := "/v3/sites/" + url.PathEscape(siteID) + "/zones"
	err := c.auth.DoJSON(ctx, "GET", path, nil, &zones)
	return zones, err
}

// GetDevice fetches the REST snapshot of one device.
func (c *Client) GetDevice(ctx context.Context, deviceSerial string) (DeviceSnapshot, error) {
	var snap DeviceSnapshot
	path := "/v3/devices/" + url.PathEscape(deviceSerial)
	err := c.auth.DoJSON(ctx, "GET", path, nil, &snap)
	return snap, err
}

// FetchAll performs the full sites→zones→devices bootstrap scrape.
func (c *Client) FetchAll(ctx context.Context) (BootstrapResult, error) {
	res := BootstrapResult{
		DeviceErrors: make(map[string]error),
	}

	sites, err := c.ListSites(ctx)
	if err != nil {
		return BootstrapResult{}, err
	}

	for _, site := range sites {
		zones, err := c.ListZones(ctx, site.ID)
		if err != nil {
			return BootstrapResult{}, err
		}

		for _, zone := range zones {
			if zone.Adapter == nil || zone.Adapter.DeviceSerial == "" {
				continue
			}

			serial := zone.Adapter.DeviceSerial
			u := domain.UnitState{
				DeviceSerial: serial,
				ZoneID:       zone.ID,
				UnitName:     zone.Name,
				RoomTemp:     zone.Adapter.RoomTemp,
				Humidity:     zone.Adapter.Humidity,
				SPHeat:       zone.Adapter.SPHeat,
				SPCool:       zone.Adapter.SPCool,
				Power:        zone.Adapter.Power,
			}
			if zone.Adapter.OperationMode != nil {
				u.OperationMode = *zone.Adapter.OperationMode
			}
			if zone.Adapter.Connected != nil {
				u.Connected = *zone.Adapter.Connected
			}
			if zone.Adapter.HasSensor != nil {
				u.HasSensor = *zone.Adapter.HasSensor
			}
			if zone.Adapter.UpdatedAt != "" {
				if t, err := time.Parse(time.RFC3339, zone.Adapter.UpdatedAt); err == nil {
					u.UpdatedAt = t
				}
			}

			snap, err := c.GetDevice(ctx, serial)
			if err != nil {
				res.DeviceErrors[serial] = err
			} else {
				upd := domain.DeviceUpdate{
					DeviceSerial:  snap.DeviceSerial,
					RSSI:          snap.RSSI,
					Power:         snap.Power,
					OperationMode: snap.OperationMode,
					Humidity:      snap.Humidity,
					FanSpeed:      snap.FanSpeed,
					AirDirection:  snap.AirDirection,
					RoomTemp:      snap.RoomTemp,
					SPCool:        snap.SPCool,
					SPHeat:        snap.SPHeat,
					Connected:     snap.Connected,
					DisplayConfig: snap.DisplayConfig,
				}
				u.ApplyDeviceUpdate(upd)
			}
			res.Units = append(res.Units, u)
		}
	}

	domain.SortUnits(res.Units)
	res.UserID = c.auth.UserID()
	return res, nil
}
