package window

import (
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/coral-coder/windstream/internal/control"
)

// The window's client against a server answering out of order, plus a
// command interleaved with the answers.
func TestBridgeClientPipe(t *testing.T) {
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	c := NewClient(fromClient)
	cmds := make(chan string, 1)
	go c.ReadLoop(toClient, func(cmd string) { cmds <- cmd })
	go func() {
		dec := json.NewDecoder(toServer)
		var reqs []control.BridgeRequest
		for len(reqs) < 2 {
			var r control.BridgeRequest
			if dec.Decode(&r) != nil {
				return
			}
			reqs = append(reqs, r)
		}
		enc := json.NewEncoder(fromServer)
		_ = enc.Encode(map[string]string{"cmd": "focus"})
		for i := len(reqs) - 1; i >= 0; i-- { // newest first
			_ = enc.Encode(control.BridgeResponse{ID: reqs[i].ID, Status: 200, Body: reqs[i].Path})
		}
	}()
	type result struct {
		r   control.BridgeResponse
		err error
	}
	res := make(chan result, 2)
	for _, path := range []string{"/api/one", "/api/two"} {
		go func() {
			r, err := c.Call("GET", path, "")
			res <- result{r, err}
		}()
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 2; i++ {
		got := <-res
		if got.err != nil || got.r.Status != 200 || (got.r.Body != "/api/one" && got.r.Body != "/api/two") {
			t.Fatalf("answer %+v %v", got.r, got.err)
		}
	}
	select {
	case cmd := <-cmds:
		if cmd != "focus" {
			t.Errorf("command %q", cmd)
		}
	case <-time.After(time.Second):
		t.Error("focus command lost")
	}
}

// A request that is waiting when the server goes away fails at once, not
// after the half minute a silent server gets.
func TestClientFailsWaitingRequestsWhenServerGoes(t *testing.T) {
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	c := NewClient(fromClient)
	go c.ReadLoop(toClient, nil)
	go func() {
		var r control.BridgeRequest
		_ = json.NewDecoder(toServer).Decode(&r) // take the request, never answer
		_ = fromServer.Close()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := c.Call("GET", "/api/state", "")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || err.Error() != "Windstream has stopped" {
			t.Fatalf("error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the request kept waiting after the server went away")
	}
}

// fakeServer answers every request on one connection with its number and
// the path asked for.
type pipeConn struct {
	io.Reader
	io.Writer
	close func()
}

func (p pipeConn) Close() error { p.close(); return nil }

func fakeServer(n int) (io.ReadWriteCloser, func()) {
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	stop := func() { _ = fromServer.Close(); _ = toServer.Close() }
	go func() {
		dec, enc := json.NewDecoder(toServer), json.NewEncoder(fromServer)
		for {
			var r control.BridgeRequest
			if dec.Decode(&r) != nil {
				return
			}
			_ = enc.Encode(control.BridgeResponse{ID: r.ID, Status: 200 + n, Body: r.Path})
		}
	}()
	return pipeConn{toClient, fromClient, func() { _ = fromClient.Close(); _ = toClient.Close() }}, stop
}

// The link connects when first needed, says why when it cannot, and
// connects again by itself after the server went away and came back.
func TestLinkReconnects(t *testing.T) {
	var dials int
	var stop func()
	up := false
	l := &Link{Dial: func() (io.ReadWriteCloser, error) {
		dials++
		if !up {
			return nil, errors.New("Windstream is not running")
		}
		conn, s := fakeServer(dials)
		stop = s
		return conn, nil
	}}
	if _, err := l.Call("GET", "/api/state", ""); err == nil || err.Error() != "Windstream is not running" {
		t.Fatalf("with no server: %v", err)
	}
	if l.Connected() {
		t.Fatal("connected with no server")
	}
	up = true
	r, err := l.Call("GET", "/api/state", "")
	if err != nil || r.Status != 202 || r.Body != "/api/state" {
		t.Fatalf("first connection: %+v %v", r, err)
	}
	if r, err = l.Call("GET", "/api/x", ""); err != nil || r.Status != 202 || dials != 2 {
		t.Fatalf("same connection reused: %+v %v dials=%d", r, err, dials)
	}
	stop() // the server restarts
	deadline := time.Now().Add(5 * time.Second)
	for l.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if l.Connected() {
		t.Fatal("the link did not notice the server going away")
	}
	if r, err = l.Call("GET", "/api/state", ""); err != nil || r.Status != 203 {
		t.Fatalf("after the restart: %+v %v", r, err)
	}
	l.Close()
	if l.Connected() {
		t.Fatal("still connected after Close")
	}
}
