package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/smitt14ua/zeus/internal/protocol"
)

// panelConn is one agent connection accepted by a fake panel.
type panelConn struct {
	conn *websocket.Conn
	msgs chan protocol.Envelope // envelopes read by readAll
}

// fakePanel accepts agent connections and hands each one to the test.
func fakePanel(t *testing.T) (wsURL string, conns <-chan *panelConn) {
	t.Helper()
	ch := make(chan *panelConn, 8)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		ch <- &panelConn{conn: conn, msgs: make(chan protocol.Envelope, 1024)}
		<-done // keep the handler (and the connection) alive until the test ends
	}))
	t.Cleanup(func() {
		close(done)
		srv.CloseClientConnections()
		srv.Close()
	})
	return "ws" + strings.TrimPrefix(srv.URL, "http"), ch
}

// readAll reads envelopes into p.msgs until the connection fails. Reading also
// answers the agent's WebSocket pings.
func (p *panelConn) readAll() {
	for {
		_, raw, err := p.conn.ReadMessage()
		if err != nil {
			close(p.msgs)
			return
		}
		var env protocol.Envelope
		if json.Unmarshal(raw, &env) == nil {
			select {
			case p.msgs <- env:
			default: // drop when nobody is looking (heartbeat flood)
			}
		}
	}
}

// expect waits for an envelope of the given type (and id, if not empty).
func (p *panelConn) expect(t *testing.T, msgType, id string) protocol.Envelope {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case env, ok := <-p.msgs:
			if !ok {
				t.Fatalf("connection closed while waiting for %s", msgType)
			}
			if env.Type == msgType && (id == "" || env.ID == id) {
				return env
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s", msgType)
		}
	}
}

func (p *panelConn) sendCommand(t *testing.T, id, cmd string) {
	t.Helper()
	data, err := protocol.Encode(protocol.TypeCommand, id, protocol.Command{Cmd: cmd})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("send command: %v", err)
	}
}

func nextConn(t *testing.T, conns <-chan *panelConn, within time.Duration) *panelConn {
	t.Helper()
	select {
	case p := <-conns:
		return p
	case <-time.After(within):
		t.Fatalf("agent did not (re)connect within %s", within)
		return nil
	}
}

func testClient(url string, exec *Executor) *Client {
	return &Client{
		URL:               url,
		Token:             "t",
		Name:              "test-agent",
		Version:           "test",
		HeartbeatInterval: time.Hour,
		ReconnectDelay:    10 * time.Millisecond,
		MaxReconnectDelay: 20 * time.Millisecond,
		Executor:          exec,
		WriteTimeout:      200 * time.Millisecond,
		PingInterval:      50 * time.Millisecond,
		PongWait:          300 * time.Millisecond,
	}
}

func runClient(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Client.Run did not return after cancel")
		}
	})
}

// A panel that silently stops reading and sending (half-open connection) is
// detected by the read deadline, and the agent connects again.
func TestClient_ReconnectsWhenPanelGoesSilent(t *testing.T) {
	url, conns := fakePanel(t)
	runClient(t, testClient(url, NewExecutor()))

	first := nextConn(t, conns, 5*time.Second)
	_ = first // never read from: no pongs, no messages
	nextConn(t, conns, 5*time.Second)
}

// While a write is blocked on a peer that no longer reads, the agent must not
// deadlock: the write deadline fails it and the agent reconnects. This is the
// zombie the agent used to turn into (connected process, no connection).
func TestClient_ReconnectsWhenWriteBlocks(t *testing.T) {
	url, conns := fakePanel(t)
	exec := NewExecutor()
	big := strings.Repeat("x", 1<<20)
	exec.Register("flood", func(ctx context.Context, args map[string]any, w io.Writer) error {
		for i := 0; i < 256; i++ { // 256 MiB: more than any socket buffer
			if _, err := io.WriteString(w, big+"\n"); err != nil {
				return err
			}
		}
		return nil
	})
	c := testClient(url, exec)
	c.HeartbeatInterval = 5 * time.Millisecond // heartbeats queue behind the blocked write
	c.PongWait = time.Hour                     // only the write deadline can break the connection
	runClient(t, c)

	first := nextConn(t, conns, 5*time.Second)
	first.sendCommand(t, "flood-1", "flood")
	// The panel never reads from first again.
	second := nextConn(t, conns, 10*time.Second)
	go second.readAll()
	second.expect(t, protocol.TypeHello, "")
}

// Output and the result of a command that outlives its connection go to the
// connection that is current when they are written.
func TestClient_CommandResultUsesCurrentConnection(t *testing.T) {
	url, conns := fakePanel(t)
	exec := NewExecutor()
	release := make(chan struct{})
	exec.Register("slow", func(ctx context.Context, args map[string]any, w io.Writer) error {
		<-release
		_, err := io.WriteString(w, "done\n")
		return err
	})
	runClient(t, testClient(url, exec))

	first := nextConn(t, conns, 5*time.Second)
	go first.readAll()
	first.expect(t, protocol.TypeHello, "")
	first.sendCommand(t, "slow-1", "slow")
	_ = first.conn.Close() // drop the connection while the command runs

	second := nextConn(t, conns, 5*time.Second)
	go second.readAll()
	second.expect(t, protocol.TypeHello, "")
	close(release)

	env := second.expect(t, protocol.TypeStream, "slow-1")
	var s protocol.Stream
	if err := json.Unmarshal(env.Payload, &s); err != nil || s.Line != "done" {
		t.Errorf("stream = %+v (%v), want line %q", s, err, "done")
	}
	env = second.expect(t, protocol.TypeResult, "slow-1")
	var res protocol.Result
	if err := json.Unmarshal(env.Payload, &res); err != nil || !res.Success {
		t.Errorf("result = %+v (%v), want success", res, err)
	}
}

func TestClient_WriteWithoutConnection(t *testing.T) {
	c := &Client{}
	if err := c.writeData([]byte("x")); !errors.Is(err, errNotConnected) {
		t.Errorf("writeData without connection = %v, want errNotConnected", err)
	}
}

// After a successful self-update the restart hook gets the Supervised setting,
// once the result has been sent.
func TestClient_RestartAfterUpdate(t *testing.T) {
	for _, supervised := range []bool{false, true} {
		url, conns := fakePanel(t)
		exec := NewExecutor()
		exec.Register("update", func(ctx context.Context, args map[string]any, w io.Writer) error {
			return ErrRestartRequested
		})
		c := testClient(url, exec)
		c.Supervised = supervised
		var got atomic.Int32
		restarted := make(chan bool, 1)
		c.restart = func(s bool) {
			got.Add(1)
			restarted <- s
		}
		runClient(t, c)

		p := nextConn(t, conns, 5*time.Second)
		go p.readAll()
		p.sendCommand(t, "upd-1", "update")
		env := p.expect(t, protocol.TypeResult, "upd-1")
		var res protocol.Result
		if err := json.Unmarshal(env.Payload, &res); err != nil || !res.Success {
			t.Errorf("result = %+v (%v), want success", res, err)
		}
		select {
		case s := <-restarted:
			if s != supervised {
				t.Errorf("restart(supervised=%v), want %v", s, supervised)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("restart hook not called")
		}
		if n := got.Load(); n != 1 {
			t.Errorf("restart called %d times, want 1", n)
		}
	}
}

func TestBackoffDelay(t *testing.T) {
	base, maxDelay := time.Second, 60*time.Second
	for attempt, want := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60} {
		want *= time.Second
		for range 50 {
			d := backoffDelay(base, maxDelay, attempt)
			if d < want/2 || d > want {
				t.Fatalf("attempt %d: delay %s not in [%s, %s]", attempt, d, want/2, want)
			}
		}
	}
	if d := backoffDelay(0, maxDelay, 3); d != 0 {
		t.Errorf("zero base: delay %s, want 0", d)
	}
	if d := backoffDelay(base, 0, 1000); d > base {
		t.Errorf("max below base: delay %s, want <= %s", d, base)
	}
}
