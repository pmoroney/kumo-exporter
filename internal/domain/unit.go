package domain

import (
	"sort"
	"time"
)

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

func (u *UnitState) ApplyDeviceUpdate(upd DeviceUpdate) {
	if upd.DeviceSerial != "" {
		u.DeviceSerial = upd.DeviceSerial
	}
	if upd.ZoneID != "" {
		u.ZoneID = upd.ZoneID
	}
	if upd.UnitName != "" {
		u.UnitName = upd.UnitName
	}
	if upd.RoomTemp != nil {
		val := *upd.RoomTemp
		u.RoomTemp = &val
	}
	if upd.Humidity != nil {
		val := *upd.Humidity
		u.Humidity = &val
	}
	if upd.SPHeat != nil {
		val := *upd.SPHeat
		u.SPHeat = &val
	}
	if upd.SPCool != nil {
		val := *upd.SPCool
		u.SPCool = &val
	}
	if upd.Power != nil {
		val := *upd.Power
		u.Power = &val
	}
	if upd.OperationMode != nil && *upd.OperationMode != "" {
		u.OperationMode = *upd.OperationMode
	}
	if upd.FanSpeed != nil && *upd.FanSpeed != "" {
		u.FanSpeed = *upd.FanSpeed
	}
	if upd.AirDirection != nil && *upd.AirDirection != "" {
		u.AirDirection = *upd.AirDirection
	}
	if upd.RSSI != nil {
		val := *upd.RSSI
		u.RSSI = &val
	}
	if upd.Connected != nil {
		u.Connected = *upd.Connected
	}
	if upd.HasSensor != nil {
		u.HasSensor = *upd.HasSensor
	}
	if upd.DisplayConfig != nil {
		patch := upd.DisplayConfig
		if patch.Filter != nil {
			u.DisplayConfig.Filter = *patch.Filter
		}
		if patch.Defrost != nil {
			u.DisplayConfig.Defrost = *patch.Defrost
		}
		if patch.HotAdjust != nil {
			u.DisplayConfig.HotAdjust = *patch.HotAdjust
		}
		if patch.Standby != nil {
			u.DisplayConfig.Standby = *patch.Standby
		}
	}
	if !upd.UpdatedAt.IsZero() {
		u.UpdatedAt = upd.UpdatedAt
	}
}

func (u *UnitState) ApplyAdapterUpdate(upd AdapterUpdate) {
	if upd.RouterRSSI != nil {
		val := *upd.RouterRSSI
		u.RouterRSSI = &val
	}
	if upd.ZoneName != "" {
		u.UnitName = upd.ZoneName
	}
	if !upd.UpdatedAt.IsZero() {
		u.UpdatedAt = upd.UpdatedAt
	}
}

func (u *UnitState) ApplySensorUpdate(upd SensorUpdate) {
	if upd.Temperature != nil {
		val := *upd.Temperature
		u.SensorTemp = &val
	}
	if upd.Humidity != nil {
		val := *upd.Humidity
		u.Humidity = &val
	}
	if upd.Battery != nil {
		val := *upd.Battery
		u.SensorBattery = &val
	}
	u.HasSensor = true
	if !upd.UpdatedAt.IsZero() {
		u.UpdatedAt = upd.UpdatedAt
	}
}

func (u *UnitState) ApplyDeviceStatus(upd DeviceStatusUpdate) {
	u.Connected = (upd.Status == "connected")
	if !upd.UpdatedAt.IsZero() {
		u.UpdatedAt = upd.UpdatedAt
	}
}

func (u UnitState) EffectiveRSSI() *float64 {
	if u.RSSI != nil {
		val := *u.RSSI
		return &val
	}
	if u.RouterRSSI != nil {
		val := *u.RouterRSSI
		return &val
	}
	return nil
}

func (u UnitState) EffectiveName() string {
	if u.UnitName != "" {
		return u.UnitName
	}
	return u.DeviceSerial
}

func (u UnitState) Mode() string {
	if u.Power != nil && *u.Power == 0 {
		return "off"
	}
	return u.OperationMode
}

func (u UnitState) RunState() string {
	if u.DisplayConfig.Defrost {
		return "defrost"
	}
	if u.DisplayConfig.HotAdjust {
		return "hotAdjust"
	}
	if u.DisplayConfig.Standby {
		return "standby"
	}
	if u.Power != nil && *u.Power == 0 {
		return "off"
	}
	return "normal"
}

func (u UnitState) Clone() UnitState {
	c := u
	if u.RoomTemp != nil {
		val := *u.RoomTemp
		c.RoomTemp = &val
	}
	if u.SensorTemp != nil {
		val := *u.SensorTemp
		c.SensorTemp = &val
	}
	if u.Humidity != nil {
		val := *u.Humidity
		c.Humidity = &val
	}
	if u.SPHeat != nil {
		val := *u.SPHeat
		c.SPHeat = &val
	}
	if u.SPCool != nil {
		val := *u.SPCool
		c.SPCool = &val
	}
	if u.Power != nil {
		val := *u.Power
		c.Power = &val
	}
	if u.RSSI != nil {
		val := *u.RSSI
		c.RSSI = &val
	}
	if u.RouterRSSI != nil {
		val := *u.RouterRSSI
		c.RouterRSSI = &val
	}
	if u.SensorBattery != nil {
		val := *u.SensorBattery
		c.SensorBattery = &val
	}
	return c
}

func SortUnits(units []UnitState) {
	sort.Slice(units, func(i, j int) bool {
		ni := units[i].EffectiveName()
		nj := units[j].EffectiveName()
		if ni != nj {
			return ni < nj
		}
		return units[i].DeviceSerial < units[j].DeviceSerial
	})
}
