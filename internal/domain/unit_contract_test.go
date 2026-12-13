package domain

import (
	"strconv"
	"testing"
	"time"
)

func f64ptr(v float64) *float64 { return &v }
func iptr(v int) *int           { return &v }
func bptr(v bool) *bool         { return &v }
func sptr(v string) *string     { return &v }

// fval / ival format pointers without dereferencing nil (safe in error messages).
func fval(p *float64) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.FormatFloat(*p, 'f', -1, 64)
}

func ival(p *int) string {
	if p == nil {
		return "<nil>"
	}
	return strconv.Itoa(*p)
}

func TestApplyDeviceUpdatePartialMergeAndPointerIsolation(t *testing.T) {
	u := &UnitState{
		DeviceSerial:  "SERIAL001",
		ZoneID:        "zone-1",
		UnitName:      "Living Room",
		RoomTemp:      f64ptr(21.5),
		Humidity:      f64ptr(47),
		SPCool:        f64ptr(24.0),
		Power:         iptr(1),
		OperationMode: "cool",
		FanSpeed:      "low",
		AirDirection:  "down",
		RSSI:          f64ptr(-54),
		RouterRSSI:    f64ptr(-58),
		SensorTemp:    f64ptr(21.2),
		SensorBattery: f64ptr(92),
		Connected:     true,
		HasSensor:     true,
		DisplayConfig: DisplayConfig{Filter: true, Defrost: true},
	}

	newRoom := f64ptr(22.1)
	newHeat := f64ptr(20.5)
	emptyOp := sptr("") // empty strings must NOT clobber existing values
	upd := DeviceUpdate{
		DeviceSerial:  "SERIAL001",
		RoomTemp:      newRoom,
		SPHeat:        newHeat,
		OperationMode: emptyOp,
		DisplayConfig: &DisplayConfigPatch{Standby: bptr(true)},
	}
	u.ApplyDeviceUpdate(upd)

	// Merged fields.
	if u.RoomTemp == nil || *u.RoomTemp != 22.1 {
		t.Errorf("RoomTemp not merged, got %v", u.RoomTemp)
	}
	if u.SPHeat == nil || *u.SPHeat != 20.5 {
		t.Errorf("SPHeat not merged, got %v", u.SPHeat)
	}
	// Unrelated fields preserved.
	if u.Humidity == nil || *u.Humidity != 47 {
		t.Errorf("Humidity clobbered, got %v", u.Humidity)
	}
	if u.SPCool == nil || *u.SPCool != 24.0 {
		t.Errorf("SPCool clobbered, got %v", u.SPCool)
	}
	if u.Power == nil || *u.Power != 1 {
		t.Errorf("Power clobbered, got %v", u.Power)
	}
	if u.OperationMode != "cool" {
		t.Errorf("OperationMode clobbered by empty string, got %q", u.OperationMode)
	}
	if u.FanSpeed != "low" || u.AirDirection != "down" {
		t.Errorf("string fields clobbered: fan=%q dir=%q", u.FanSpeed, u.AirDirection)
	}
	if u.RSSI == nil || *u.RSSI != -54 {
		t.Errorf("RSSI clobbered, got %v", u.RSSI)
	}
	if u.RouterRSSI == nil || *u.RouterRSSI != -58 {
		t.Errorf("RouterRSSI must never be cleared, got %v", u.RouterRSSI)
	}
	if u.SensorTemp == nil || *u.SensorTemp != 21.2 {
		t.Errorf("SensorTemp must never be cleared, got %v", u.SensorTemp)
	}
	if u.SensorBattery == nil || *u.SensorBattery != 92 {
		t.Errorf("SensorBattery must never be cleared, got %v", u.SensorBattery)
	}
	if !u.Connected || !u.HasSensor {
		t.Errorf("boolean state clobbered: connected=%v hasSensor=%v", u.Connected, u.HasSensor)
	}
	// DisplayConfigPatch must merge per-flag, not replace the struct.
	wantDC := DisplayConfig{Filter: true, Defrost: true, Standby: true}
	if u.DisplayConfig != wantDC {
		t.Errorf("DisplayConfig not partially merged, got %+v want %+v", u.DisplayConfig, wantDC)
	}

	// Pointer isolation: mutating the input patch's backing values must not
	// change already-applied state.
	*newRoom = 99
	*newHeat = 99
	if u.RoomTemp == nil || *u.RoomTemp != 22.1 {
		t.Errorf("aliasing input pointer: RoomTemp changed to %v", fval(u.RoomTemp))
	}
	if u.SPHeat == nil || *u.SPHeat != 20.5 {
		t.Errorf("aliasing input pointer: SPHeat changed to %v", fval(u.SPHeat))
	}
}

func TestApplyAdapterAndSensorUpdates(t *testing.T) {
	// adapter_update: RouterRSSI fallback + non-empty ZoneName -> UnitName.
	u := &UnitState{DeviceSerial: "SERIAL001", RSSI: f64ptr(-54)}
	router := f64ptr(-58)
	u.ApplyAdapterUpdate(AdapterUpdate{DeviceSerial: "SERIAL001", RouterRSSI: router, ZoneName: "Living Room"})
	if u.RouterRSSI == nil || *u.RouterRSSI != -58 {
		t.Errorf("RouterRSSI not merged, got %v", u.RouterRSSI)
	}
	if u.UnitName != "Living Room" {
		t.Errorf("UnitName not set from ZoneName, got %q", u.UnitName)
	}
	*router = 1
	if u.RouterRSSI == nil || *u.RouterRSSI != -58 {
		t.Errorf("aliasing input pointer: RouterRSSI changed to %v", fval(u.RouterRSSI))
	}
	// Empty ZoneName must not clobber an existing UnitName.
	u2 := &UnitState{DeviceSerial: "SERIAL002", UnitName: "Keep Me"}
	u2.ApplyAdapterUpdate(AdapterUpdate{DeviceSerial: "SERIAL002", RouterRSSI: f64ptr(-60)})
	if u2.UnitName != "Keep Me" {
		t.Errorf("UnitName clobbered by empty ZoneName, got %q", u2.UnitName)
	}
	// RouterRSSI nil must not clear an existing value.
	u3 := &UnitState{DeviceSerial: "SERIAL003", RouterRSSI: f64ptr(-70)}
	u3.ApplyAdapterUpdate(AdapterUpdate{DeviceSerial: "SERIAL003"})
	if u3.RouterRSSI == nil || *u3.RouterRSSI != -70 {
		t.Errorf("existing RouterRSSI cleared by nil patch, got %v", u3.RouterRSSI)
	}

	// EffectiveRSSI: prefer device RSSI, else RouterRSSI, else nil.
	if got := u.EffectiveRSSI(); got == nil || *got != -54 {
		t.Errorf("EffectiveRSSI must prefer device RSSI, got %v", got)
	}
	onlyRouter := &UnitState{DeviceSerial: "SERIAL004", RouterRSSI: f64ptr(-60)}
	if got := onlyRouter.EffectiveRSSI(); got == nil || *got != -60 {
		t.Errorf("EffectiveRSSI must fall back to RouterRSSI, got %v", got)
	}
	none := &UnitState{}
	if got := none.EffectiveRSSI(); got != nil {
		t.Errorf("EffectiveRSSI with no source must be nil, got %v", got)
	}

	// sensor_update: merges SensorTemp/Humidity/SensorBattery without
	// clobbering device RSSI.
	s := &UnitState{DeviceSerial: "SERIAL005", RSSI: f64ptr(-54), Humidity: f64ptr(40)}
	temp := f64ptr(21.2)
	hum := f64ptr(48)
	bat := f64ptr(92)
	s.ApplySensorUpdate(SensorUpdate{DeviceSerial: "SERIAL005", Temperature: temp, Humidity: hum, Battery: bat})
	if s.SensorTemp == nil || *s.SensorTemp != 21.2 {
		t.Errorf("SensorTemp not merged, got %v", s.SensorTemp)
	}
	if s.Humidity == nil || *s.Humidity != 48 {
		t.Errorf("Humidity not merged, got %v", s.Humidity)
	}
	if s.SensorBattery == nil || *s.SensorBattery != 92 {
		t.Errorf("SensorBattery not merged, got %v", s.SensorBattery)
	}
	if !s.HasSensor {
		t.Errorf("HasSensor must be true after sensor_update")
	}
	if s.RSSI == nil || *s.RSSI != -54 {
		t.Errorf("sensor_update clobbered device RSSI, got %v", s.RSSI)
	}
	*temp = 0
	*hum = 0
	*bat = 0
	if s.SensorTemp == nil || *s.SensorTemp != 21.2 {
		t.Errorf("aliasing input pointer: SensorTemp changed to %v", fval(s.SensorTemp))
	}
	if s.Humidity == nil || *s.Humidity != 48 {
		t.Errorf("aliasing input pointer: Humidity changed to %v", fval(s.Humidity))
	}
	if s.SensorBattery == nil || *s.SensorBattery != 92 {
		t.Errorf("aliasing input pointer: SensorBattery changed to %v", fval(s.SensorBattery))
	}

	// EffectiveName falls back to DeviceSerial when UnitName is empty.
	if got := none.EffectiveName(); got != "" {
		t.Errorf("EffectiveName with no name or serial, got %q", got)
	}
	if got := (&UnitState{DeviceSerial: "SERIAL006"}).EffectiveName(); got != "SERIAL006" {
		t.Errorf("EffectiveName must fall back to DeviceSerial, got %q", got)
	}
	if got := (&UnitState{DeviceSerial: "SERIAL006", UnitName: "Kitchen"}).EffectiveName(); got != "Kitchen" {
		t.Errorf("EffectiveName must prefer UnitName, got %q", got)
	}
}

func TestApplyDeviceStatusAndModeDerivation(t *testing.T) {
	u := &UnitState{DeviceSerial: "SERIAL001", Power: iptr(1), OperationMode: "heat"}
	u.ApplyDeviceStatus(DeviceStatusUpdate{DeviceSerial: "SERIAL001", Status: "connected"})
	if !u.Connected {
		t.Errorf("Connected must be true when status == \"connected\"")
	}
	u.ApplyDeviceStatus(DeviceStatusUpdate{DeviceSerial: "SERIAL001", Status: "disconnected"})
	if u.Connected {
		t.Errorf("Connected must be false when status != \"connected\"")
	}
	// Status must be an exact match: other values mean disconnected.
	u.ApplyDeviceStatus(DeviceStatusUpdate{DeviceSerial: "SERIAL001", Status: "idle"})
	if u.Connected {
		t.Errorf("Connected must be false for unknown status value")
	}

	if got := u.Mode(); got != "heat" {
		t.Errorf("Mode() with power=1 must return operationMode, got %q", got)
	}
	off := &UnitState{Power: iptr(0), OperationMode: "heat"}
	if got := off.Mode(); got != "off" {
		t.Errorf("Mode() with power=0 must return \"off\", got %q", got)
	}
	// Power nil: unknown -> operationMode passthrough (may be "").
	if got := (&UnitState{OperationMode: "cool"}).Mode(); got != "cool" {
		t.Errorf("Mode() with nil power must return operationMode, got %q", got)
	}
	if got := (&UnitState{}).Mode(); got != "" {
		t.Errorf("Mode() with unknown state must be empty, got %q", got)
	}
}

func TestRunStatePrecedence(t *testing.T) {
	one := 1
	zero := 0
	cases := []struct {
		name  string
		dc    DisplayConfig
		power *int
		want  string
	}{
		{"defrost beats hotAdjust and standby", DisplayConfig{Defrost: true, HotAdjust: true, Standby: true}, &one, "defrost"},
		{"defrost beats off", DisplayConfig{Defrost: true}, &zero, "defrost"},
		{"hotAdjust beats standby", DisplayConfig{HotAdjust: true, Standby: true}, &one, "hotAdjust"},
		{"hotAdjust beats off", DisplayConfig{HotAdjust: true}, &zero, "hotAdjust"},
		{"standby beats off", DisplayConfig{Standby: true}, &zero, "standby"},
		{"standby alone while on", DisplayConfig{Standby: true}, &one, "standby"},
		{"off when power is zero and no flags", DisplayConfig{}, &zero, "off"},
		{"normal when power is one and no flags", DisplayConfig{}, &one, "normal"},
		{"normal when power nil and no flags", DisplayConfig{}, nil, "normal"},
		{"defrost alone while on", DisplayConfig{Defrost: true}, &one, "defrost"},
		{"hotAdjust alone while off", DisplayConfig{HotAdjust: true}, &zero, "hotAdjust"},
		{"filter flag does not affect run state", DisplayConfig{Filter: true}, &one, "normal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &UnitState{Power: tc.power, DisplayConfig: tc.dc}
			if got := u.RunState(); got != tc.want {
				t.Errorf("RunState() = %q, want %q (power=%v dc=%+v)", got, tc.want, tc.power, tc.dc)
			}
		})
	}
}

func TestCloneAndSortUnitsDeterministic(t *testing.T) {
	base := UnitState{
		DeviceSerial:  "SERIAL001",
		ZoneID:        "zone-1",
		UnitName:      "Living Room",
		RoomTemp:      f64ptr(21.5),
		SensorTemp:    f64ptr(21.2),
		Humidity:      f64ptr(47),
		SPHeat:        f64ptr(20.0),
		SPCool:        f64ptr(24.5),
		Power:         iptr(1),
		OperationMode: "heat",
		FanSpeed:      "auto",
		AirDirection:  "swing",
		RSSI:          f64ptr(-54),
		RouterRSSI:    f64ptr(-58),
		SensorBattery: f64ptr(92),
		Connected:     true,
		HasSensor:     true,
		DisplayConfig: DisplayConfig{Standby: true, Filter: true},
		UpdatedAt:     time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC),
	}

	c := base.Clone()

	// Every field must be copied (including all pointer fields by value).
	if c.DeviceSerial != "SERIAL001" || c.ZoneID != "zone-1" || c.UnitName != "Living Room" {
		t.Errorf("Clone lost identity fields: %+v", c)
	}
	if c.RoomTemp == nil || *c.RoomTemp != 21.5 {
		t.Errorf("Clone lost RoomTemp, got %v", c.RoomTemp)
	}
	if c.SensorTemp == nil || *c.SensorTemp != 21.2 {
		t.Errorf("Clone lost SensorTemp, got %v", c.SensorTemp)
	}
	if c.Humidity == nil || *c.Humidity != 47 {
		t.Errorf("Clone lost Humidity, got %v", c.Humidity)
	}
	if c.SPHeat == nil || *c.SPHeat != 20.0 {
		t.Errorf("Clone lost SPHeat, got %v", c.SPHeat)
	}
	if c.SPCool == nil || *c.SPCool != 24.5 {
		t.Errorf("Clone lost SPCool, got %v", c.SPCool)
	}
	if c.Power == nil || *c.Power != 1 {
		t.Errorf("Clone lost Power, got %v", c.Power)
	}
	if c.OperationMode != "heat" || c.FanSpeed != "auto" || c.AirDirection != "swing" {
		t.Errorf("Clone lost string fields: %+v", c)
	}
	if c.RSSI == nil || *c.RSSI != -54 {
		t.Errorf("Clone lost RSSI, got %v", c.RSSI)
	}
	if c.RouterRSSI == nil || *c.RouterRSSI != -58 {
		t.Errorf("Clone lost RouterRSSI, got %v", c.RouterRSSI)
	}
	if c.SensorBattery == nil || *c.SensorBattery != 92 {
		t.Errorf("Clone lost SensorBattery, got %v", c.SensorBattery)
	}
	if c.Connected != true || c.HasSensor != true {
		t.Errorf("Clone lost boolean fields: %+v", c)
	}
	if c.DisplayConfig != base.DisplayConfig {
		t.Errorf("Clone lost DisplayConfig, got %+v", c.DisplayConfig)
	}
	if !c.UpdatedAt.Equal(base.UpdatedAt) {
		t.Errorf("Clone lost UpdatedAt, got %v", c.UpdatedAt)
	}

	// Clone must deep-copy pointers: no shared backing memory in either direction.
	if c.RoomTemp != nil && c.RoomTemp == base.RoomTemp {
		t.Error("Clone shares RoomTemp pointer with original")
	}
	if c.Power != nil && c.Power == base.Power {
		t.Error("Clone shares Power pointer with original")
	}
	*base.RoomTemp = 0
	*base.SensorTemp = 0
	*base.Humidity = 0
	*base.SPHeat = 0
	*base.SPCool = 0
	*base.Power = 0
	*base.RSSI = 0
	*base.RouterRSSI = 0
	*base.SensorBattery = 0
	if c.RoomTemp == nil || *c.RoomTemp != 21.5 {
		t.Errorf("clone aliases original RoomTemp, got %v", c.RoomTemp)
	}
	if c.SensorTemp == nil || *c.SensorTemp != 21.2 {
		t.Errorf("clone aliases original SensorTemp, got %v", c.SensorTemp)
	}
	if c.Humidity == nil || *c.Humidity != 47 {
		t.Errorf("clone aliases original Humidity, got %v", c.Humidity)
	}
	if c.SPHeat == nil || *c.SPHeat != 20.0 {
		t.Errorf("clone aliases original SPHeat, got %v", c.SPHeat)
	}
	if c.SPCool == nil || *c.SPCool != 24.5 {
		t.Errorf("clone aliases original SPCool, got %v", c.SPCool)
	}
	if c.Power == nil || *c.Power != 1 {
		t.Errorf("clone aliases original Power, got %v", c.Power)
	}
	if c.RSSI == nil || *c.RSSI != -54 {
		t.Errorf("clone aliases original RSSI, got %v", c.RSSI)
	}
	if c.RouterRSSI == nil || *c.RouterRSSI != -58 {
		t.Errorf("clone aliases original RouterRSSI, got %v", c.RouterRSSI)
	}
	if c.SensorBattery == nil || *c.SensorBattery != 92 {
		t.Errorf("clone aliases original SensorBattery, got %v", c.SensorBattery)
	}
	// Mutations to the clone must not leak back into the original.
	if c.RoomTemp != nil {
		*c.RoomTemp = 123
	}
	if base.RoomTemp == nil || *base.RoomTemp != 0 {
		t.Errorf("mutating clone leaked into original RoomTemp, got %v", fval(base.RoomTemp))
	}

	// SortUnits: deterministic order by EffectiveName, then DeviceSerial.
	units := []UnitState{
		{DeviceSerial: "S3", UnitName: "Bedroom"},
		{DeviceSerial: "S1", UnitName: "Kitchen"},
		{DeviceSerial: "S2"},                      // no UnitName -> EffectiveName falls back to "S2"
		{DeviceSerial: "S9", UnitName: "Kitchen"}, // name tie resolved by serial
	}
	SortUnits(units)
	wantSerials := []string{"S3", "S1", "S9", "S2"} // Bedroom < Kitchen < Kitchen < "S2"
	if len(units) != len(wantSerials) {
		t.Fatalf("SortUnits changed slice length: got %d", len(units))
	}
	for i, want := range wantSerials {
		if units[i].DeviceSerial != want {
			t.Errorf("SortUnits[%d].DeviceSerial = %q, want %q (order: %v)",
				i, units[i].DeviceSerial, want, serialsOf(units))
		}
	}
	// Determinism: the exact same input in reverse must sort to the same order.
	reversed := make([]UnitState, len(units))
	for i, u := range units {
		reversed[len(units)-1-i] = u
	}
	SortUnits(reversed)
	if got := serialsOf(reversed); len(got) != len(wantSerials) {
		t.Fatalf("reverse sort changed slice length: got %d", len(got))
	} else {
		for i := range got {
			if got[i] != wantSerials[i] {
				t.Errorf("SortUnits not deterministic: reverse order = %v, want %v", got, wantSerials)
			}
		}
	}
	// Empty and single-element slices must be no-ops without panic.
	SortUnits(nil)
	SortUnits([]UnitState{{DeviceSerial: "S1"}})
}

func serialsOf(units []UnitState) []string {
	out := make([]string, len(units))
	for i, u := range units {
		out[i] = u.DeviceSerial
	}
	return out
}
