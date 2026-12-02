package transport

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type latencyWire struct {
	mu    sync.Mutex
	delay time.Duration
	down  atomic.Bool
	sent  atomic.Int64
	cb    func([]byte)
	peer  *latencyWire
}

func latencyPair(delay time.Duration) (*latencyWire, *latencyWire) {
	a := &latencyWire{delay: delay}
	b := &latencyWire{delay: delay}
	a.peer, b.peer = b, a
	return a, b
}

func (w *latencyWire) Start() error          { return nil }
func (w *latencyWire) Stop() error           { return nil }
func (w *latencyWire) IsConnected() bool     { return !w.down.Load() }
func (w *latencyWire) Stats() TransportStats { return TransportStats{Connected: !w.down.Load()} }
func (w *latencyWire) Receive(cb func([]byte)) {
	w.mu.Lock()
	w.cb = cb
	w.mu.Unlock()
}
func (w *latencyWire) Send(p []byte) error {
	if w.down.Load() {
		return nil
	}
	w.sent.Add(1)
	cp := append([]byte(nil), p...)
	w.mu.Lock()
	d := w.delay
	peer := w.peer
	w.mu.Unlock()
	if peer == nil {
		return nil
	}
	go func() {
		if d > 0 {
			time.Sleep(d)
		}
		peer.mu.Lock()
		cb := peer.cb
		peer.mu.Unlock()
		if cb != nil {
			cb(cp)
		}
	}()
	return nil
}

func makeFlowIPv4(dstPort uint16) []byte {
	p := testIPv4(48, 6)
	p[12], p[13], p[14], p[15] = 10, 0, 0, 2
	p[16], p[17], p[18], p[19] = 1, 1, 1, 1
	binary.BigEndian.PutUint16(p[20:22], 40000+dstPort)
	binary.BigEndian.PutUint16(p[22:24], dstPort)
	return p
}

func delayedLinkedSessions(t *testing.T, specs []struct {
	name  string
	prio  int
	delay time.Duration
}) (client, exit *Session, cw, ew map[string]*latencyWire) {
	t.Helper()
	var err error
	client, err = NewSession(testParams, false)
	if err != nil {
		t.Fatal(err)
	}
	exit, err = NewSession(testParams, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{client, exit} {
		s.restartMin = 10 * time.Millisecond
		s.restartMax = 20 * time.Millisecond
		s.handshakeTimeout = 3 * time.Second
		s.keepaliveInterval = 100 * time.Millisecond
		s.linkTimeout = 400 * time.Millisecond
	}
	cw, ew = map[string]*latencyWire{}, map[string]*latencyWire{}
	for _, sp := range specs {
		a, b := latencyPair(sp.delay)
		cw[sp.name], ew[sp.name] = a, b
		if err := client.AddTransport(sp.name, a, testSessionSecret, testSessionCtx, sp.prio); err != nil {
			t.Fatal(err)
		}
		if err := exit.AddTransport(sp.name, b, testSessionSecret, testSessionCtx, sp.prio); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = client.Stop(); _ = exit.Stop() })
	return client, exit, cw, ew
}

func TestSessionPingMeasuresLatency(t *testing.T) {
	client, exit, _, _ := delayedLinkedSessions(t, []struct {
		name  string
		prio  int
		delay time.Duration
	}{
		{"fast", 100, 2 * time.Millisecond},
		{"slow", 50, 45 * time.Millisecond},
	})
	startPair(t, client, exit)
	client.PingAll()

	eventually(t, "ping metrics for both links", func() bool {
		m := client.TransportMetrics()
		var fastPing, slowPing int64 = -1, -1
		for _, l := range m.Links {
			if l.Name == "fast" {
				fastPing = l.PingMs
			}
			if l.Name == "slow" {
				slowPing = l.PingMs
			}
		}
		return fastPing > 0 && slowPing > fastPing+30
	})
}

func TestSessionRoutingManual(t *testing.T) {
	client, exit, cw, _ := delayedLinkedSessions(t, []struct {
		name  string
		prio  int
		delay time.Duration
	}{
		{"primary", 100, 2 * time.Millisecond},
		{"backup", 50, 2 * time.Millisecond},
	})
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)

	if err := client.SetRoutingMode(RoutingManual, "backup"); err != nil {
		t.Fatal(err)
	}
	if a := client.ActiveTransport(); a != "backup" {
		t.Fatalf("ActiveTransport = %q, want backup", a)
	}
	beforeBackup := cw["backup"].sent.Load()
	beforePrimary := cw["primary"].sent.Load()
	for i := 0; i < 10; i++ {
		if err := client.Send(makeFlowIPv4(uint16(1000 + i))); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "manual packets on backup", func() bool {
		return cw["backup"].sent.Load() > beforeBackup && got.Load() >= 10
	})
	if cw["primary"].sent.Load() != beforePrimary {
		// Allow at most 1 keepalive ping if any, so ensure ActiveTransports is strictly backup.
		if active := client.ActiveTransports(); len(active) != 1 || active[0] != "backup" {
			t.Fatalf("ActiveTransports = %v, want [backup]", active)
		}
	}

	if err := client.SetRoutingMode(RoutingManual, "primary"); err != nil {
		t.Fatal(err)
	}
	if a := client.ActiveTransport(); a != "primary" {
		t.Fatalf("after switch ActiveTransport = %q, want primary", a)
	}
}

func TestSessionRoutingAggregate(t *testing.T) {
	client, exit, cw, _ := delayedLinkedSessions(t, []struct {
		name  string
		prio  int
		delay time.Duration
	}{
		{"link1", 100, 2 * time.Millisecond},
		{"link2", 20, 2 * time.Millisecond},
	})
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)

	if err := client.SetRoutingMode(RoutingAggregate, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both links active in aggregate mode", func() bool {
		return len(client.ActiveTransports()) == 2
	})

	b1, b2 := cw["link1"].sent.Load(), cw["link2"].sent.Load()
	for i := 0; i < 40; i++ {
		if err := client.Send(makeFlowIPv4(uint16(2000 + i))); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "aggregate traffic spread across both links", func() bool {
		return cw["link1"].sent.Load() > b1 && cw["link2"].sent.Load() > b2 && got.Load() >= 40
	})
}

func TestSessionRoutingBalancer(t *testing.T) {
	client, exit, cw, _ := delayedLinkedSessions(t, []struct {
		name  string
		prio  int
		delay time.Duration
	}{
		{"slow-high-prio", 100, 50 * time.Millisecond},
		{"fast-low-prio", 10, 2 * time.Millisecond},
	})
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)

	if err := client.SetRoutingMode(RoutingBalancer, ""); err != nil {
		t.Fatal(err)
	}
	client.PingAll()

	eventually(t, "balancer picks lower-RTT link", func() bool {
		active := client.ActiveTransports()
		return len(active) == 1 && active[0] == "fast-low-prio"
	})

	// Simulate fast link going down -> balancer falls back to slow link.
	cw["fast-low-prio"].down.Store(true)
	eventually(t, "balancer fails over when fast link drops", func() bool {
		active := client.ActiveTransports()
		return len(active) == 1 && active[0] == "slow-high-prio"
	})
}

func TestSessionSpeedTestTransport(t *testing.T) {
	client, exit, _, _ := linkedSessions(t, "direct")
	startPair(t, client, exit)

	if err := client.SpeedTestTransport("direct"); err != nil {
		t.Fatalf("SpeedTestTransport failed: %v", err)
	}
	m := client.TransportMetrics()
	if len(m.Links) != 1 {
		t.Fatalf("links = %d, want 1", len(m.Links))
	}
	l := m.Links[0]
	if l.ProbeUpBps == 0 || l.ProbeDownBps == 0 || l.Probing {
		t.Fatalf("unexpected probe telemetry: up=%d down=%d probing=%v", l.ProbeUpBps, l.ProbeDownBps, l.Probing)
	}
}
