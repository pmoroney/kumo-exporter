package kumo

import (
	"reflect"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func TestSplitAndEncodeFrames(t *testing.T) {
	t.Run("splits multi-frame polling response", func(t *testing.T) {
		payload := "2" + FrameSeparator + `42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`
		got := SplitFrames(payload)
		want := []string{
			"2",
			`42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SplitFrames(%q) = %q, want %q", payload, got, want)
		}
	})

	t.Run("split ignores empty segments", func(t *testing.T) {
		got := SplitFrames(FrameSeparator + "abc" + FrameSeparator + FrameSeparator)
		want := []string{"abc"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SplitFrames(%q) = %q, want %q", FrameSeparator+"abc"+FrameSeparator+FrameSeparator, got, want)
		}
	})

	t.Run("split single frame without separator", func(t *testing.T) {
		got := SplitFrames("42[\"device_update\",{}]")
		want := []string{"42[\"device_update\",{}]"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SplitFrames = %q, want %q", got, want)
		}
	})

	t.Run("split empty payload", func(t *testing.T) {
		if got := SplitFrames(""); len(got) != 0 {
			t.Fatalf("SplitFrames(\"\") = %q, want empty", got)
		}
	})

	t.Run("split only separators", func(t *testing.T) {
		if got := SplitFrames(FrameSeparator + FrameSeparator); len(got) != 0 {
			t.Fatalf("SplitFrames = %q, want empty", got)
		}
	})

	t.Run("encode joins frames with separator", func(t *testing.T) {
		got := EncodeFrames([]string{
			"2",
			"3",
			`42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`,
		})
		want := "2" + FrameSeparator + "3" + FrameSeparator + `42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`
		if got != want {
			t.Fatalf("EncodeFrames = %q, want %q", got, want)
		}
	})

	t.Run("encode empty input", func(t *testing.T) {
		if got := EncodeFrames(nil); got != "" {
			t.Fatalf("EncodeFrames(nil) = %q, want empty", got)
		}
		if got := EncodeFrames([]string{}); got != "" {
			t.Fatalf("EncodeFrames([]) = %q, want empty", got)
		}
	})

	t.Run("round trip split then encode", func(t *testing.T) {
		payload := "2" + FrameSeparator + `42["sensor_update",{"deviceSerial":"SERIAL001","temperature":21.2}]` + FrameSeparator + "3"
		if got := EncodeFrames(SplitFrames(payload)); got != payload {
			t.Fatalf("EncodeFrames(SplitFrames(%q)) = %q", payload, got)
		}
	})
}

func TestParseOpenPacket(t *testing.T) {
	t.Run("parses valid handshake packet", func(t *testing.T) {
		packet := `0{"sid":"abc123sid","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`
		got, err := ParseOpenPacket(packet)
		if err != nil {
			t.Fatalf("ParseOpenPacket(%q) error = %v, want nil", packet, err)
		}
		want := OpenPacket{SID: "abc123sid", PingIntervalMs: 25000, PingTimeoutMs: 20000}
		if got != want {
			t.Fatalf("ParseOpenPacket = %+v, want %+v", got, want)
		}
	})

	t.Run("rejects malformed or empty-sid packets", func(t *testing.T) {
		bad := []string{
			`42{"sid":"abc123sid","pingInterval":25000,"pingTimeout":20000}`, // wrong prefix
			`1{"sid":"abc123sid","pingInterval":25000,"pingTimeout":20000}`,  // wrong prefix
			`0{not-json}`, // invalid JSON
			`0{}`,         // missing sid
			`0{"pingInterval":25000,"pingTimeout":20000}`, // missing sid
			`0{"sid":""}`, // empty sid
			"",            // empty packet
		}
		for _, packet := range bad {
			if _, err := ParseOpenPacket(packet); err == nil {
				t.Errorf("ParseOpenPacket(%q) = nil error, want error", packet)
			}
		}
	})
}

func TestEncodeSubscriptionAndNudgeFrames(t *testing.T) {
	encoders := []struct {
		name string
		call func() (string, error)
		want string
	}{
		{
			name: "subscribe user",
			call: func() (string, error) { return EncodeSubscribeUser("user-uuid-1234") },
			want: `42["subscribe","","user-uuid-1234"]`,
		},
		{
			name: "subscribe device",
			call: func() (string, error) { return EncodeSubscribeDevice("SERIAL001") },
			want: `42["subscribe","SERIAL001"]`,
		},
		{
			name: "device status request",
			call: func() (string, error) { return EncodeDeviceStatusRequest("SERIAL001") },
			want: `42["device_status_v2","SERIAL001"]`,
		},
		{
			name: "force adapter request",
			call: func() (string, error) { return EncodeForceAdapterRequest("SERIAL001") },
			want: `42["force_adapter_request","SERIAL001","iuStatus"]`,
		},
		{
			name: "json escaping of user id",
			call: func() (string, error) { return EncodeSubscribeUser(`we"ird\id`) },
			want: `42["subscribe","","we\"ird\\id"]`,
		},
	}
	for _, tc := range encoders {
		got, err := tc.call()
		if err != nil {
			t.Errorf("%s: error = %v, want nil", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestParseKnownSocketEvents(t *testing.T) {
	t.Run("device_update", func(t *testing.T) {
		packet := `42["device_update",{"deviceSerial":"SERIAL001","roomTemp":21.5,"humidity":47,"spHeat":20.0,"spCool":24.5,"power":1,"operationMode":"heat","fanSpeed":"auto","airDirection":"swing","rssi":-54,"connected":true,"displayConfig":{"filter":false,"defrost":false,"hotAdjust":false,"standby":false}}]`
		ev, ok, err := ParseEventPacket(packet, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if !ok {
			t.Fatalf("ParseEventPacket ok = false, want true")
		}
		if ev.Kind != EventDeviceUpdate {
			t.Errorf("ev.Kind = %q, want %q", ev.Kind, EventDeviceUpdate)
		}
		du := ev.DeviceUpdate
		if du == nil {
			t.Fatalf("ev.DeviceUpdate = nil, want decoded payload")
		}
		if ev.AdapterUpdate != nil || ev.SensorUpdate != nil || ev.DeviceStatus != nil {
			t.Errorf("unexpected payload set: %+v", ev)
		}
		if du.DeviceSerial != "SERIAL001" {
			t.Errorf("DeviceSerial = %q, want SERIAL001", du.DeviceSerial)
		}
		checkPtr(t, "RoomTemp", du.RoomTemp, 21.5)
		checkPtr(t, "Humidity", du.Humidity, 47)
		checkPtr(t, "SPHeat", du.SPHeat, 20.0)
		checkPtr(t, "SPCool", du.SPCool, 24.5)
		checkIntPtr(t, "Power", du.Power, 1)
		checkStrPtr(t, "OperationMode", du.OperationMode, "heat")
		checkStrPtr(t, "FanSpeed", du.FanSpeed, "auto")
		checkStrPtr(t, "AirDirection", du.AirDirection, "swing")
		checkPtr(t, "RSSI", du.RSSI, -54)
		if du.Connected == nil || !*du.Connected {
			t.Errorf("Connected = %v, want true", du.Connected)
		}
		if du.DisplayConfig == nil || du.DisplayConfig.Filter == nil || *du.DisplayConfig.Filter != false {
			t.Errorf("DisplayConfig.Filter = %v, want false", du.DisplayConfig)
		}
	})

	t.Run("adapter_update", func(t *testing.T) {
		packet := `42["adapter_update",{"deviceSerial":"SERIAL001","routerRssi":-58,"zoneName":"Living Room"}]`
		ev, ok, err := ParseEventPacket(packet, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if !ok {
			t.Fatalf("ParseEventPacket ok = false, want true")
		}
		if ev.Kind != EventAdapterUpdate {
			t.Errorf("ev.Kind = %q, want %q", ev.Kind, EventAdapterUpdate)
		}
		au := ev.AdapterUpdate
		if au == nil {
			t.Fatalf("ev.AdapterUpdate = nil, want decoded payload")
		}
		if au.DeviceSerial != "SERIAL001" {
			t.Errorf("DeviceSerial = %q, want SERIAL001", au.DeviceSerial)
		}
		checkPtr(t, "RouterRSSI", au.RouterRSSI, -58)
		if au.ZoneName != "Living Room" {
			t.Errorf("ZoneName = %q, want Living Room", au.ZoneName)
		}
	})

	t.Run("sensor_update", func(t *testing.T) {
		packet := `42["sensor_update",{"deviceSerial":"SERIAL001","temperature":21.2,"humidity":48,"battery":92}]`
		ev, ok, err := ParseEventPacket(packet, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if !ok {
			t.Fatalf("ParseEventPacket ok = false, want true")
		}
		if ev.Kind != EventSensorUpdate {
			t.Errorf("ev.Kind = %q, want %q", ev.Kind, EventSensorUpdate)
		}
		su := ev.SensorUpdate
		if su == nil {
			t.Fatalf("ev.SensorUpdate = nil, want decoded payload")
		}
		if su.DeviceSerial != "SERIAL001" {
			t.Errorf("DeviceSerial = %q, want SERIAL001", su.DeviceSerial)
		}
		checkPtr(t, "Temperature", su.Temperature, 21.2)
		checkPtr(t, "Humidity", su.Humidity, 48)
		checkPtr(t, "Battery", su.Battery, 92)
	})

	t.Run("device_status_v2 object payload", func(t *testing.T) {
		packet := `42["device_status_v2",{"deviceSerial":"SERIAL001","status":"connected"}]`
		ev, ok, err := ParseEventPacket(packet, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if !ok {
			t.Fatalf("ParseEventPacket ok = false, want true")
		}
		if ev.Kind != EventDeviceStatus {
			t.Errorf("ev.Kind = %q, want %q", ev.Kind, EventDeviceStatus)
		}
		ds := ev.DeviceStatus
		if ds == nil {
			t.Fatalf("ev.DeviceStatus = nil, want decoded payload")
		}
		if ds.DeviceSerial != "SERIAL001" {
			t.Errorf("DeviceSerial = %q, want SERIAL001", ds.DeviceSerial)
		}
		if ds.Status != "connected" {
			t.Errorf("Status = %q, want connected", ds.Status)
		}
	})

	t.Run("device_status_v2 3-element array payload", func(t *testing.T) {
		packet := `42["device_status_v2","SERIAL001","disconnected"]`
		ev, ok, err := ParseEventPacket(packet, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if !ok {
			t.Fatalf("ParseEventPacket ok = false, want true")
		}
		if ev.Kind != EventDeviceStatus {
			t.Errorf("ev.Kind = %q, want %q", ev.Kind, EventDeviceStatus)
		}
		ds := ev.DeviceStatus
		if ds == nil {
			t.Fatalf("ev.DeviceStatus = nil, want decoded payload")
		}
		if ds.DeviceSerial != "SERIAL001" {
			t.Errorf("DeviceSerial = %q, want SERIAL001", ds.DeviceSerial)
		}
		if ds.Status != "disconnected" {
			t.Errorf("Status = %q, want disconnected", ds.Status)
		}
	})
}

func TestParseUnknownAndMalformedEvents(t *testing.T) {
	t.Run("unknown event returns zero false nil", func(t *testing.T) {
		ev, ok, err := ParseEventPacket(`42["other_event",{}]`, testNow)
		if err != nil {
			t.Fatalf("ParseEventPacket error = %v, want nil", err)
		}
		if ok {
			t.Errorf("ParseEventPacket ok = true, want false")
		}
		if ev != (SocketEvent{}) {
			t.Errorf("ParseEventPacket = %+v, want zero SocketEvent", ev)
		}
	})

	t.Run("malformed JSON or missing deviceSerial returns error", func(t *testing.T) {
		bad := []string{
			`42["device_update",{"deviceSerial":`,                                 // truncated JSON
			`42["device_update",{"roomTemp":21.5}]`,                               // missing deviceSerial
			`42["sensor_update",{"temperature":21.2,"humidity":48,"battery":92}]`, // missing deviceSerial
			`42["adapter_update",{"routerRssi":-58,"zoneName":"z"}]`,              // missing deviceSerial
			`42["device_status_v2",{"status":"connected"}]`,                       // missing deviceSerial
		}
		for _, packet := range bad {
			if _, _, err := ParseEventPacket(packet, testNow); err == nil {
				t.Errorf("ParseEventPacket(%q) = nil error, want error", packet)
			}
		}
	})
}

func checkPtr(t *testing.T, field string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %v", field, got, want)
	}
}

func checkIntPtr(t *testing.T, field string, got *int, want int) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %v", field, got, want)
	}
}

func checkStrPtr(t *testing.T, field string, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %q", field, got, want)
	}
}
