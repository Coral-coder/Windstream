package window

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/coral-coder/windstream/internal/control"
)

// The line between the Windstream window and the server: a private pipe
// on Windows (winapp), a private socket on a Mac (macapp). Kept free of
// system calls so it is tested everywhere.

// LockedWriter lets several goroutines write whole lines to w.
type LockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// NewLockedWriter wraps w.
func NewLockedWriter(w io.Writer) *LockedWriter { return &LockedWriter{w: w} }

func (l *LockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// LimitedBuilder keeps the first max bytes written (the window's errors).
type LimitedBuilder struct {
	mu  sync.Mutex
	b   *strings.Builder
	max int
}

// NewLimitedBuilder keeps at most max bytes in b.
func NewLimitedBuilder(b *strings.Builder, max int) *LimitedBuilder {
	return &LimitedBuilder{b: b, max: max}
}

func (l *LimitedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Client is the window's side of the line.
type Client struct {
	w  *json.Encoder
	wm sync.Mutex

	mu      sync.Mutex
	next    int
	pending map[int]chan control.BridgeResponse

	gone     chan struct{} // closed when the server has gone away
	goneOnce sync.Once
}

// NewClient sends requests to w; ReadLoop must be running to hear answers.
func NewClient(w io.Writer) *Client {
	return &Client{w: json.NewEncoder(w), pending: map[int]chan control.BridgeResponse{}, gone: make(chan struct{})}
}

type serverMessage struct {
	Cmd string `json:"cmd,omitempty"`
	control.BridgeResponse
}

// Call sends one request and waits for its answer.
func (c *Client) Call(method, path, body string) (control.BridgeResponse, error) {
	ch := make(chan control.BridgeResponse, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	c.wm.Lock()
	err := c.w.Encode(control.BridgeRequest{ID: id, Method: method, Path: path, Body: body})
	c.wm.Unlock()
	if err != nil {
		return control.BridgeResponse{}, errors.New("Windstream has stopped")
	}
	select {
	case r := <-ch:
		return r, nil
	case <-c.gone:
		// The answer may have arrived just before the line dropped.
		select {
		case r := <-ch:
			return r, nil
		default:
		}
		return control.BridgeResponse{}, errors.New("Windstream has stopped")
	case <-time.After(30 * time.Second):
		return control.BridgeResponse{}, errors.New("Windstream is not answering")
	}
}

// ReadLoop delivers answers and runs commands (onCmd may be nil) until the
// server goes away; requests still waiting then fail at once.
func (c *Client) ReadLoop(r io.Reader, onCmd func(string)) {
	defer c.goneOnce.Do(func() { close(c.gone) })
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 64<<20) // the logs zip comes as one line
	for sc.Scan() {
		var m serverMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Cmd != "" {
			if onCmd != nil {
				onCmd(m.Cmd)
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[m.ID]
		c.mu.Unlock()
		if ch != nil {
			ch <- m.BridgeResponse
		}
	}
}

// Link keeps a window connected to a server it has to reach itself (the
// Mac window and its login item): it connects when a request needs it,
// and again after the line dropped. Each connection starts signed out.
type Link struct {
	// Dial connects to the server. Its error is shown in the window, so it
	// reads as a sentence.
	Dial func() (io.ReadWriteCloser, error)

	mu   sync.Mutex
	c    *Client
	conn io.Closer
}

// Call sends one request, connecting first if needed.
func (l *Link) Call(method, path, body string) (control.BridgeResponse, error) {
	c, err := l.client()
	if err != nil {
		return control.BridgeResponse{}, err
	}
	r, err := c.Call(method, path, body)
	if err != nil {
		l.drop(c) // a line that stopped answering is not used again
	}
	return r, err
}

// Connected reports whether a connection is open right now.
func (l *Link) Connected() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c != nil
}

// Close drops the connection (the server signs its session out).
func (l *Link) Close() {
	l.mu.Lock()
	c := l.c
	l.mu.Unlock()
	if c != nil {
		l.drop(c)
	}
}

func (l *Link) client() (*Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c != nil {
		return l.c, nil
	}
	conn, err := l.Dial()
	if err != nil {
		return nil, err
	}
	c := NewClient(conn)
	l.c, l.conn = c, conn
	go func() {
		c.ReadLoop(conn, nil)
		l.drop(c)
	}()
	return c, nil
}

func (l *Link) drop(c *Client) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c != c {
		return
	}
	_ = l.conn.Close()
	l.c, l.conn = nil, nil
}
