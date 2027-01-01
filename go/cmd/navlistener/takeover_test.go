package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/config"
)

func TestCollectorIdentity(t *testing.T) {
	c := config.Collector{InstanceID: "realm"}
	a, b := processIdentity(c), processIdentity(c)
	if a.InstanceID != c.InstanceID || a.NodeID == "" || a.NodeID != b.NodeID || len(a.ProcessID) != 32 || a.ProcessID == b.ProcessID {
		t.Fatalf("bad default identity %+v %+v", a, b)
	}
	c.NodeID = "west"
	if got := processIdentity(c); got.NodeID != "west" || got.InstanceID != a.InstanceID {
		t.Fatalf("node changed realm %+v", got)
	}
}

// Exercise the actual binary, its signals, both HTTP listeners and the same
// database. No test-only path is allowed to bypass the owner check.
func TestIntegrationCollectorTakeover(t *testing.T) {
	dsn := os.Getenv("NAVLISTENER_TEST_DSN")
	if dsn == "" {
		t.Skip("needs a scratch TimescaleDB database")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "navlistener")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// Reserve distinct ports, including the one the standby must leave free.
	var listeners []net.Listener
	for range 4 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, ln)
	}
	for _, ln := range listeners {
		ln.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	type child struct {
		cmd      *exec.Cmd
		out      lockedBuffer
		done     chan error
		obs, api string
	}
	start := func(node string, slot int, standby bool) *child {
		t.Helper()
		path := filepath.Join(dir, node+".toml")
		c := &child{done: make(chan error, 1), obs: listeners[slot].Addr().String(), api: listeners[slot+1].Addr().String()}
		conf := fmt.Sprintf("[collector]\ninstance_id = \"test\"\nnode_id = %q\nstandby = %t\n[metrics]\naddr = %q\n[serve]\naddr = %q\nmap_reference = false\nsnapshot_interval = \"0s\"\n[store]\ndsn = %q\n", node, standby, c.obs, c.api, dsn)
		if err := os.WriteFile(path, []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		c.cmd = exec.CommandContext(ctx, bin, "-config", path)
		c.cmd.Stdout, c.cmd.Stderr = &c.out, &c.out
		if err := c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { c.done <- c.cmd.Wait() }()
		return c
	}
	signal := func(c *child, sig syscall.Signal) {
		t.Helper()
		if err := c.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	stop := func(c *child) {
		t.Helper()
		signal(c, syscall.SIGTERM)
		if err := <-c.done; err != nil || !strings.Contains(c.out.String(), "graceful shutdown complete") {
			t.Fatalf("failed to drain: %v\n%s", err, c.out.String())
		}
	}
	client := http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	check := func(addr, path string, code int, contains ...string) {
		t.Helper()
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != code {
			t.Fatalf("%s got %d %v", path, resp.StatusCode, err)
		}
		for _, want := range contains {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
	}
	waitReady := func(addr, node string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := client.Get("http://" + addr + "/readyz")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		check(addr, "/readyz", 200, `"node_id":"`+node+`"`)
	}
	const global = "/gnss/api/v2/global"
	a := start("first", 0, false)
	a.out.waitFor(t, `"msg":"ready"`, 30*time.Second)
	waitReady(a.obs, "first")
	check(a.obs, "/readyz/push", 503, `"status":"disabled"`)
	check(a.api, global, 200)
	check(a.obs, "/metrics", 200, `navlistener_pool_capacity{pool="historian"}`, `navlistener_queue_capacity{queue="decode"}`, `navlistener_collector_ready{route="api"} 1`)
	b := start("second", 2, true)
	b.out.waitFor(t, "standby awaiting", 10*time.Second)
	check(b.obs, "/readyz", 503, `"status":"standby"`)
	check(b.obs, "/healthz", 200)
	if conn, err := net.DialTimeout("tcp", b.api, time.Second); err == nil {
		conn.Close()
		t.Fatal("standby bound the data listener")
	}
	signal(a, syscall.SIGUSR1)
	a.out.waitFor(t, "draining new traffic", 5*time.Second)
	check(a.obs, "/readyz", 503, `"status":"draining"`)
	check(a.obs, "/readyz/push", 503)
	check(a.obs, "/healthz", 200)
	check(a.api, global, 503)
	signal(b, syscall.SIGUSR2)
	b.out.waitFor(t, "standby promotion refused", 10*time.Second)
	check(b.obs, "/readyz", 503, `"status":"standby"`)
	signal(a, syscall.SIGUSR2)
	a.out.waitFor(t, "resumed traffic", 5*time.Second)
	check(a.api, global, 200)
	stop(a)
	check(b.obs, "/readyz", 503, `"status":"standby"`)
	signal(b, syscall.SIGUSR2)
	b.out.waitFor(t, `"msg":"ready"`, 30*time.Second)
	waitReady(b.obs, "second")
	check(b.api, global, 200)
	stop(b)
}
