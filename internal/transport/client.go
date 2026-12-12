package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/antonatosn/rasp-sms-agent/internal/config"
)

// CommandExecutor handles server-dispatched commands and returns a CommandResult.
type CommandExecutor func(ctx context.Context, cmd ServerCommand) CommandResult

// InventoryProvider supplies live modem snapshots for hello/inventory/telemetry/heartbeat frames.
type InventoryProvider func() []ModemSnapshot

// ReconnectHook is invoked whenever the agent establishes or re-establishes server connectivity.
type ReconnectHook func()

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

	inventoryFn InventoryProvider
	cmdExec     CommandExecutor
	onReconnect ReconnectHook

	connMu   sync.Mutex
	wsConn   *websocket.Conn
	writeMu  sync.Mutex
	useHTTP  bool

	ackMu      sync.Mutex
	ackWaiters map[string]chan EventAck
}

// NewClient initializes a transport Client from config and optional loaded credentials.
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
		InsecureSkipVerify: cfg.TLSInsecure, //nolint:gosec // Explicit opt-in dev flag
	}
	httpClient := &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}
	dialer := &websocket.Dialer{
		HandshakeTimeout: 12 * time.Second,
		TLSClientConfig:  tlsCfg,
	}

	return &Client{
		cfg:         cfg,
		creds:       creds,
		wsURL:       wsURL,
		httpBase:    httpBase,
		httpClient:  httpClient,
		dialer:      dialer,
		startedAt:   time.Now(),
		inventoryFn: inventoryFn,
		cmdExec:     cmdExec,
		onReconnect: onReconnect,
		ackWaiters:  make(map[string]chan EventAck),
	}, nil
}

// HostInfo builds current host metadata for register/hello/inventory frames.
func (c *Client) HostInfo() HostInfo {
	host, _ := os.Hostname()
	agentID := c.cfg.AgentID
	if c.creds != nil && c.creds.AgentID != "" {
		agentID = c.creds.AgentID
	}
	if agentID == "" {
		agentID = config.DefaultAgentID(host, config.MachineID())
	}
	return HostInfo{
		AgentID:      agentID,
		Label:        c.cfg.Label,
		Hostname:     host,
		MachineID:    config.MachineID(),
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: config.Version,
		LocalIP:      config.LocalIP(),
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
		return nil, errors.New("no stored credentials and neither --enroll-token nor --api-key was provided")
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
	raw, _ := json.Marshal(reqBody)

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
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var reg RegisterResponse
	_ = json.Unmarshal(respBytes, &reg)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !reg.OK || reg.APIKey == "" {
		detail := reg.Detail
		if detail == "" {
			detail = strings.TrimSpace(string(respBytes))
		}
		return nil, fmt.Errorf("agent enrollment failed (HTTP %d): %s", resp.StatusCode, detail)
	}

	wsURL := c.wsURL
	if reg.WSURL != "" {
		wsURL = reg.WSURL
	}
	httpBase := c.httpBase
	if reg.HTTPBase != "" {
		httpBase = reg.HTTPBase
	}
	c.wsURL = wsURL
	c.httpBase = httpBase
	c.creds = &config.Credentials{
		AgentID:   reg.AgentID,
		APIKey:    reg.APIKey,
		ServerURL: c.cfg.ServerURL,
		WSURL:     wsURL,
		HTTPBase:  httpBase,
	}
	if err := config.SaveCredentials(c.cfg.CredentialsPath(), c.creds); err != nil {
		log.Printf("[transport] warning: could not persist credentials to %s: %v", c.cfg.CredentialsPath(), err)
	} else {
		log.Printf("[transport] registered as agent_id=%s (credentials saved to %s)", reg.AgentID, c.cfg.CredentialsPath())
	}
	return c.creds, nil
}

// Run maintains the outbound WebSocket connection with exponential backoff and automatic HTTP fallback.
func (c *Client) Run(ctx context.Context) {
	wsFailures := 0
	backoff := time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		// After 2 consecutive WS failures, run HTTP fallback loop for 60s before retrying WS upgrade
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
			log.Printf("[transport] WebSocket session ended (%v); retry in %s", err, backoff)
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
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

func (c *Client) authHeaders() http.Header {
	h := make(http.Header)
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
			return fmt.Errorf("ws dial HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("ws dial: %w", err)
	}

	c.connMu.Lock()
	c.wsConn = conn
	c.useHTTP = false
	c.connMu.Unlock()

	defer func() {
		c.connMu.Lock()
		if c.wsConn == conn {
			c.wsConn = nil
		}
		c.connMu.Unlock()
		_ = conn.Close()
		c.failAllAckWaiters("websocket disconnected")
	}()

	log.Printf("[transport] connected WebSocket %s (agent_id=%s)", c.wsURL, c.creds.AgentID)

	// Send initial hello + full modem inventory immediately
	host := c.HostInfo()
	if err := c.writeWSJSON(conn, map[string]any{
		"type":          "hello",
		"agent_id":      host.AgentID,
		"label":         host.Label,
		"hostname":      host.Hostname,
		"machine_id":    host.MachineID,
		"os":            host.OS,
		"arch":          host.Arch,
		"agent_version": host.AgentVersion,
		"local_ip":      host.LocalIP,
		"uptime_sec":    host.UptimeSec,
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
		go c.onReconnect()
	}

	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	// Periodic ping + telemetry loop on this WS session
	go func() {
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
				if err := c.writeWSJSON(conn, map[string]string{"type": "ping"}); err != nil {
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
	}()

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
				go c.executeAndReply(sessCtx, cmd)
			}
		}
	}
}

func (c *Client) runHTTPFallbackWindow(ctx context.Context, window time.Duration) {
	c.connMu.Lock()
	c.useHTTP = true
	c.connMu.Unlock()

	log.Printf("[transport] switching to HTTP fallback (%s/heartbeat) for %s", c.httpBase, window)
	if c.onReconnect != nil {
		go c.onReconnect()
	}

	hbInterval := c.cfg.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = 10 * time.Second
	}
	deadline := time.NewTimer(window)
	ticker := time.NewTicker(hbInterval)
	defer deadline.Stop()
	defer ticker.Stop()

	c.doHTTPHeartbeat(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			c.doHTTPHeartbeat(ctx)
		}
	}
}

func (c *Client) doHTTPHeartbeat(ctx context.Context) {
	h := c.HostInfo()
	payload := map[string]any{
		"type":          "heartbeat",
		"host":          h,
		"uptime_sec":    h.UptimeSec,
		"local_ip":      h.LocalIP,
		"agent_version": h.AgentVersion,
		"hostname":      h.Hostname,
		"os":            h.OS,
		"arch":          h.Arch,
		"modems":        c.getModems(),
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.httpBase+"/heartbeat", bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header = c.authHeaders()
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		log.Printf("[transport] HTTP heartbeat failed: %v", err)
		return
	}
	defer resp.Body.Close()

	var hbResp struct {
		OK       bool            `json:"ok"`
		Commands []ServerCommand `json:"commands"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&hbResp); err != nil {
		return
	}
	for _, cmd := range hbResp.Commands {
		if cmd.CmdID != "" {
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
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(v)
}

// SendAsync sends an event over the active WebSocket or HTTP /events fallback without blocking on ACK.
func (c *Client) SendAsync(payload any) {
	c.connMu.Lock()
	conn := c.wsConn
	useHTTP := c.useHTTP
	c.connMu.Unlock()

	if conn != nil {
		if err := c.writeWSJSON(conn, payload); err == nil {
			return
		}
	}
	if useHTTP || conn == nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = c.postHTTPEvent(ctx, payload)
		}()
	}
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
			return EventAck{}, err
		}
		select {
		case <-ctx.Done():
			return EventAck{}, ctx.Err()
		case ack := <-ch:
			return ack, nil
		}
	}

	if useHTTP {
		return c.postHTTPEvent(ctx, payload)
	}
	return EventAck{}, errors.New("not connected to server")
}

func (c *Client) postHTTPEvent(ctx context.Context, payload any) (EventAck, error) {
	if c.creds == nil {
		return EventAck{}, errors.New("agent not registered")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return EventAck{}, err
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
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var ack EventAck
	_ = json.Unmarshal(body, &ack)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ack, fmt.Errorf("HTTP /events status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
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
