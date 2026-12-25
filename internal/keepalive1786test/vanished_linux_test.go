//go:build linux

package keepalive1786test

import (
	"bufio"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/sockopts"
)

// netnsEnv marks the child that runs in a network namespace of its own. Its
// value names the parent's namespace, which the child must not be in: it adds
// firewall rules, and they must never reach the host.
const netnsEnv = "CELERIS_KEEPALIVE1786_PARENT_NETNS"

// TestVanishedPeerIsClosed is celeris#1786 itself. A client of an idle detached
// stream (nothing queued, so WriteTimeout says nothing; ReadTimeout and
// IdleTimeout do not apply) vanishes: every packet of the connection is dropped,
// so no FIN and no RST ever arrive. With keep-alive on the accepted socket the
// server resets the connection and runs OnDisconnect.
//
// It needs root, to make a network namespace and drop packets inside it, and
// runs its body in a child process there. ci.yml runs it with sudo.
func TestVanishedPeerIsClosed(t *testing.T) {
	self, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatalf("read the network namespace: %v", err)
	}
	if parent := os.Getenv(netnsEnv); parent != "" {
		if self == parent {
			t.Fatalf("the child is in its parent's network namespace %s: refusing to touch the firewall", self)
		}
		vanishedPeer(t)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root for a network namespace of its own (go test -exec=sudo)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestVanishedPeerIsClosed$", "-test.v", "-test.count=1", "-test.timeout=3m")
	cmd.Env = append(os.Environ(), netnsEnv+"="+self)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
	out, err := cmd.CombinedOutput()
	t.Logf("in its own network namespace:\n%s", out)
	if err != nil {
		t.Fatalf("the test in the namespace failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: TestVanishedPeerIsClosed/epoll ") {
		t.Fatal("the child did not run the epoll cell")
	}
}

func command(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

func vanishedPeer(t *testing.T) {
	command(t, "ip", "link", "set", "lo", "up")
	// Seconds instead of Go's 15 s, 15 s and 9: detection in about 4 s.
	short := sockopts.KeepAlive{Idle: 1, Interval: 1, Probes: 3}
	for _, c := range cells(t) {
		t.Run(c.name, func(t *testing.T) {
			t.Cleanup(sockopts.SetListenKeepAliveForTest(short))
			gone := make(chan string, 64)
			release := make(chan struct{})
			addr := start(t, c, celeris.Config{
				OnDisconnect: func(remote string) {
					select {
					case gone <- remote:
					default:
					}
				},
			}, func(s *celeris.Server) {
				s.GET("/events", func(cc *celeris.Context) error {
					done := cc.Detach()
					sw := cc.StreamWriter()
					if _, err := sw.Write([]byte("hello\n")); err != nil {
						done()
						return err
					}
					if err := sw.Flush(); err != nil {
						done()
						return err
					}
					go func() {
						<-release // the stream stays open and idle
						done()
					}()
					return nil
				})
			})
			// Runs before the server is stopped.
			t.Cleanup(func() { close(release) })

			// The client sends no probes of its own: they would tell the
			// server the peer is alive.
			d := net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}
			conn, err := d.Dial("tcp", addr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := conn.Write([]byte("GET /events HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
				t.Fatalf("write the request: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("read the response head: %v", err)
			}
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil || line != "hello\n" {
				t.Fatalf("read the first event: %q, %v", line, err)
			}
			local := conn.LocalAddr().String()
			// closedWithin waits for OnDisconnect of this connection: the
			// server may report other connections (the start's own).
			closedWithin := func(d time.Duration) bool {
				timeout := time.After(d)
				for {
					select {
					case a := <-gone:
						if a == local {
							return true
						}
					case <-timeout:
						return false
					}
				}
			}

			// The control: a live, silent peer answers the probes, and stays.
			if closedWithin(7 * time.Second) {
				t.Fatalf("the connection of %s was closed while its peer was alive", local)
			}

			// The peer vanishes. INPUT, not OUTPUT: a packet dropped on the
			// way out is an error the sender sees; one dropped on the way in
			// is just lost, as on a dead network.
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatalf("server address %q: %v", addr, err)
			}
			if _, err := strconv.Atoi(port); err != nil {
				t.Fatalf("server port %q: %v", port, err)
			}
			t.Cleanup(func() { command(t, "iptables", "-F", "INPUT") })
			command(t, "iptables", "-A", "INPUT", "-p", "tcp", "--dport", port, "-j", "DROP")
			command(t, "iptables", "-A", "INPUT", "-p", "tcp", "--sport", port, "-j", "DROP")
			dropped := time.Now()

			if !closedWithin(30 * time.Second) {
				t.Fatalf("the connection of the vanished peer %s is still open after 30 s", local)
			}
			t.Logf("RESULT %s: the vanished peer was closed %v after its packets stopped", c.name, time.Since(dropped).Round(100*time.Millisecond))
		})
	}
}
