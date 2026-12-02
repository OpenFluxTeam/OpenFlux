package mobile

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
)

// route tracks which carrier the running connection uses, for the UI.
var route struct {
	mu      sync.Mutex
	session *transport.Session
	types   map[string]string // Session transport name -> type
	classic string            // type in classic single-transport mode
}

func setSessionRoute(s *transport.Session, types map[string]string) {
	route.mu.Lock()
	route.session, route.types, route.classic = s, types, ""
	route.mu.Unlock()
}

func setClassicRoute(transportType string) {
	route.mu.Lock()
	route.session, route.types, route.classic = nil, nil, transportType
	route.mu.Unlock()
}

func clearRoute() { setClassicRoute("") }

// CurrentTransport returns the type of the carrier traffic currently goes
// through ("direct", "yandex", ...), or "" when nothing is connected. In
// Session mode it follows failover between carriers.
func CurrentTransport() string {
	route.mu.Lock()
	s, types, classic := route.session, route.types, route.classic
	route.mu.Unlock()
	if s != nil {
		name := s.ActiveTransport()
		if t := types[name]; t != "" {
			return t
		}
		return name
	}
	if classic != "" && (IsConnected() || ProxyIsConnected() || ExitIsConnected()) {
		return classic
	}
	return ""
}

// CurrentTransports names every carrier traffic currently goes through,
// joined by ",": several in Session mode when they share the highest
// priority. Session carriers go by name ("boards", "boards-2"), a classic
// connection by its type; "" when nothing is connected.
func CurrentTransports() string {
	route.mu.Lock()
	s, classic := route.session, route.classic
	route.mu.Unlock()
	if s != nil {
		return strings.Join(s.ActiveTransports(), ",")
	}
	if classic != "" && (IsConnected() || ProxyIsConnected() || ExitIsConnected()) {
		return classic
	}
	return ""
}

// ConnectionMode says how traffic currently goes: "session" (the
// authenticated Session), "classic" (the exit does not answer the Session
// handshake: an older or classic node, or it has not answered yet), or ""
// (not connected / no key).
func ConnectionMode() string {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.Mode()
}

// TransportMetricsJSON returns per-transport status, RTT ping, live throughput,
// and active routing mode as JSON (matching ipc.StatusPayload's transport fields).
func TransportMetricsJSON() string {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	if s == nil {
		return ""
	}
	m := s.TransportMetrics()
	infos := make([]ipc.TransportStatusInfo, 0, len(m.Links))
	for _, l := range m.Links {
		infos = append(infos, ipc.TransportStatusInfo{
			Name:         l.Name,
			Type:         l.Type,
			Connected:    l.Connected,
			Heard:        l.Heard,
			Active:       l.Active,
			PingMs:       l.PingMs,
			RxBps:        l.RxBps,
			TxBps:        l.TxBps,
			BytesIn:      l.BytesIn,
			BytesOut:     l.BytesOut,
			ProbeUpBps:   l.ProbeUpBps,
			ProbeDownBps: l.ProbeDownBps,
			Probing:      l.Probing,
			Priority:     l.Priority,
		})
	}
	out := struct {
		RoutingMode string                    `json:"routing_mode"`
		Selected    string                    `json:"selected,omitempty"`
		Transports  []ipc.TransportStatusInfo `json:"transports"`
	}{
		RoutingMode: string(m.RoutingMode),
		Selected:    m.Selected,
		Transports:  infos,
	}
	b, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(b)
}

// SetRoutingMode changes the active Session's routing policy ("priority",
// "manual", "aggregate", "balancer") and optional selected carrier.
// Returns "" on success or an error message.
func SetRoutingMode(mode, selected string) string {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	if s == nil {
		return "Сессия не запущена"
	}
	rm, err := transport.ParseRoutingMode(mode)
	if err != nil {
		return err.Error()
	}
	if err := s.SetRoutingMode(rm, selected); err != nil {
		return err.Error()
	}
	return ""
}

// PingTransports triggers an immediate RTT ping probe on the named transport,
// or on all started transports when name is "".
func PingTransports(name string) {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	if s == nil {
		return
	}
	if name == "" {
		go s.PingAll()
	} else {
		go func() { _ = s.PingTransport(name) }()
	}
}

// SpeedTestTransport runs an active upload+download bandwidth test on the named
// transport (or sequentially on all connected transports when name is "").
func SpeedTestTransport(name string) {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	if s == nil {
		return
	}
	go func() { _ = s.SpeedTestTransport(name) }()
}
