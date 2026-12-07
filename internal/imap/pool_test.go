package imap

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubIMAPServer speaks minimal IMAP for pool acquire/healthcheck/discard tests.
func startStubIMAPServer(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] stub ready\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) < 2 {
						continue
					}
					tag, cmd := fields[0], strings.ToUpper(fields[1])
					switch cmd {
					case "CAPABILITY":
						_, _ = c.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n"))
						_, _ = c.Write([]byte(tag + " OK CAPABILITY completed\r\n"))
					case "LOGIN", "NOOP":
						_, _ = c.Write([]byte(tag + " OK " + cmd + " completed\r\n"))
					case "LOGOUT":
						_, _ = c.Write([]byte("* BYE logging out\r\n"))
						_, _ = c.Write([]byte(tag + " OK LOGOUT completed\r\n"))
						return
					default:
						_, _ = c.Write([]byte(tag + " OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func newTestPool(t *testing.T, maxConns int, waiterTimeout time.Duration) *Pool {
	t.Helper()
	host, port := startStubIMAPServer(t)
	cfg := PoolConfig{
		MaxConnections: maxConns,
		IdleTimeout:    time.Minute,
		ConnectTimeout: 5 * time.Second,
		WaiterTimeout:  waiterTimeout,
	}
	p := NewPool(cfg, func(accountID string) (*ClientConfig, error) {
		c := DefaultConfig()
		c.Host = host
		c.Port = port
		c.Security = SecurityNone
		c.AuthType = AuthTypePassword
		c.Username = "u"
		c.Password = "p"
		c.ConnectTimeout = 5 * time.Second
		return &c, nil
	})
	t.Cleanup(p.CloseAll)
	return p
}

func TestPool_WaiterHandoffAndDiscardWakeup(t *testing.T) {
	p := newTestPool(t, 1, 5*time.Second)
	ctx := context.Background()

	c1, err := p.GetConnection(ctx, "acc1")
	if err != nil {
		t.Fatalf("initial GetConnection: %v", err)
	}

	// Waiter blocks because MaxConnections=1; discarding c1 must wake it immediately
	// so it can dial a fresh connection instead of timing out.
	var wg sync.WaitGroup
	wg.Add(1)
	var c2 *PooledConnection
	var err2 error
	go func() {
		defer wg.Done()
		c2, err2 = p.GetConnection(ctx, "acc1")
	}()

	// Let the waiter register.
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		waiters := len(p.waiters["acc1"])
		p.mu.Unlock()
		if waiters == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	p.Discard(c1)
	wg.Wait()
	if err2 != nil {
		t.Fatalf("waiter after Discard: %v", err2)
	}
	if c2 == nil {
		t.Fatal("expected non-nil replacement connection after Discard")
	}

	// Now c2 is in use: a second waiter receives c2 directly via Release handoff.
	var wg2 sync.WaitGroup
	wg2.Add(1)
	var c3 *PooledConnection
	var err3 error
	go func() {
		defer wg2.Done()
		c3, err3 = p.GetConnection(ctx, "acc1")
	}()

	deadline = time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		waiters := len(p.waiters["acc1"])
		p.mu.Unlock()
		if waiters == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	p.Release(c2)
	wg2.Wait()
	if err3 != nil {
		t.Fatalf("waiter after Release: %v", err3)
	}
	if c3 != c2 {
		t.Fatalf("expected direct waiter handoff of %p, got %p", c2, c3)
	}
	p.Release(c3)
}

func TestPool_CancelledWaiterDoesNotLeakConnection(t *testing.T) {
	p := newTestPool(t, 1, 5*time.Second)
	c1, err := p.GetConnection(context.Background(), "acc-"+strconv.Itoa(1))
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}

	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		conn, gErr := p.GetConnection(waitCtx, "acc-1")
		if gErr == nil && conn != nil {
			p.Release(conn)
		}
		done <- gErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		waiters := len(p.waiters["acc-1"])
		p.mu.Unlock()
		if waiters == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	if gErr := <-done; gErr == nil {
		t.Fatal("expected cancelled context error")
	}

	// Releasing c1 should now leave it reusable (inUse == false) and not leaked.
	p.Release(c1)
	c2, err := p.GetConnection(context.Background(), "acc-1")
	if err != nil {
		t.Fatalf("GetConnection after waiter cancel: %v", err)
	}
	if c2 != c1 {
		t.Fatalf("expected c1 %p to remain available, got %p", c1, c2)
	}
	p.Release(c2)
}
