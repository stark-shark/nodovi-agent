package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// Pool keeps one connection per exposed MCP server so remote calls don't
// start a process per request. Idle connections are closed; a changed spec
// in the policy file or a dead server process gets a fresh connection.
type Pool struct {
	mu      sync.Mutex
	entries map[string]*poolEntry
	idle    time.Duration
	now     func() time.Time
}

type poolEntry struct {
	key   string // spec fingerprint
	ready chan struct{}
	c     *Client
	err   error
	last  time.Time
}

func NewPool(idle time.Duration) *Pool {
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	return &Pool{entries: map[string]*poolEntry{}, idle: idle, now: time.Now}
}

func fingerprint(spec ServerSpec) string {
	b, _ := json.Marshal(spec)
	return string(b)
}

// Get returns a connected client for the server, connecting if needed.
func (p *Pool) Get(ctx context.Context, name string, spec ServerSpec) (*Client, error) {
	key := fingerprint(spec)
	p.mu.Lock()
	e := p.entries[name]
	if e != nil && e.key == key {
		select {
		case <-e.ready:
			if e.err != nil || e.c.Dead() {
				if e.c != nil {
					e.c.Close()
				}
				e = nil
			}
		default:
		}
	} else if e != nil {
		p.closeLocked(name, e)
		e = nil
	}
	if e == nil {
		e = &poolEntry{key: key, ready: make(chan struct{})}
		p.entries[name] = e
		go func() {
			cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c, err := Connect(cctx, name, spec)
			p.mu.Lock()
			e.c, e.err = c, err
			if err != nil && p.entries[name] == e {
				delete(p.entries, name) // next call retries
			}
			p.mu.Unlock()
			close(e.ready)
		}()
	}
	e.last = p.now()
	p.mu.Unlock()

	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if e.err != nil {
		return nil, e.err
	}
	return e.c, nil
}

// Drop discards a client after a transport failure.
func (p *Pool) Drop(name string, c *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.entries[name]; e != nil && e.c == c {
		p.closeLocked(name, e)
	}
}

// Reap closes connections idle for longer than the pool's idle time.
func (p *Pool) Reap() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, e := range p.entries {
		select {
		case <-e.ready:
			if p.now().Sub(e.last) > p.idle {
				p.closeLocked(name, e)
			}
		default:
		}
	}
}

// Close closes every connection.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, e := range p.entries {
		p.closeLocked(name, e)
	}
}

func (p *Pool) closeLocked(name string, e *poolEntry) {
	delete(p.entries, name)
	go func() {
		<-e.ready
		if e.c != nil {
			e.c.Close()
		}
	}()
}
