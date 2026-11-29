//go:build !notsnet

package tsnode

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/local"
)

// fakeLocalAPI answers /localapi/v0/dial like tailscaled: dialSelf tells
// the client to dial dialAddr itself (an address tailscaled does not route
// over the tailnet); otherwise it upgrades the request and echoes.
func fakeLocalAPI(t *testing.T, dialSelf bool, dialAddr string) *Host {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/dial" {
			http.NotFound(w, r)
			return
		}
		if dialSelf {
			w.Header().Set("Dial-Self", "true")
			w.Header().Set("Dial-Addr", dialAddr)
			w.WriteHeader(http.StatusOK)
			return
		}
		c, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: ts-dial\r\nConnection: upgrade\r\n\r\n")
		brw.Flush()
		io.Copy(c, brw)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return &Host{lc: local.Client{OmitAuth: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}}}
}

func TestHostDialGoesThroughTailscaled(t *testing.T) {
	h := fakeLocalAPI(t, false, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := h.Dial(ctx, "100.64.0.9:7022")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.RemoteAddr().String() != "100.64.0.9:7022" {
		t.Fatalf("remote %s", c.RemoteAddr())
	}
	io.WriteString(c, "ping\n")
	if l, err := bufio.NewReader(c).ReadString('\n'); err != nil || l != "ping\n" {
		t.Fatalf("echo %q %v", l, err)
	}
	if _, err := h.Dial(ctx, "yoho-gate-web-1:7022"); err == nil {
		t.Fatal("a name was dialed")
	}
}

// When tailscaled says "dial it yourself", the local client would open a
// socket on the host's routing table: refused, before any byte is sent.
func TestHostDialRefusesDirectDial(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	got := make(chan int, 1)
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		n, _ := io.Copy(io.Discard, c)
		got <- int(n)
	}()
	h := fakeLocalAPI(t, true, target.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := h.Dial(ctx, target.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "outside the tailnet") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("direct dial: %v", err)
	}
	select {
	case n := <-got:
		if n != 0 {
			t.Fatalf("%d bytes reached the direct target", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refused connection stayed open")
	}
}
