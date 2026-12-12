package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
)

var (
	// ErrMissingCredentials is returned when neither persisted credentials, an
	// enrollment token, nor a pre-issued API key is configured.
	ErrMissingCredentials = errors.New("no stored credentials and neither --enroll-token nor --api-key was provided")
	// ErrNotConnected is returned when SendEventWaitACK is invoked while disconnected.
	ErrNotConnected = errors.New("not connected to server")
	// ErrNotRegistered is returned when attempting HTTP event delivery before registration.
	ErrNotRegistered = errors.New("agent not registered")
)

// CommandExecutor handles server-dispatched commands and returns a CommandResult.
type CommandExecutor func(ctx context.Context, cmd ServerCommand) CommandResult

// InventoryProvider supplies live modem snapshots for hello/inventory/telemetry/heartbeat frames.
type InventoryProvider func() []ModemSnapshot

// ReconnectHook is invoked whenever the agent establishes or re-establishes server connectivity.
type ReconnectHook func()

// ClientStats reports live transport connectivity and event counters.
type ClientStats struct {
	Connected    bool
	WSReconnects uint64
	EventsSent   uint64
	EventsFailed uint64
	UptimeSec    int64
}

// Client manages enrollment registration, outbound WebSocket connectivity, automatic HTTP fallback,
// command dispatch, and ACK-correlated event delivery.
type Client struct {
	cfg        *config.Config
	creds      *config.Credentials
	wsURL      string
	httpBase   string
	httpClient *http.Client
	dialer     *websocket.Dialer
	startedAt  time.Time
	logger     *slog.Logger

	hostname  string
	machineID string

	ipMu        sync.Mutex
	cachedIP    string
	ipExpiresAt time.Time

	inventoryFn InventoryProvider
	cmdExec     CommandExecutor
	onReconnect ReconnectHook

	connMu  sync.Mutex
	wsConn  *websocket.Conn
	writeMu sync.Mutex
	useHTTP bool

	ackMu      sync.Mutex
	ackWaiters map[string]chan EventAck

	asyncCh      chan any
	asyncRunning atomic.Bool

	connected    atomic.Bool
	wsReconnects atomic.Uint64
	eventsSent   atomic.Uint64
	eventsFailed atomic.Uint64
}

// NewClient initializes a transport Client from cfg and optional loaded credentials.
func NewClient(
	cfg *config.Config,
	creds *config.Credentials,
	inventoryFn InventoryProvider,
	cmdExec CommandExecutor,
	onReconnect ReconnectHook,
) (*Client, error) {
	serverURL := cfg.ServerURL
	if serverURL == "" && creds != nil {
		serverURL = creds.ServerURL
	}
	wsURL, httpBase, err := config.DeriveEndpoints(serverURL)
	if err != nil {
		return nil, err
	}
	if creds != nil {
		if creds.WSURL != "" {
			wsURL = creds.WSURL
		}
		if creds.HTTPBase != "" {
			httpBase = creds.HTTPBase
		}
	}

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.TLSInsecure, // #nosec G402 -- Explicit opt-in dev flag (--tls-insecure) for self-signed servers.
	}
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	baseTransport.TLSClientConfig = tlsCfg
	baseTransport.MaxIdleConnsPerHost = 4
	baseTransport.IdleConnTimeout = 90 * time.Second
	baseTransport.ForceAttemptHTTP2 = true

	httpClient := &http.Client{
		Timeout:   20 * time.Second,
		Transport: baseTransport,
	}
	dialer := &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 12 * time.Second,
		TLSClientConfig:  tlsCfg,
		WriteBufferPool:  &sync.Pool{},
	}

	host, _ := os.Hostname()
	return &Client{
		cfg:         cfg,
		creds:       creds,
		wsURL:       wsURL,
		httpBase:    httpBase,
		httpClient:  httpClient,
		dialer:      dialer,
		startedAt:   time.Now(),
		logger:      slog.Default().With("component", "transport"),
		hostname:    host,
		machineID:   config.MachineID(),
		inventoryFn: inventoryFn,
		cmdExec:     cmdExec,
		onReconnect: onReconnect,
		ackWaiters:  make(map[string]chan EventAck),
		asyncCh:     make(chan any, 128),
	}, nil
}

// Stats returns live connectivity and event delivery counters for observability endpoints.
func (c *Client) Stats() ClientStats {
	return ClientStats{
		Connected:    c.connected.Load(),
		WSReconnects: c.wsReconnects.Load(),
		EventsSent:   c.eventsSent.Load(),
		EventsFailed: c.eventsFailed.Load(),
		UptimeSec:    int64(time.Since(c.startedAt).Seconds()),
	}
}

func (c *Client) cachedLocalIP() string {
	now := time.Now()
	c.ipMu.Lock()
	defer c.ipMu.Unlock()
	if c.cachedIP != "" && now.Before(c.ipExpiresAt) {
		return c.cachedIP
	}
	c.cachedIP = config.LocalIP()
	c.ipExpiresAt = now.Add(60 * time.Second)
	return c.cachedIP
}

// HostInfo builds current host metadata for register/hello/inventory frames.
// Immutable fields (hostname, machine_id) are computed once; local_ip is TTL-cached.
func (c *Client) HostInfo() HostInfo {
	agentID := c.cfg.AgentID
	if c.creds != nil && c.creds.AgentID != "" {
		agentID = c.creds.AgentID
	}
	if agentID == "" {
		agentID = config.DefaultAgentID(c.hostname, c.machineID)
	}
	return HostInfo{
		AgentID:      agentID,
		Label:        c.cfg.Label,
		Hostname:     c.hostname,
		MachineID:    c.machineID,
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: config.Version,
		LocalIP:      c.cachedLocalIP(),
		UptimeSec:    int64(time.Since(c.startedAt).Seconds()),
	}
}

// EnsureRegistered verifies credentials exist or performs one-time enrollment via POST /api/agents/register.
func (c *Client) EnsureRegistered(ctx context.Context) (*config.Credentials, error) {
	if c.creds != nil && c.creds.AgentID != "" && c.creds.APIKey != "" {
		return c.creds, nil
	}
	if c.cfg.AgentID != "" && c.cfg.APIKey != "" {
		c.creds = &config.Credentials{
			AgentID:   c.cfg.AgentID,
			APIKey:    c.cfg.APIKey,
			ServerURL: c.cfg.ServerURL,
			WSURL:     c.wsURL,
			HTTPBase:  c.httpBase,
		}
		return c.creds, nil
	}
	if c.cfg.EnrollToken == "" {
		return nil, ErrMissingCredentials
	}

	host := c.HostInfo()
	reqBody := RegisterRequest{
		AgentID:      c.cfg.AgentID,
		Label:        c.cfg.Label,
		Hostname:     host.Hostname,
		MachineID:    host.MachineID,
		OS:           host.OS,
		Arch:         host.Arch,
		AgentVersion: host.AgentVersion,
		LocalIP:      host.LocalIP,
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal register request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpBase+"/register", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.EnrollToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("register request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read register response: %w", err)
	}
	var reg RegisterResponse
	_ = json.Unmarshal(respBytes, &reg)

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || !reg.OK || reg.APIKey == "" {
		detail := reg.Detail
		if detail == "" {
			detail = strings.TrimSpace(string(respBytes))
		}
		return nil, fmt.Errorf("agent enrollment failed (HTTP %d): %s", resp.StatusCode, detail)
	}

	if reg.WSURL != "" {
		c.wsURL = reg.WSURL
	}
	if reg.HTTPBase != "" {
		c.httpBase = reg.HTTPBase
	}
	c.creds = &config.Credentials{
		AgentID:   reg.AgentID,
		APIKey:    reg.APIKey,
		ServerURL: c.cfg.ServerURL,
		WSURL:     c.wsURL,
		HTTPBase:  c.httpBase,
	}
	if err := config.SaveCredentials(c.cfg.CredentialsPath(), c.creds); err != nil {
		c.logger.Warn("could not persist credentials", "path", c.cfg.CredentialsPath(), "err", err)
	} else {
		c.logger.Info("registered agent", "agent_id", reg.AgentID, "credentials_path", c.cfg.CredentialsPath())
	}
	return c.creds, nil
}

// Run maintains the outbound WebSocket connection with exponential backoff and automatic HTTP fallback.
func (c *Client) Run(ctx context.Context) {
	var asyncWG sync.WaitGroup
	c.asyncRunning.Store(true)
	asyncWG.Go(func() {
		c.runAsyncDispatcher(ctx)
	})
	defer func() {
		c.asyncRunning.Store(false)
		asyncWG.Wait()
	}()

	wsFailures := 0
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		// After 2 consecutive WS failures, run HTTP fallback loop for 60s before retrying WS upgrade.
		if wsFailures >= 2 {
			c.runHTTPFallbackWindow(ctx, 60*time.Second)
			wsFailures = 0
			backoff = time.Second
			continue
		}

		err := c.runWebSocketSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			wsFailures++
			c.wsReconnects.Add(1)
			c.logger.Warn("WebSocket session ended", "err", err, "retry_in", backoff)
		} else {
			wsFailures = 0
			backoff = time.Second
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (c *Client) runAsyncDispatcher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case payload := <-c.asyncCh:
			reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _ = c.postHTTPEvent(reqCtx, payload)
			cancel()
		}
	}
}

func (c *Client) authHeaders() http.Header {
	h := make(http.Header, 2)
	if c.creds != nil {
		h.Set("Authorization", "Bearer "+c.creds.APIKey)
		h.Set("X-Agent-ID", c.creds.AgentID)
	}
	return h
}

func (c *Client) runWebSocketSession(ctx context.Context) error {
	conn, resp, err := c.dialer.DialContext(ctx, c.wsURL, c.authHeaders())
	if err != nil {
		if resp != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return fmt.Errorf("ws dial HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("ws dial: %w", err)
	}
	conn.SetReadLimit(1 << 20)

	c.connMu.Lock()
	c.wsConn = conn
	c.useHTTP = false
	c.connMu.Unlock()
	c.connected.Store(true)

	sessCtx, sessCancel := context.WithCancel(ctx)
	var sessWG sync.WaitGroup

	defer func() {
		sessCancel()
		c.connected.Store(false)
		c.connMu.Lock()
		if c.wsConn == conn {
			c.wsConn = nil
		}
		c.connMu.Unlock()
		_ = conn.Close()
		c.failAllAckWaiters("websocket disconnected")
		sessWG.Wait()
	}()

	// Close the WebSocket proactively when ctx is cancelled so ReadMessage unblocks immediately.
	stopClose := context.AfterFunc(sessCtx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	c.logger.Info("connected WebSocket", "url", c.wsURL, "agent_id", c.creds.AgentID)

	// Send initial hello + full modem inventory immediately.
	host := c.HostInfo()
	if err := c.writeWSJSON(conn, HelloEvent{
		Type:     "hello",
		HostInfo: host,
	}); err != nil {
		return err
	}

	if err := c.writeWSJSON(conn, InventoryEvent{
		Type:   "inventory",
		Host:   host,
		Modems: c.getModems(),
	}); err != nil {
		return err
	}

	if c.onReconnect != nil {
		sessWG.Go(c.onReconnect)
	}

	// Periodic ping + telemetry loop on this WS session.
	sessWG.Go(func() {
		telInterval := c.cfg.TelemetryInterval
		if telInterval <= 0 {
			telInterval = 15 * time.Second
		}
		telTicker := time.NewTicker(telInterval)
		pingTicker := time.NewTicker(25 * time.Second)
		defer telTicker.Stop()
		defer pingTicker.Stop()

		for {
			select {
			case <-sessCtx.Done():
				return
			case <-pingTicker.C:
				if err := c.writeWSJSON(conn, PingEvent{Type: "ping"}); err != nil {
					sessCancel()
					return
				}
			case <-telTicker.C:
				h := c.HostInfo()
				if err := c.writeWSJSON(conn, TelemetryEvent{
					Type:      "telemetry",
					UptimeSec: h.UptimeSec,
					LocalIP:   h.LocalIP,
					Modems:    c.getModems(),
				}); err != nil {
					sessCancel()
					return
				}
			}
		}
	})

	_ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(70 * time.Second))
	})

	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))

		var peek struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(msgBytes, &peek); err != nil {
			continue
		}
		switch strings.ToLower(peek.Type) {
		case "pong", "hello_ack", "ack":
			continue
		case "event_ack":
			var ack EventAck
			if err := json.Unmarshal(msgBytes, &ack); err == nil {
				c.resolveAck(ack)
			}
		default:
			var cmd ServerCommand
			if err := json.Unmarshal(msgBytes, &cmd); err == nil && cmd.CmdID != "" {
				sessWG.Go(func() {
					c.executeAndReply(sessCtx, cmd)
				})
			}
		}
	}
}

func (c *Client) runHTTPFallbackWindow(ctx context.Context, window time.Duration) {
	c.connMu.Lock()
	c.useHTTP = true
	c.connMu.Unlock()
	c.connected.Store(true)
	defer func() {
		c.connected.Store(false)
		c.connMu.Lock()
		c.useHTTP = false
		c.connMu.Unlock()
	}()

	c.logger.Info("switching to HTTP fallback", "endpoint", c.httpBase+"/heartbeat", "window", window)
	var fallbackWG sync.WaitGroup
	defer fallbackWG.Wait()

	if c.onReconnect != nil {
		fallbackWG.Go(c.onReconnect)
	}

	hbInterval := c.cfg.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 10 * time.Second
	}
	deadline := time.NewTimer(window)
	ticker := time.NewTicker(hbInterval)
	defer deadline.Stop()
	defer ticker.Stop()

	c.doHTTPHeartbeat(ctx, &fallbackWG)

	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			c.doHTTPHeartbeat(ctx, &fallbackWG)
		}
	}
}

func (c *Client) doHTTPHeartbeat(ctx context.Context, wg *sync.WaitGroup) {
	h := c.HostInfo()
	payload := HeartbeatRequest{
		Type:         "heartbeat",
		Host:         h,
		UptimeSec:    h.UptimeSec,
		LocalIP:      h.LocalIP,
		AgentVersion: h.AgentVersion,
		Hostname:     h.Hostname,
		OS:           h.OS,
		Arch:         h.Arch,
		Modems:       c.getModems(),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		c.logger.Warn("marshal HTTP heartbeat failed", "err", err)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpBase+"/heartbeat", bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header = c.authHeaders()
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.logger.Warn("HTTP heartbeat failed", "err", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	var hbResp HeartbeatResponse
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 2<<20), &hbResp); err != nil {
		return
	}
	for _, cmd := range hbResp.Commands {
		if cmd.CmdID == "" {
			continue
		}
		if wg != nil {
			wg.Go(func() {
				c.executeAndReply(ctx, cmd)
			})
		} else {
			go c.executeAndReply(ctx, cmd)
		}
	}
}

func (c *Client) executeAndReply(ctx context.Context, cmd ServerCommand) {
	if c.cmdExec == nil {
		return
	}
	res := c.cmdExec(ctx, cmd)
	c.SendAsync(res)
}

func (c *Client) getModems() []ModemSnapshot {
	if c.inventoryFn == nil {
		return nil
	}
	return c.inventoryFn()
}

func (c *Client) writeWSJSON(conn *websocket.Conn, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal ws frame: %w", err)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, raw)
}

// SendAsync sends an event over the active WebSocket or bounded HTTP /events fallback without blocking on ACK.
func (c *Client) SendAsync(payload any) {
	c.connMu.Lock()
	conn := c.wsConn
	useHTTP := c.useHTTP
	c.connMu.Unlock()

	if conn != nil {
		if err := c.writeWSJSON(conn, payload); err == nil {
			c.eventsSent.Add(1)
			return
		}
		c.eventsFailed.Add(1)
	}
	// Ephemeral AT trace logs are never worth queueing over HTTP when offline.
	if _, isATLog := payload.(ATLogEvent); isATLog && !useHTTP {
		return
	}
	if !useHTTP && conn == nil {
		return
	}
	if c.asyncRunning.Load() {
		select {
		case c.asyncCh <- payload:
		default:
			// Drop oldest queued async event to remain strictly bounded.
			select {
			case <-c.asyncCh:
			default:
			}
			select {
			case c.asyncCh <- payload:
			default:
			}
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = c.postHTTPEvent(ctx, payload)
	}()
}

// SendEventWaitACK sends an event (sms_received or delivery_report) and waits until the server
// returns event_ack confirming durable PostgreSQL persistence.
func (c *Client) SendEventWaitACK(ctx context.Context, eventID string, payload any) (EventAck, error) {
	c.connMu.Lock()
	conn := c.wsConn
	useHTTP := c.useHTTP
	c.connMu.Unlock()

	if conn != nil {
		ch := make(chan EventAck, 1)
		c.ackMu.Lock()
		c.ackWaiters[eventID] = ch
		c.ackMu.Unlock()
		defer func() {
			c.ackMu.Lock()
			delete(c.ackWaiters, eventID)
			c.ackMu.Unlock()
		}()

		if err := c.writeWSJSON(conn, payload); err != nil {
			c.eventsFailed.Add(1)
			return EventAck{}, err
		}
		select {
		case <-ctx.Done():
			c.eventsFailed.Add(1)
			return EventAck{}, ctx.Err()
		case ack := <-ch:
			if ack.OK {
				c.eventsSent.Add(1)
			} else {
				c.eventsFailed.Add(1)
			}
			return ack, nil
		}
	}

	if useHTTP {
		return c.postHTTPEvent(ctx, payload)
	}
	return EventAck{}, ErrNotConnected
}

func (c *Client) postHTTPEvent(ctx context.Context, payload any) (EventAck, error) {
	if c.creds == nil {
		return EventAck{}, ErrNotRegistered
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return EventAck{}, fmt.Errorf("marshal HTTP event: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpBase+"/events", bytes.NewReader(raw))
	if err != nil {
		return EventAck{}, err
	}
	req.Header = c.authHeaders()
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return EventAck{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return EventAck{}, fmt.Errorf("read HTTP /events response: %w", err)
	}
	var ack EventAck
	_ = json.Unmarshal(body, &ack)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		c.eventsFailed.Add(1)
		return ack, fmt.Errorf("HTTP /events status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	c.eventsSent.Add(1)
	return ack, nil
}

func (c *Client) resolveAck(ack EventAck) {
	c.ackMu.Lock()
	ch := c.ackWaiters[ack.EventID]
	delete(c.ackWaiters, ack.EventID)
	c.ackMu.Unlock()
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}

func (c *Client) failAllAckWaiters(reason string) {
	c.ackMu.Lock()
	waiters := c.ackWaiters
	c.ackWaiters = make(map[string]chan EventAck)
	c.ackMu.Unlock()
	for id, ch := range waiters {
		select {
		case ch <- EventAck{Type: "event_ack", EventID: id, OK: false, Error: reason}:
		default:
		}
	}
}
