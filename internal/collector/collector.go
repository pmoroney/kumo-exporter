package collector

import (
	"context"
	"log/slog"
	"sync"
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

type Collector struct {
	mu sync.RWMutex

	ready            bool
	userID           string
	units            map[string]domain.UnitState
	lastDeviceUpdate time.Time
	activeSession    SocketSession

	cfg        Config
	rest       RESTClient
	dialSocket SocketDialFunc
}

func New(rest RESTClient, dialSocket SocketDialFunc, cfg Config) (*Collector, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}

	return &Collector{
		units:      make(map[string]domain.UnitState),
		cfg:        cfg,
		rest:       rest,
		dialSocket: dialSocket,
	}, nil
}

func (c *Collector) Snapshot() domain.Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()

	units := make([]domain.UnitState, 0, len(c.units))
	for _, u := range c.units {
		units = append(units, u.Clone())
	}
	domain.SortUnits(units)

	return domain.Snapshot{
		Ready: c.ready,
		Units: units,
	}
}

func (c *Collector) Run(ctx context.Context) error {
	// 1. Bootstrap
	if err := c.bootstrap(ctx); err != nil {
		return err
	}

	var wg sync.WaitGroup

	// 2. Socket Loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runSocketLoop(ctx)
	}()

	// 3. Tick Loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runTickLoop(ctx)
	}()

	wg.Wait()
	return nil
}

func (c *Collector) bootstrap(ctx context.Context) error {
	backoff := c.cfg.InitialBackoff
	if backoff == 0 {
		backoff = DefaultInitialBackoff
	}
	maxBackoff := c.cfg.MaxBackoff
	if maxBackoff == 0 {
		maxBackoff = DefaultMaxBackoff
	}

	for {
		res, err := c.rest.FetchAll(ctx)
		if c.cfg.Logger != nil {
			c.cfg.Logger.Debug("bootstrap FetchAll call", "err", err)
		}
		if err == nil {
			c.mu.Lock()
			c.userID = res.UserID
			c.units = make(map[string]domain.UnitState)
			for _, u := range res.Units {
				c.units[u.DeviceSerial] = u.Clone()
			}
			c.lastDeviceUpdate = c.cfg.Now()
			c.ready = true
			c.mu.Unlock()
			return nil
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if c.cfg.Logger != nil {
			c.cfg.Logger.Warn("bootstrap failed, retrying", "error", err, "backoff", backoff)
		}

		if err := c.cfg.Sleep(ctx, backoff); err != nil {
			return err
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (c *Collector) runSocketLoop(ctx context.Context) {
	backoff := c.cfg.InitialBackoff
	if backoff == 0 {
		backoff = DefaultInitialBackoff
	}
	maxBackoff := c.cfg.MaxBackoff
	if maxBackoff == 0 {
		maxBackoff = DefaultMaxBackoff
	}

	for {
		c.mu.RLock()
		userID := c.userID
		serials := make([]string, 0, len(c.units))
		for s := range c.units {
			serials = append(serials, s)
		}
		c.mu.RUnlock()

		session, err := c.dialSocket(ctx, userID, serials)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if c.cfg.Logger != nil {
				c.cfg.Logger.Warn("socket dial failed", "error", err, "backoff", backoff)
			}
			if err := c.cfg.Sleep(ctx, backoff); err != nil {
				return
			}
			backoff = growBackoff(backoff, maxBackoff)
			continue
		}

		c.mu.Lock()
		c.activeSession = session
		c.mu.Unlock()

		// Run session. This should block until disconnect or context cancel.
		startTime := c.cfg.Now()
		var deliveredEvent bool
		_ = session.Run(ctx, func(ev kumo.SocketEvent) {
			deliveredEvent = true
			c.handleEvent(ev)
		})

		c.mu.Lock()
		c.activeSession = nil
		c.mu.Unlock()

		if ctx.Err() != nil {
			return
		}

		// Backoff logic: reset if session was productive (delivered at least one event or lasted >= InitialBackoff)
		duration := c.cfg.Now().Sub(startTime)
		initialBackoff := c.cfg.InitialBackoff
		if initialBackoff == 0 {
			initialBackoff = DefaultInitialBackoff
		}

		if deliveredEvent || duration >= initialBackoff {
			backoff = initialBackoff
		}

		if err := c.cfg.Sleep(ctx, backoff); err != nil {
			return
		}
		backoff = growBackoff(backoff, maxBackoff)
	}
}

func growBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	return next
}

func (c *Collector) runTickLoop(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.RefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.tick(ctx)
		}
	}
}

func (c *Collector) tick(ctx context.Context) {
	c.mu.Lock()
	session := c.activeSession
	lastUpdate := c.lastDeviceUpdate
	connectedSerials := make([]string, 0)
	for s, u := range c.units {
		if u.Connected {
			connectedSerials = append(connectedSerials, s)
		}
	}
	c.mu.Unlock()

	if session != nil {
		if err := session.ForceAdapterRequest(ctx, connectedSerials); err != nil {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Error("ForceAdapterRequest failed", "error", err)
			}
		}
	}

	// REST Fallback: session is nil OR stale
	isStale := c.cfg.Now().Sub(lastUpdate) >= time.Duration(StaleMultiplier)*c.cfg.RefreshInterval
	if session == nil || isStale {
		res, err := c.rest.FetchAll(ctx)
		if err != nil {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Error("REST fallback failed", "error", err)
			}
			return
		}

		c.mu.Lock()
		for _, u := range res.Units {
			existing, ok := c.units[u.DeviceSerial]
			if !ok {
				// New unit discovered via REST
				c.units[u.DeviceSerial] = u.Clone()
			} else {
				updated := existing.Clone()
				updated.ApplyDeviceUpdate(unitToUpdate(u))
				c.units[u.DeviceSerial] = updated
			}
		}
		c.mu.Unlock()
	}
}

func (c *Collector) handleEvent(ev kumo.SocketEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch ev.Kind {
	case kumo.EventDeviceUpdate:
		if ev.DeviceUpdate == nil {
			return
		}
		u, ok := c.units[ev.DeviceUpdate.DeviceSerial]
		if ok {
			updated := u.Clone()
			updated.ApplyDeviceUpdate(*ev.DeviceUpdate)
			c.units[u.DeviceSerial] = updated
			c.lastDeviceUpdate = c.cfg.Now()
		}
	case kumo.EventAdapterUpdate:
		if ev.AdapterUpdate == nil {
			return
		}
		u, ok := c.units[ev.AdapterUpdate.DeviceSerial]
		if ok {
			updated := u.Clone()
			updated.ApplyAdapterUpdate(*ev.AdapterUpdate)
			c.units[u.DeviceSerial] = updated
		}
	case kumo.EventSensorUpdate:
		if ev.SensorUpdate == nil {
			return
		}
		u, ok := c.units[ev.SensorUpdate.DeviceSerial]
		if ok {
			updated := u.Clone()
			updated.ApplySensorUpdate(*ev.SensorUpdate)
			c.units[u.DeviceSerial] = updated
		}
	case kumo.EventDeviceStatus:
		if ev.DeviceStatus == nil {
			return
		}
		u, ok := c.units[ev.DeviceStatus.DeviceSerial]
		if ok {
			updated := u.Clone()
			updated.ApplyDeviceStatus(*ev.DeviceStatus)
			c.units[u.DeviceSerial] = updated
		}
	}
}

func unitToUpdate(u domain.UnitState) domain.DeviceUpdate {
	// Extract DisplayConfigPatch from DisplayConfig
	patch := domain.DisplayConfigPatch{
		Filter:    &u.DisplayConfig.Filter,
		Defrost:   &u.DisplayConfig.Defrost,
		HotAdjust: &u.DisplayConfig.HotAdjust,
		Standby:   &u.DisplayConfig.Standby,
	}

	// We must provide pointers for the fields in DeviceUpdate to be applied.
	// For strings, we have to be careful since they aren't pointers in UnitState.

	opMode := u.OperationMode
	fs := u.FanSpeed
	ad := u.AirDirection
	conn := u.Connected
	hasS := u.HasSensor

	return domain.DeviceUpdate{
		DeviceSerial:  u.DeviceSerial,
		ZoneID:        u.ZoneID,
		UnitName:      u.UnitName,
		RoomTemp:      u.RoomTemp,
		Humidity:      u.Humidity,
		SPHeat:        u.SPHeat,
		SPCool:        u.SPCool,
		Power:         u.Power,
		OperationMode: &opMode,
		FanSpeed:      &fs,
		AirDirection:  &ad,
		RSSI:          u.RSSI,
		Connected:     &conn,
		HasSensor:     &hasS,
		DisplayConfig: &patch,
		UpdatedAt:     u.UpdatedAt,
	}
}
