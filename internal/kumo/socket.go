package kumo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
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

type SocketClient struct {
	cfg SocketConfig
}

func NewSocketClient(cfg SocketConfig) (*SocketClient, error) {
	if cfg.SocketURL == "" {
		return nil, errors.New("SocketURL is required")
	}
	cfg.SocketURL = strings.TrimRight(cfg.SocketURL, "/")
	if cfg.Tokens == nil {
		return nil, errors.New("Tokens provider is required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &SocketClient{cfg: cfg}, nil
}

func readAndDrain(resp *http.Response) ([]byte, error) {
	defer func() {
		io.CopyN(io.Discard, resp.Body, MaxResponseBodyBytes)
		resp.Body.Close()
	}()
	return io.ReadAll(io.LimitReader(resp.Body, MaxResponseBodyBytes))
}

func (s *SocketClient) doPost(ctx context.Context, token, targetURL, body string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewBufferString(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "text/plain;charset=UTF-8")

	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		readAndDrain(resp)
		_, refreshErr := s.cfg.Tokens.InvalidateAndRefresh(ctx, token)
		if refreshErr != nil {
			s.cfg.Logger.Error("failed to refresh token after POST rejection", "error", RedactSecrets(refreshErr.Error(), token))
		}
		return ErrSocketAuthRejected
	}

	if resp.StatusCode != http.StatusOK {
		status := resp.StatusCode
		readAndDrain(resp)
		return fmt.Errorf("POST failed with status %d", status)
	}

	readAndDrain(resp)
	return nil
}

type SocketSession struct {
	client         *SocketClient
	sid            string
	open           OpenPacket
	bufferedEvents []string

	postMu sync.Mutex
}

func (s *SocketSession) SID() string {
	return s.sid
}

func (s *SocketSession) Run(ctx context.Context, onEvent func(SocketEvent)) error {
	// 1. Deliver buffered events
	for _, pkt := range s.bufferedEvents {
		ev, handled, err := ParseEventPacket(pkt, s.client.cfg.Now())
		if err != nil {
			s.client.cfg.Logger.Warn("malformed buffered event JSON", "error", err)
			continue
		}
		if handled && onEvent != nil {
			onEvent(ev)
		}
	}

	// Calculate polling timeout
	timeout := time.Duration(s.open.PingIntervalMs+s.open.PingTimeoutMs+10000) * time.Millisecond
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	if timeout > 120*time.Second {
		timeout = 120 * time.Second
	}

	for {
		// Use a context with timeout for the poll request
		pollCtx, cancel := context.WithTimeout(ctx, timeout)

		token, err := s.client.cfg.Tokens.AccessToken(pollCtx)
		if err != nil {
			cancel()
			return fmt.Errorf("failed to get access token for poll: %w", err)
		}

		pollURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling&sid=%s", s.client.cfg.SocketURL, url.QueryEscape(s.sid))
		req, err := http.NewRequestWithContext(pollCtx, http.MethodGet, pollURL, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := s.client.cfg.HTTPClient.Do(req)
		if err != nil {
			cancel()
			if errors.Is(err, context.Canceled) {
				return ctx.Err()
			}
			return fmt.Errorf("poll request failed: %w", err)
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			readAndDrain(resp)
			cancel()
			_, refreshErr := s.client.cfg.Tokens.InvalidateAndRefresh(ctx, token)
			if refreshErr != nil {
				s.client.cfg.Logger.Error("failed to refresh token after poll rejection", "error", RedactSecrets(refreshErr.Error(), token))
			}
			return ErrSocketAuthRejected
		}

		if resp.StatusCode != http.StatusOK {
			readAndDrain(resp)
			cancel()
			return fmt.Errorf("poll failed with status %d", resp.StatusCode)
		}

		bodyBytes, err := readAndDrain(resp)
		cancel()
		if err != nil {
			return err
		}
		body := string(bodyBytes)

		frames := SplitFrames(body)
		for _, pkt := range frames {
			if pkt == "2" {
				// EIO ping -> immediate POST "3"
				s.postMu.Lock()
				pongURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling&sid=%s", s.client.cfg.SocketURL, url.QueryEscape(s.sid))

				// Derive bounded context for the pong POST to avoid wedging the session
				pongCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := s.client.doPost(pongCtx, token, pongURL, "3")
				cancel()

				if err != nil {
					if errors.Is(err, ErrSocketAuthRejected) {
						s.postMu.Unlock()
						return ErrSocketAuthRejected
					}
					if ctx.Err() != nil {
						s.postMu.Unlock()
						return ctx.Err()
					}
					s.client.cfg.Logger.Warn("failed to send pong", "error", RedactSecrets(err.Error(), token))
				}
				s.postMu.Unlock()
			} else if pkt == "1" || strings.HasPrefix(pkt, "41") {
				return ErrSocketDisconnected
			} else if strings.HasPrefix(pkt, "44") {
				_, refreshErr := s.client.cfg.Tokens.InvalidateAndRefresh(ctx, token)
				if refreshErr != nil {
					s.client.cfg.Logger.Error("failed to refresh token on 44 packet", "error", RedactSecrets(refreshErr.Error(), token))
				}
				return ErrSocketAuthRejected
			} else if strings.HasPrefix(pkt, "42") {
				ev, handled, err := ParseEventPacket(pkt, s.client.cfg.Now())
				if err != nil {
					s.client.cfg.Logger.Warn("malformed event JSON", "error", RedactSecrets(err.Error(), token), "packet", RedactSecrets(pkt, token))
					continue
				}
				if handled && onEvent != nil {
					onEvent(ev)
				}
			}
		}
	}
}

func (s *SocketSession) ForceAdapterRequest(ctx context.Context, serials []string) error {
	if len(serials) == 0 {
		return nil
	}

	var frames []string
	for _, serial := range serials {
		f, err := EncodeForceAdapterRequest(serial)
		if err != nil {
			return err
		}
		frames = append(frames, f)
	}

	token, err := s.client.cfg.Tokens.AccessToken(ctx)
	if err != nil {
		return err
	}

	s.postMu.Lock()
	defer s.postMu.Unlock()

	body := EncodeFrames(frames)
	postURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling&sid=%s", s.client.cfg.SocketURL, url.QueryEscape(s.sid))
	err = s.client.doPost(ctx, token, postURL, body)
	if err != nil {
		return err
	}
	return nil
}

func (s *SocketClient) Connect(ctx context.Context, userID string, serials []string) (*SocketSession, error) {
	token, err := s.cfg.Tokens.AccessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get access token: %w", err)
	}

	// 1. Handshake: GET /socket.io/?EIO=4&transport=polling
	handshakeURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling", s.cfg.SocketURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, handshakeURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		readAndDrain(resp)
		_, refreshErr := s.cfg.Tokens.InvalidateAndRefresh(ctx, token)
		if refreshErr != nil {
			s.cfg.Logger.Error("failed to refresh token after handshake rejection", "error", RedactSecrets(refreshErr.Error(), token))
		}
		return nil, ErrSocketAuthRejected
	}

	if resp.StatusCode != http.StatusOK {
		readAndDrain(resp)
		return nil, fmt.Errorf("handshake failed with status %d", resp.StatusCode)
	}

	bodyBytes, err := readAndDrain(resp)
	if err != nil {
		return nil, err
	}

	open, err := ParseOpenPacket(string(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to parse open packet: %w", err)
	}

	session := &SocketSession{
		client: s,
		sid:    open.SID,
		open:   open,
	}

	// 2. Namespace Connect: POST 40
	connectURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling&sid=%s", s.cfg.SocketURL, url.QueryEscape(open.SID))
	err = s.doPost(ctx, token, connectURL, "40")
	if err != nil {
		return nil, err
	}

	// Now we must poll until we see "40" or an error.
	// This part is slightly tricky as the spec says "GET poll with sid={sid}".
	var bufferedEvents []string
	for {
		pollURL := fmt.Sprintf("%s/socket.io/?EIO=4&transport=polling&sid=%s", s.cfg.SocketURL, url.QueryEscape(open.SID))
		pollReq, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			return nil, err
		}
		pollReq.Header.Set("Authorization", "Bearer "+token)

		pollResp, err := s.cfg.HTTPClient.Do(pollReq)
		if err != nil {
			return nil, err
		}

		if pollResp.StatusCode == http.StatusUnauthorized || pollResp.StatusCode == http.StatusForbidden {
			readAndDrain(pollResp)
			_, refreshErr := s.cfg.Tokens.InvalidateAndRefresh(ctx, token)
			if refreshErr != nil {
				s.cfg.Logger.Error("failed to refresh token during connect polling", "error", RedactSecrets(refreshErr.Error(), token))
			}
			return nil, ErrSocketAuthRejected
		}

		if pollResp.StatusCode != http.StatusOK {
			readAndDrain(pollResp)
			return nil, fmt.Errorf("connect poll failed with status %d", pollResp.StatusCode)
		}

		bodyBytes, err := readAndDrain(pollResp)
		if err != nil {
			return nil, err
		}
		frames := SplitFrames(string(bodyBytes))

		hasPong := false
		connected := false
		for _, f := range frames {
			if f == "2" {
				hasPong = true
			} else if f == "1" || strings.HasPrefix(f, "41") {
				return nil, ErrSocketDisconnected
			} else if strings.HasPrefix(f, "44") {
				_, refreshErr := s.cfg.Tokens.InvalidateAndRefresh(ctx, token)
				if refreshErr != nil {
					s.cfg.Logger.Error("failed to refresh token on 44 connect_error", "error", RedactSecrets(refreshErr.Error(), token))
				}
				return nil, ErrSocketAuthRejected
			} else if strings.HasPrefix(f, "40") {
				connected = true
			} else if connected && strings.HasPrefix(f, "42") {
				bufferedEvents = append(bufferedEvents, f)
			}
		}

		if hasPong {
			err = s.doPost(ctx, token, connectURL, "3")
			if err != nil {
				return nil, err
			}
		}

		if connected {
			break
		}
	}

	// 3. Initial Subscriptions & Nudge
	var frames []string
	if userID != "" {
		f, err := EncodeSubscribeUser(userID)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
	}
	for _, serial := range serials {
		f, err := EncodeSubscribeDevice(serial)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
		f, err = EncodeDeviceStatusRequest(serial)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
		f, err = EncodeForceAdapterRequest(serial)
		if err != nil {
			return nil, err
		}
		frames = append(frames, f)
	}

	if len(frames) > 0 {
		subBody := EncodeFrames(frames)
		err = s.doPost(ctx, token, connectURL, subBody)
		if err != nil {
			return nil, err
		}
	}

	// Store buffered events in session for Run()
	session.bufferedEvents = bufferedEvents

	return session, nil
}
