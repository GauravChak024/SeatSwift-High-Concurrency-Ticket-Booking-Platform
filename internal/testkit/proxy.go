package testkit

import (
	"net"
	"net/url"
	"sync"
	"testing"
	"time"
)

// Proxy sits between the app and Postgres or Redis, so a test can break the
// connection without touching the shared server.
type Proxy struct {
	Addr string

	target   string
	listener net.Listener

	mu    sync.Mutex
	mode  mode
	conns map[net.Conn]struct{}
	// thaw closes when a hang ends.
	thaw chan struct{}
}

type mode int

const (
	passing mode = iota
	cut
	hanging
)

func NewProxy(t testing.TB, target string) *Proxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		Addr: listener.Addr().String(), target: target, listener: listener,
		conns: map[net.Conn]struct{}{}, thaw: make(chan struct{}),
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { p.handle(conn) })
		}
	})
	t.Cleanup(func() {
		listener.Close()
		p.Cut()
		wg.Wait()
	})
	return p
}

// ProxyDatabase puts a proxy in front of the database in a URL.
func ProxyDatabase(t testing.TB, databaseURL string) (*Proxy, string) {
	t.Helper()
	u, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProxy(t, u.Host)
	u.Host = p.Addr
	return p, u.String()
}

func (p *Proxy) handle(client net.Conn) {
	defer client.Close()
	server, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		return
	}
	defer server.Close()

	p.mu.Lock()
	if p.mode == cut {
		p.mu.Unlock()
		return
	}
	p.conns[client], p.conns[server] = struct{}{}, struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, client)
		delete(p.conns, server)
		p.mu.Unlock()
	}()

	var pipes sync.WaitGroup
	pipe := func(to, from net.Conn) {
		// Either side ending ends both.
		defer to.Close()
		defer from.Close()
		buffer := make([]byte, 32<<10)
		for {
			n, err := from.Read(buffer)
			if n > 0 {
				p.waitWhileHanging()
				if _, err := to.Write(buffer[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	pipes.Go(func() { pipe(server, client) })
	pipes.Go(func() { pipe(client, server) })
	pipes.Wait()
}

func (p *Proxy) waitWhileHanging() {
	p.mu.Lock()
	hung, thaw := p.mode == hanging, p.thaw
	p.mu.Unlock()
	if hung {
		<-thaw
	}
}

func (p *Proxy) set(m mode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mode == hanging && m != hanging {
		close(p.thaw)
		p.thaw = make(chan struct{})
	}
	p.mode = m
	if m == cut {
		for conn := range p.conns {
			conn.Close()
		}
	}
}

// Cut drops every connection and any new one, like a server that crashed.
func (p *Proxy) Cut() { p.set(cut) }

// Hang keeps connections open and stops all traffic, like a network partition.
// Nothing fails. Nothing happens at all.
func (p *Proxy) Hang() { p.set(hanging) }

func (p *Proxy) Restore() { p.set(passing) }
