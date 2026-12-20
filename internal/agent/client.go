package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/smitt14ua/zeus/internal/process"
	"github.com/smitt14ua/zeus/internal/protocol"
	"github.com/smitt14ua/zeus/internal/storage"
)

// Connection-health defaults, used when the matching Client field is zero.
const (
	DefaultWriteTimeout      = 10 * time.Second
	DefaultPingInterval      = 20 * time.Second
	DefaultPongWait          = 60 * time.Second
	DefaultMaxReconnectDelay = 60 * time.Second

	// stableConnection is how long a connection must last for the reconnect
	// backoff to start again from ReconnectDelay.
	stableConnection = time.Minute
)

// errNotConnected is returned by writes while there is no live connection,
// e.g. when a command started on a connection that has since dropped finishes
// before the agent has reconnected.
var errNotConnected = errors.New("not connected to panel")

// StatusFunc returns the current running state of all profiles.
// Client calls it for each heartbeat.
type StatusFunc func() []protocol.ProfileStatus

// Client connects to a zeus web panel, authenticates with a token, and
// dispatches incoming commands to the Executor. It reconnects automatically
// on disconnect, with exponential backoff and jitter.
type Client struct {
	URL               string
	Token             string
	Name              string
	Version           string
	HeartbeatInterval time.Duration
	ReconnectDelay    time.Duration // first reconnect delay; doubles per failed attempt
	MaxReconnectDelay time.Duration // backoff cap; 0 = DefaultMaxReconnectDelay
	Executor          *Executor
	AllowedScopes     []string // nil = all scopes; sent in hello/heartbeat so the panel knows

	// Supervised: after a successful self-update, exit with ExitCodeRestart
	// instead of spawning a new copy, so the supervisor restarts the agent.
	Supervised bool

	// Connection health; zero values mean the Default* constants.
	WriteTimeout time.Duration // deadline for every WebSocket write
	PingInterval time.Duration // how often a WebSocket ping is sent
	PongWait     time.Duration // connection is dead if nothing is read for this long

	mu   sync.Mutex // guards conn and serialises all WebSocket data writes
	conn *websocket.Conn

	// restart is called after a successful self-update; nil = restartSelf.
	restart func(supervised bool)
}

func (c *Client) writeTimeout() time.Duration { return orDefault(c.WriteTimeout, DefaultWriteTimeout) }
func (c *Client) pingInterval() time.Duration { return orDefault(c.PingInterval, DefaultPingInterval) }
func (c *Client) pongWait() time.Duration     { return orDefault(c.PongWait, DefaultPongWait) }
func (c *Client) maxReconnectDelay() time.Duration {
	return orDefault(c.MaxReconnectDelay, DefaultMaxReconnectDelay)
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Run connects and blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	attempt := 0
	for {
		start := time.Now()
		err := c.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) >= stableConnection {
			attempt = 0
		}
		delay := backoffDelay(c.ReconnectDelay, c.maxReconnectDelay(), attempt)
		attempt++
		fmt.Printf("zeus agent: disconnected: %v — reconnecting in %s\n", err, delay.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// backoffDelay returns base·2^attempt capped at maxDelay, with jitter: a
// uniformly random value in [d/2, d]. A non-positive base yields 0.
func backoffDelay(base, maxDelay time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if maxDelay < base {
		maxDelay = base
	}
	d := base
	for i := 0; i < attempt && d < maxDelay; i++ {
		d *= 2
	}
	if d > maxDelay {
		d = maxDelay
	}
	half := d / 2
	return half + rand.N(d-half+1)
}

func (c *Client) connect(ctx context.Context) error {
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+c.Token)

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 30 * time.Second
	conn, _, err := dialer.DialContext(ctx, c.URL+"?name="+url.QueryEscape(c.Name), hdr)
	if err != nil {
		return err
	}

	// A peer that stops sending is detected by the read deadline: every
	// received message or pong pushes it forward, and our pings make a live
	// panel answer at least every PingInterval.
	pongWait := c.pongWait()
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	connCtx, cancelConn := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		// Order matters: close the socket first so that a goroutine blocked
		// in a write on a dead connection returns, then wait for them.
		cancelConn()
		_ = conn.Close()
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.mu.Unlock()
		wg.Wait()
	}()

	fmt.Printf("zeus agent: connected to %s as %q\n", c.URL, c.Name)

	if err := c.sendHello(); err != nil {
		return err
	}

	wg.Add(3)
	go func() {
		// ReadMessage does not watch ctx: close the socket to stop it.
		defer wg.Done()
		<-connCtx.Done()
		_ = conn.Close()
	}()
	go func() {
		defer wg.Done()
		c.heartbeatLoop(connCtx)
	}()
	go func() {
		defer wg.Done()
		c.pingLoop(connCtx, conn)
	}()

	return c.readLoop(ctx, conn)
}

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn) error {
	pongWait := c.pongWait()
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))

		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}

		switch env.Type {
		case protocol.TypePing:
			c.writeRaw(protocol.TypePong, env.ID, struct{}{})
		case protocol.TypeCommand:
			var cmd protocol.Command
			if err := json.Unmarshal(env.Payload, &cmd); err != nil {
				c.sendResult(env.ID, false, 1, "malformed command payload")
				continue
			}
			go c.runCommand(ctx, env.ID, cmd)
		}
	}
}

// pingLoop sends WebSocket-level pings so a half-open connection is noticed
// even when the panel has nothing to send. A failed ping closes the socket.
func (c *Client) pingLoop(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(c.pingInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// WriteControl may run concurrently with WriteMessage.
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(c.writeTimeout())); err != nil {
				_ = conn.Close()
				return
			}
		}
	}
}

func (c *Client) runCommand(ctx context.Context, id string, cmd protocol.Command) {
	// Writes go through the client, so output of a command that outlives its
	// connection goes to the current connection (or fails while there is none).
	w := &streamWriter{send: c.writeData, id: id, fd: protocol.FDStdout}
	err := c.Executor.Dispatch(ctx, cmd.Cmd, cmd.Args, w)
	_ = w.Close()

	shouldRestart := errors.Is(err, ErrRestartRequested)
	if err != nil && !shouldRestart {
		c.sendResult(id, false, 1, err.Error())
	} else {
		c.sendResult(id, true, 0, "")
	}
	c.sendHeartbeat()

	if shouldRestart {
		restart := c.restart
		if restart == nil {
			restart = restartSelf
		}
		restart(c.Supervised)
	}
}

func (c *Client) sendResult(id string, success bool, exitCode int, errMsg string) {
	c.writeRaw(protocol.TypeResult, id, protocol.Result{
		Success:  success,
		ExitCode: exitCode,
		Error:    errMsg,
	})
}

func (c *Client) sendHello() error {
	return c.writeRaw(protocol.TypeHello, "", protocol.Hello{
		Agent:         c.Name,
		ZeusVersion:   c.Version,
		AllowedScopes: c.AllowedScopes,
	})
}

func (c *Client) heartbeatLoop(ctx context.Context) {
	c.sendHeartbeat()
	ticker := time.NewTicker(c.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.sendHeartbeat()
		}
	}
}

func (c *Client) sendHeartbeat() {
	c.writeRaw(protocol.TypeHeartbeat, "", protocol.Heartbeat{
		Agent:         c.Name,
		ZeusVersion:   c.Version,
		Profiles:      collectProfileStatus(),
		AllowedScopes: c.AllowedScopes,
	})
}

func (c *Client) writeRaw(msgType, id string, payload any) error {
	data, err := protocol.Encode(msgType, id, payload)
	if err != nil {
		return err
	}
	return c.writeData(data)
}

// writeData sends one text message on the current connection with a write
// deadline. A failed write means the connection is unusable, so it is closed:
// that makes readLoop return and the agent reconnect.
func (c *Client) writeData(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn := c.conn
	if conn == nil {
		return errNotConnected
	}
	_ = conn.SetWriteDeadline(time.Now().Add(c.writeTimeout()))
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		_ = conn.Close()
		c.conn = nil
		return err
	}
	return nil
}

// collectProfileStatus reads saved profiles and checks which are running.
func collectProfileStatus() []protocol.ProfileStatus {
	repo := storage.ProfileRepository{}
	profiles, err := repo.List()
	if err != nil {
		return nil
	}

	mgr := process.Manager{}
	running, _ := mgr.List()
	runningMap := make(map[string]int, len(running))
	for _, e := range running {
		runningMap[e.Name] = e.PID
	}

	statuses := make([]protocol.ProfileStatus, 0, len(profiles))
	for _, p := range profiles {
		pid := runningMap[p.Name]
		statuses = append(statuses, protocol.ProfileStatus{
			Name:    p.Name,
			Running: pid != 0,
			PID:     pid,
		})
	}
	return statuses
}
