package transport

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// RoutingMode controls how a Session selects among its live transports.
type RoutingMode string

const (
	// RoutingPriority preserves the legacy priority-group behavior (highest priority group, flow-hashed).
	RoutingPriority RoutingMode = "priority"
	// RoutingManual pins all traffic to a single user-selected transport.
	RoutingManual RoutingMode = "manual"
	// RoutingAggregate combines all live transports simultaneously using RTT-weighted flow hashing.
	RoutingAggregate RoutingMode = "aggregate"
	// RoutingBalancer automatically routes traffic through the single best live transport (lowest RTT with hysteresis).
	RoutingBalancer RoutingMode = "balancer"
)

// ParseRoutingMode normalizes a mode string; empty defaults to RoutingPriority.
func ParseRoutingMode(s string) (RoutingMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "priority":
		return RoutingPriority, nil
	case "manual":
		return RoutingManual, nil
	case "aggregate":
		return RoutingAggregate, nil
	case "balancer":
		return RoutingBalancer, nil
	default:
		return "", fmt.Errorf("unknown routing mode %q (want priority|manual|aggregate|balancer)", s)
	}
}

func normalizeRoutingMode(m RoutingMode) RoutingMode {
	if m == "" {
		return RoutingPriority
	}
	return m
}

// LinkMetrics is a point-in-time snapshot of one Session carrier's health, ping, and throughput.
type LinkMetrics struct {
	Name         string
	Type         string
	Connected    bool
	Heard        bool
	Active       bool
	PingMs       int64
	RxBps        uint64
	TxBps        uint64
	BytesIn      uint64
	BytesOut     uint64
	ProbeUpBps   uint64
	ProbeDownBps uint64
	Probing      bool
	Priority     int
}

// SessionMetrics summarizes the Session's current routing state and all attached links.
type SessionMetrics struct {
	RoutingMode RoutingMode
	Selected    string
	Links       []LinkMetrics
}

// SetLinkType records the declared registry type ("direct", "yandex", "mailru", ...) for name.
func (s *Session) SetLinkType(name, typ string) {
	if typ == "" {
		return
	}
	s.mu.Lock()
	if l, ok := s.links[name]; ok {
		l.linkType = typ
	}
	s.mu.Unlock()
}

func inferLinkType(name string, raw Transport) string {
	base := name
	if i := strings.IndexByte(name, '-'); i > 0 {
		base = name[:i]
	}
	switch base {
	case "direct", "yandex", "vyandex", "boards", "mailru", "cupsonline", "avito", "telemost", "oneme", "script":
		return base
	}
	switch raw.(type) {
	case *DirectTransport:
		return "direct"
	}
	return base
}

// SetRoutingMode switches the session's active selection policy without tearing down links.
// In RoutingManual, selected names the target link (if non-empty, it must exist in the session).
func (s *Session) SetRoutingMode(mode RoutingMode, selected string) error {
	norm, err := ParseRoutingMode(string(mode))
	if err != nil {
		return err
	}
	s.mu.Lock()
	if norm == RoutingManual && selected != "" {
		if _, ok := s.links[selected]; !ok {
			s.mu.Unlock()
			return fmt.Errorf("session: unknown transport %q", selected)
		}
	}
	s.routingMode = norm
	if norm == RoutingManual {
		if selected != "" {
			s.selected = selected
		} else if s.selected == "" && len(s.order) > 0 {
			s.selected = s.order[0]
		}
	} else if selected != "" {
		s.selected = selected
	}
	ready := s.ready && !s.stopped
	target := s.selected
	s.mu.Unlock()

	utils.Infof("[SESSION] routing mode=%s selected=%q", norm, target)
	if ready {
		if norm == RoutingManual && target != "" {
			go func() { _ = s.PingTransport(target) }()
		} else if norm == RoutingBalancer || norm == RoutingAggregate {
			go s.PingAll()
		}
	}
	return nil
}

// RoutingMode returns the session's current routing mode and selected/best link name.
func (s *Session) RoutingMode() (RoutingMode, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode := normalizeRoutingMode(s.routingMode)
	sel := s.selected
	if mode == RoutingBalancer && s.balancerBest != "" {
		sel = s.balancerBest
	}
	return mode, sel
}

// activeLinksLocked resolves which live links carry IPv4 traffic under the active RoutingMode.
// Caller holds s.mu.
func (s *Session) activeLinksLocked(live []*transportLink) []*transportLink {
	switch normalizeRoutingMode(s.routingMode) {
	case RoutingManual:
		if s.selected != "" {
			if l, ok := s.links[s.selected]; ok && s.connectedLocked(l) {
				return []*transportLink{l}
			}
		}
		if len(live) > 0 {
			return live[:1:1]
		}
		return nil
	case RoutingAggregate:
		return live
	case RoutingBalancer:
		if len(live) == 0 {
			return nil
		}
		best := pickBalancerBest(live, s.balancerBest)
		s.balancerBest = best.name
		return []*transportLink{best}
	default: // RoutingPriority
		return topLinks(live)
	}
}

func linkScore(l *transportLink) time.Duration {
	if l.ewmaRTT > 0 {
		return l.ewmaRTT
	}
	return 500 * time.Millisecond
}

func pickBalancerBest(live []*transportLink, current string) *transportLink {
	var cur *transportLink
	best := live[0]
	for _, l := range live {
		if l.name == current {
			cur = l
		}
		if betterLink(l, best) {
			best = l
		}
	}
	if cur == nil || cur == best {
		return best
	}
	// Apply hysteresis so minor RTT jitter does not flap connections.
	if cur.ewmaRTT == 0 && best.ewmaRTT > 0 {
		return best
	}
	if cur.ewmaRTT > 0 && best.ewmaRTT > 0 {
		if best.ewmaRTT < cur.ewmaRTT*85/100 && cur.ewmaRTT-best.ewmaRTT >= 15*time.Millisecond {
			return best
		}
		return cur
	}
	return cur
}

func betterLink(a, b *transportLink) bool {
	sa, sb := linkScore(a), linkScore(b)
	if sa != sb {
		return sa < sb
	}
	if a.probeDownBps != b.probeDownBps {
		return a.probeDownBps > b.probeDownBps
	}
	return a.priority > b.priority
}

func chooseLinkLocked(active []*transportLink, mode RoutingMode, key flowKeyBytes) *transportLink {
	if len(active) == 1 {
		return active[0]
	}
	h := flowHashBytes(key)
	if mode != RoutingAggregate {
		return active[int(h%uint64(len(active)))]
	}
	total := 0
	weights := make([]int, len(active))
	for i, l := range active {
		w := 10
		if l.ewmaRTT > 0 {
			ms := int(l.ewmaRTT.Milliseconds())
			if ms < 10 {
				ms = 10
			}
			w = 1000 / ms
			if w < 1 {
				w = 1
			} else if w > 100 {
				w = 100
			}
		}
		weights[i] = w
		total += w
	}
	if total <= 0 {
		return active[int(h%uint64(len(active)))]
	}
	pick := int(h % uint64(total))
	acc := 0
	for i, w := range weights {
		acc += w
		if pick < acc {
			return active[i]
		}
	}
	return active[0]
}

// sendPing sends an RTT-stamped SubtypeLinkPing over link.
func (s *Session) sendPing(link *transportLink) error {
	if link == nil {
		return errors.New("session: nil link")
	}
	id := s.nextPingID.Add(1)
	now := time.Now()
	var buf [16]byte
	binary.BigEndian.PutUint64(buf[0:8], id)
	binary.BigEndian.PutUint64(buf[8:16], uint64(now.UnixNano()))

	s.mu.Lock()
	if s.stopped || !s.ready || !link.started || link.dead {
		s.mu.Unlock()
		return ErrNegotiationPending
	}
	link.lastPingSent = now
	link.pendingPingID = id
	link.pingStart = now
	s.mu.Unlock()

	return s.sendControlVia(link, control.SubtypeLinkPing, buf[:])
}

// recordPongLocked updates peerKeepalive and RTT metrics when SubtypeLinkPong arrives.
// Caller holds s.mu.
func (s *Session) recordPongLocked(link *transportLink, payload []byte) {
	s.peerKeepalive = true
	now := time.Now()
	link.lastPong = now

	var rtt time.Duration = -1
	if len(payload) >= 16 {
		id := binary.BigEndian.Uint64(payload[0:8])
		sentNano := int64(binary.BigEndian.Uint64(payload[8:16]))
		if id == link.pendingPingID && !link.pingStart.IsZero() {
			rtt = now.Sub(link.pingStart)
		} else if sentNano > 0 && sentNano <= now.UnixNano() {
			rtt = time.Duration(now.UnixNano() - sentNano)
		}
	} else if !link.lastPingSent.IsZero() {
		rtt = now.Sub(link.lastPingSent)
	}
	if rtt < 0 {
		return
	}
	if rtt == 0 {
		rtt = time.Microsecond
	}
	link.lastRTT = rtt
	if link.ewmaRTT == 0 {
		link.ewmaRTT = rtt
	} else {
		link.ewmaRTT = time.Duration(0.7*float64(link.ewmaRTT) + 0.3*float64(rtt))
	}
}

// PingTransport immediately sends an RTT ping probe on the named transport.
func (s *Session) PingTransport(name string) error {
	s.mu.Lock()
	link, ok := s.links[name]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("session: transport %q not found", name)
	}
	return s.sendPing(link)
}

// PingAll sends an RTT ping probe across every started non-dead transport.
func (s *Session) PingAll() {
	s.mu.Lock()
	if !s.ready || s.stopped {
		s.mu.Unlock()
		return
	}
	targets := make([]*transportLink, 0, len(s.order))
	for _, name := range s.order {
		if l := s.links[name]; l != nil && l.started && !l.dead {
			targets = append(targets, l)
		}
	}
	s.mu.Unlock()
	for _, l := range targets {
		_ = s.sendPing(l)
	}
}

// TransportMetrics returns a snapshot of every carrier's state, RTT, and live throughput.
func (s *Session) TransportMetrics() SessionMetrics {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	mode := normalizeRoutingMode(s.routingMode)
	sel := s.selected
	if mode == RoutingBalancer && s.balancerBest != "" {
		sel = s.balancerBest
	}

	activeSet := make(map[string]bool)
	if s.ready && !s.stopped {
		for _, l := range s.activeLinksLocked(s.liveLinksLocked()) {
			activeSet[l.name] = true
		}
	}

	links := make([]LinkMetrics, 0, len(s.order))
	for _, name := range s.order {
		l := s.links[name]
		if l == nil {
			continue
		}
		st := l.batched.Stats()
		if !l.prevSampleAt.IsZero() {
			dt := now.Sub(l.prevSampleAt).Seconds()
			if dt >= 0.2 {
				if st.BytesReceived >= l.prevBytesIn {
					l.rxBps = uint64(float64(st.BytesReceived-l.prevBytesIn) / dt)
				}
				if st.BytesSent >= l.prevBytesOut {
					l.txBps = uint64(float64(st.BytesSent-l.prevBytesOut) / dt)
				}
				l.prevBytesIn = st.BytesReceived
				l.prevBytesOut = st.BytesSent
				l.prevSampleAt = now
			}
		} else {
			l.prevBytesIn = st.BytesReceived
			l.prevBytesOut = st.BytesSent
			l.prevSampleAt = now
		}

		heard := s.heardLocked(l)
		var pingMs int64 = -1
		if heard && l.ewmaRTT > 0 {
			pingMs = l.ewmaRTT.Milliseconds()
			if pingMs == 0 {
				pingMs = 1
			}
		}
		links = append(links, LinkMetrics{
			Name:         l.name,
			Type:         l.linkType,
			Connected:    s.connectedLocked(l),
			Heard:        heard,
			Active:       activeSet[l.name],
			PingMs:       pingMs,
			RxBps:        l.rxBps,
			TxBps:        l.txBps,
			BytesIn:      st.BytesReceived,
			BytesOut:     st.BytesSent,
			ProbeUpBps:   l.probeUpBps,
			ProbeDownBps: l.probeDownBps,
			Probing:      l.probing,
			Priority:     l.priority,
		})
	}
	return SessionMetrics{
		RoutingMode: mode,
		Selected:    sel,
		Links:       links,
	}
}

// ---- active speed test (SubtypeSpeedProbe / SubtypeSpeedResult) ----

const (
	speedProbeHdrSize  = 1 + 8 + 4
	speedFlagFinal     = byte(1 << 0)
	speedFlagWantEcho  = byte(1 << 1)
	speedFlagEcho      = byte(1 << 2)
	speedProbeMaxDur   = 2 * time.Second
	speedProbeWaitMax  = 25 * time.Second
)

type rxSpeedProbe struct {
	linkName  string
	startedAt time.Time
	bytes     uint64
}

type speedProbeReport struct {
	upBps   uint64
	downBps uint64
	hasUp   bool
	hasDown bool
}

type speedResultJSON struct {
	ProbeID    uint64 `json:"probe_id"`
	Bytes      uint64 `json:"bytes"`
	DurationMs int64  `json:"duration_ms"`
	Bps        uint64 `json:"bps"`
}

// SpeedTestTransport runs an active upload+download bandwidth test over the named transport,
// or sequentially over all connected transports if name == "".
func (s *Session) SpeedTestTransport(name string) error {
	if name == "" {
		s.mu.Lock()
		var targets []string
		for _, n := range s.order {
			if l := s.links[n]; l != nil && s.connectedLocked(l) {
				targets = append(targets, n)
			}
		}
		s.mu.Unlock()
		if len(targets) == 0 {
			return errors.New("session: no connected transports to speed-test")
		}
		var firstErr error
		for _, n := range targets {
			if err := s.SpeedTestTransport(n); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}

	s.mu.Lock()
	link, ok := s.links[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("session: transport %q not found", name)
	}
	if !s.ready || s.stopped || !s.connectedLocked(link) {
		s.mu.Unlock()
		return fmt.Errorf("session: transport %q is not connected", name)
	}
	if link.probing {
		s.mu.Unlock()
		return nil
	}
	link.probing = true
	chunkSize, totalBytes := probeSizing(link)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		link.probing = false
		s.mu.Unlock()
	}()

	probeID := s.nextProbeID.Add(1)
	ch := make(chan speedProbeReport, 4)
	s.probeMu.Lock()
	if s.txProbes == nil {
		s.txProbes = make(map[uint64]chan speedProbeReport)
	}
	s.txProbes[probeID] = ch
	s.probeMu.Unlock()
	defer func() {
		s.probeMu.Lock()
		delete(s.txProbes, probeID)
		s.probeMu.Unlock()
	}()

	if err := s.sendSpeedBurst(link, probeID, speedFlagWantEcho, chunkSize, totalBytes); err != nil {
		return err
	}

	deadline := time.NewTimer(speedProbeWaitMax)
	defer deadline.Stop()
	var gotUp, gotDown bool
	for !(gotUp && gotDown) {
		select {
		case <-s.done:
			return errors.New("session stopped")
		case rep := <-ch:
			if rep.hasUp {
				gotUp = true
				s.mu.Lock()
				link.probeUpBps = rep.upBps
				s.mu.Unlock()
			}
			if rep.hasDown {
				gotDown = true
				s.mu.Lock()
				link.probeDownBps = rep.downBps
				s.mu.Unlock()
			}
		case <-deadline.C:
			if gotUp || gotDown {
				return nil
			}
			return fmt.Errorf("session: speed test timed out on %q", name)
		}
	}
	return nil
}

func probeSizing(l *transportLink) (chunkSize int, totalBytes int) {
	if l.batched != nil && l.batched.maxBatchBytes <= 4096 {
		return 1024, 64 * 1024
	}
	if l.ewmaRTT >= 60*time.Millisecond {
		return 1200, 64 * 1024
	}
	return 4096, 256 * 1024
}

func (s *Session) sendSpeedBurst(link *transportLink, probeID uint64, extraFlags byte, chunkSize, totalBytes int) error {
	payload := make([]byte, speedProbeHdrSize+chunkSize)
	// Fill with incompressible pseudo-random bytes so zstd does not collapse the probe.
	var x uint64 = 0x9e3779b97f4a7c15 ^ probeID
	for i := speedProbeHdrSize; i < len(payload); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], x)
		copy(payload[i:], tmp[:min(8, len(payload)-i)])
	}

	started := time.Now()
	sent := 0
	var seq uint32
	for sent < totalBytes {
		select {
		case <-s.done:
			return errors.New("session stopped")
		default:
		}
		rem := totalBytes - sent
		n := chunkSize
		if rem < n {
			n = rem
		}
		pkt := payload[:speedProbeHdrSize+n]
		isFinal := sent+n >= totalBytes || time.Since(started) >= speedProbeMaxDur
		var flags byte = extraFlags & (speedFlagWantEcho | speedFlagEcho)
		if isFinal {
			flags |= speedFlagFinal
		}
		pkt[0] = flags
		binary.BigEndian.PutUint64(pkt[1:9], probeID)
		binary.BigEndian.PutUint32(pkt[9:13], seq)
		if err := s.sendControlBulkVia(link, control.SubtypeSpeedProbe, pkt); err != nil {
			return err
		}
		sent += n
		seq++
		if isFinal {
			break
		}
	}
	// Send one redundant empty FIN marker after a brief pause in case a lossy
	// WAN relay drops the tail chunk before the peer finalizes the probe.
	select {
	case <-s.done:
		return errors.New("session stopped")
	case <-time.After(100 * time.Millisecond):
	}
	fin := make([]byte, speedProbeHdrSize)
	fin[0] = (extraFlags & (speedFlagWantEcho | speedFlagEcho)) | speedFlagFinal
	binary.BigEndian.PutUint64(fin[1:9], probeID)
	binary.BigEndian.PutUint32(fin[9:13], seq)
	_ = s.sendControlVia(link, control.SubtypeSpeedProbe, fin)
	return nil
}

func (s *Session) handleSpeedProbe(link *transportLink, payload []byte) {
	if len(payload) < speedProbeHdrSize {
		return
	}
	flags := payload[0]
	probeID := binary.BigEndian.Uint64(payload[1:9])
	dataLen := uint64(len(payload) - speedProbeHdrSize)
	now := time.Now()

	s.probeMu.Lock()
	if s.rxProbes == nil {
		s.rxProbes = make(map[uint64]*rxSpeedProbe)
	}
	st, ok := s.rxProbes[probeID]
	if !ok {
		if flags&speedFlagFinal != 0 && dataLen == 0 {
			s.probeMu.Unlock()
			return
		}
		st = &rxSpeedProbe{linkName: link.name, startedAt: now}
		s.rxProbes[probeID] = st
	}
	st.bytes += dataLen
	var finishedBytes uint64
	var elapsed time.Duration
	if flags&speedFlagFinal != 0 {
		finishedBytes = st.bytes
		elapsed = now.Sub(st.startedAt)
		if elapsed < time.Millisecond {
			elapsed = time.Millisecond
		}
		delete(s.rxProbes, probeID)
	}
	ch := s.txProbes[probeID]
	s.probeMu.Unlock()

	if flags&speedFlagFinal == 0 {
		return
	}
	bps := uint64(float64(finishedBytes) / elapsed.Seconds())
	if flags&speedFlagEcho != 0 {
		if ch != nil {
			select {
			case ch <- speedProbeReport{downBps: bps, hasDown: true}:
			default:
			}
		}
		return
	}

	res := speedResultJSON{
		ProbeID:    probeID,
		Bytes:      finishedBytes,
		DurationMs: elapsed.Milliseconds(),
		Bps:        bps,
	}
	if body, err := json.Marshal(res); err == nil {
		_ = s.sendControlVia(link, control.SubtypeSpeedResult, body)
	}
	if flags&speedFlagWantEcho != 0 {
		s.mu.Lock()
		chunkSize, totalCap := probeSizing(link)
		s.mu.Unlock()
		echoBytes := int(min(finishedBytes, uint64(totalCap)))
		if echoBytes < chunkSize {
			echoBytes = chunkSize
		}
		go func() {
			_ = s.sendSpeedBurst(link, probeID, speedFlagEcho, chunkSize, echoBytes)
		}()
	}
}

func (s *Session) handleSpeedResult(link *transportLink, payload []byte) {
	var res speedResultJSON
	if err := json.Unmarshal(payload, &res); err != nil {
		return
	}
	s.probeMu.Lock()
	ch := s.txProbes[res.ProbeID]
	s.probeMu.Unlock()
	if ch != nil {
		select {
		case ch <- speedProbeReport{upBps: res.Bps, hasUp: true}:
		default:
		}
	}
}
