package remote

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// pipeGate is a tsnet Gate whose server side runs serve on each connection.
func pipeGate(serve func(conn net.Conn)) *Gate {
	return NewGateDialer("web-1", "yoho-gate-web-1:7022", func(context.Context) (net.Conn, error) {
		c, s := net.Pipe()
		go serve(s)
		return c, nil
	}, "shop", "production")
}

func TestGateDialerCall(t *testing.T) {
	var gotReq *GateRequest
	var gotPayload []byte
	g := pipeGate(func(conn net.Conn) {
		defer conn.Close()
		req, br, err := ReadGateRequest(conn)
		if err != nil {
			return
		}
		gotReq = req
		gotPayload, _ = io.ReadAll(GatePayload(br))
		fw := NewFrameWriter(conn)
		fw.Accepted()
		io.WriteString(fw, "working\n")
		fw.Result(map[string]string{"member": "alice"})
	})
	if g.Name() != "web-1" || g.Target() != "yoho-gate-web-1:7022" || g.Close() != nil {
		t.Fatal("names")
	}
	accepted := false
	g.OnAccepted = func() { accepted = true }
	var out bytes.Buffer
	var res struct{ Member string }
	if err := g.Call(context.Background(), "deploy", map[string]int{"n": 1}, strings.NewReader("image bytes"), &out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Member != "alice" || !accepted || out.String() != "working\n" || gotReq.Verb != "deploy" || gotReq.App != "shop" || string(gotPayload) != "image bytes" {
		t.Fatalf("res %+v accepted %v out %q req %+v payload %q", res, accepted, out.String(), gotReq, gotPayload)
	}
}

func TestGateDialerErrorsAndDisconnects(t *testing.T) {
	g := pipeGate(func(conn net.Conn) {
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n')
		NewFrameWriter(conn).Fail(&GateError{Message: "nope", Hint: "ask", Code: "denied"})
	})
	var ge *GateError
	if err := g.Call(context.Background(), "hello", nil, nil, nil, nil); !errors.As(err, &ge) || ge.Code != "denied" || ge.Hint != "ask" {
		t.Fatalf("refusal: %v", err)
	}
	// The server goes away without a final frame: a disconnect, so a
	// rollout client reattaches.
	g = pipeGate(func(conn net.Conn) {
		bufio.NewReader(conn).ReadString('\n')
		conn.Write([]byte(`{"accepted":true}` + "\n"))
		conn.Close()
	})
	if err := g.Call(context.Background(), "deploy", nil, nil, nil, nil); !IsDisconnect(err) {
		t.Fatalf("drop: %v", err)
	}
	// It cannot be reached at all.
	g = NewGateDialer("web-1", "x:7022", func(context.Context) (net.Conn, error) { return nil, errors.New("no route") }, "shop", "production")
	err := g.Call(context.Background(), "hello", nil, nil, nil, nil)
	if !IsDisconnect(err) || !strings.Contains(err.Error(), "cannot reach the Gate of web-1: no route") {
		t.Fatalf("dial: %v", err)
	}
	// A cancelled context ends a call that would wait forever (logs -f).
	g = pipeGate(func(conn net.Conn) {
		bufio.NewReader(conn).ReadString('\n')
		time.Sleep(time.Hour)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := g.Call(ctx, "logs", nil, nil, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancel: %v", err)
	}
}

type failingReader struct{ n int }

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, errors.New("docker save failed")
	}
	f.n--
	return copy(p, "x"), nil
}

// A payload that fails locally ends the call with that error at once,
// instead of leaving the Gate waiting for the rest.
func TestGateDialerPayloadError(t *testing.T) {
	g := pipeGate(func(conn net.Conn) {
		defer conn.Close()
		_, br, err := ReadGateRequest(conn)
		if err != nil {
			return
		}
		io.Copy(io.Discard, GatePayload(br)) // waits for the end of the payload
		NewFrameWriter(conn).Result("done")
	})
	done := make(chan error, 1)
	go func() { done <- g.Call(context.Background(), "deploy", nil, &failingReader{n: 3}, nil, nil) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "docker save failed") || IsDisconnect(err) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call hung on a failed payload")
	}
	// A failed dial is a dial error: nothing was sent.
	g = NewGateDialer("web-1", "x:7022", func(context.Context) (net.Conn, error) { return nil, errors.New("no route") }, "shop", "production")
	if err := g.Call(context.Background(), "deploy", nil, nil, nil, nil); !IsDialError(err) {
		t.Fatalf("dial: %v", err)
	}
	if err := (&DisconnectError{Host: "web-1", Code: 255, conn: true}); strings.Contains(err.Error(), "key") {
		t.Fatalf("tsnet disconnect mentions keys: %v", err)
	}
}

// A payload pipe whose producer stalls must not hold the call open once
// the Gate answered, or once ctx is cancelled: the call closes the pipe.
func TestGateDialerClosesStalledPayload(t *testing.T) {
	g := pipeGate(func(conn net.Conn) {
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n')
		NewFrameWriter(conn).Result(map[string]string{"member": "alice"})
	})
	pr, pw := io.Pipe()
	defer pw.Close()
	done := make(chan error, 1)
	go func() { done <- g.Call(context.Background(), "deploy", nil, pr, nil, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("result: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call waited for a stalled payload after the Gate answered")
	}
	if _, err := pw.Write([]byte("x")); !errors.Is(err, errCallEnded) {
		t.Fatalf("producer write after the call: %v", err)
	}

	// Cancelled while the Gate waits for the payload.
	g = pipeGate(func(conn net.Conn) {
		defer conn.Close()
		io.Copy(io.Discard, conn)
	})
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- g.Call(ctx, "deploy", nil, pr2, nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call ignored ctx while a payload read was blocked")
	}
}
