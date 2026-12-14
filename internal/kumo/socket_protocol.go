package kumo

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// SplitFrames splits a payload by the FrameSeparator, ignoring empty segments.
func SplitFrames(payload string) []string {
	if payload == "" {
		return nil
	}
	parts := strings.Split(payload, FrameSeparator)
	var filtered []string
	for _, p := range parts {
		if p != "" {
			filtered = append(filtered, p)
		}
	}
	return filtered
}

// EncodeFrames joins frames with the FrameSeparator.
func EncodeFrames(frames []string) string {
	if len(frames) == 0 {
		return ""
	}
	return strings.Join(frames, FrameSeparator)
}

// ParseOpenPacket parses an Engine.IO handshake packet (starts with '0').
func ParseOpenPacket(packet string) (OpenPacket, error) {
	if len(packet) == 0 || packet[0] != '0' {
		return OpenPacket{}, errors.New("packet must start with '0'")
	}

	var op OpenPacket
	if err := json.Unmarshal([]byte(packet[1:]), &op); err != nil {
		return OpenPacket{}, fmt.Errorf("invalid JSON in open packet: %w", err)
	}

	if op.SID == "" {
		return OpenPacket{}, errors.New("missing sid in open packet")
	}

	return op, nil
}

// ParseEventPacket parses a Socket.IO event packet (starts with '42').
func ParseEventPacket(packet string, now time.Time) (SocketEvent, bool, error) {
	if !strings.HasPrefix(packet, "42") {
		return SocketEvent{}, false, nil
	}

	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(packet[2:]), &raw); err != nil {
		return SocketEvent{}, false, fmt.Errorf("invalid JSON in event packet: %w", err)
	}

	if len(raw) < 2 {
		return SocketEvent{}, false, errors.New("event packet must contain at least event kind and payload")
	}

	var kindStr string
	if err := json.Unmarshal(raw[0], &kindStr); err != nil {
		return SocketEvent{}, false, fmt.Errorf("event kind must be a string: %w", err)
	}

	kind := EventKind(kindStr)
	payload := raw[1]

	switch kind {
	case EventDeviceUpdate:
		var du domain.DeviceUpdate
		if err := json.Unmarshal(payload, &du); err != nil {
			return SocketEvent{}, false, err
		}
		if du.DeviceSerial == "" {
			return SocketEvent{}, false, errors.New("missing deviceSerial in device_update")
		}
		du.UpdatedAt = now
		return SocketEvent{Kind: kind, DeviceUpdate: &du}, true, nil

	case EventAdapterUpdate:
		var au domain.AdapterUpdate
		if err := json.Unmarshal(payload, &au); err != nil {
			return SocketEvent{}, false, err
		}
		if au.DeviceSerial == "" {
			return SocketEvent{}, false, errors.New("missing deviceSerial in adapter_update")
		}
		au.UpdatedAt = now
		return SocketEvent{Kind: kind, AdapterUpdate: &au}, true, nil

	case EventSensorUpdate:
		var su domain.SensorUpdate
		if err := json.Unmarshal(payload, &su); err != nil {
			return SocketEvent{}, false, err
		}
		if su.DeviceSerial == "" {
			return SocketEvent{}, false, errors.New("missing deviceSerial in sensor_update")
		}
		su.UpdatedAt = now
		return SocketEvent{Kind: kind, SensorUpdate: &su}, true, nil

	case EventDeviceStatus:
		if len(raw) == 3 {
			var serial, status string
			if err := json.Unmarshal(raw[1], &serial); err != nil {
				return SocketEvent{}, false, errors.New("invalid serial in device_status_v2 array")
			}
			if err := json.Unmarshal(raw[2], &status); err != nil {
				return SocketEvent{}, false, errors.New("invalid status in device_status_v2 array")
			}
			if serial == "" {
				return SocketEvent{}, false, errors.New("missing deviceSerial in device_status_v2 array")
			}
			return SocketEvent{
				Kind: kind,
				DeviceStatus: &domain.DeviceStatusUpdate{
					DeviceSerial: serial,
					Status:       status,
					UpdatedAt:    now,
				},
			}, true, nil
		}

		var ds domain.DeviceStatusUpdate
		if err := json.Unmarshal(payload, &ds); err != nil {
			return SocketEvent{}, false, err
		}
		if ds.DeviceSerial == "" {
			return SocketEvent{}, false, errors.New("missing deviceSerial in device_status_v2")
		}
		ds.UpdatedAt = now
		return SocketEvent{Kind: kind, DeviceStatus: &ds}, true, nil
	}

	return SocketEvent{}, false, nil
}

// EncodeSubscribeUser encodes a user subscription frame.
func EncodeSubscribeUser(userID string) (string, error) {
	return encodeEvent("subscribe", "", userID)
}

// EncodeSubscribeDevice encodes a device subscription frame.
func EncodeSubscribeDevice(serial string) (string, error) {
	return encodeEvent("subscribe", serial)
}

// EncodeDeviceStatusRequest encodes a device status request frame.
func EncodeDeviceStatusRequest(serial string) (string, error) {
	return encodeEvent("device_status_v2", serial)
}

// EncodeForceAdapterRequest encodes a force adapter request frame.
func EncodeForceAdapterRequest(serial string) (string, error) {
	return encodeEvent("force_adapter_request", serial, "iuStatus")
}

func encodeEvent(event string, args ...any) (string, error) {
	packet := []any{event}
	packet = append(packet, args...)
	data, err := json.Marshal(packet)
	if err != nil {
		return "", err
	}
	return "42" + string(data), nil
}
