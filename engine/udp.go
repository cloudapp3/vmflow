package engine

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudapp3/vmflow/dnsresolver"
)

const (
	// DefaultUDPRuleMaxSessions is the per-rule fallback when max_conn is zero.
	// Each UDP session owns a socket and receive goroutine, so zero cannot mean
	// unbounded without exposing the process to trivial resource exhaustion.
	DefaultUDPRuleMaxSessions = DefaultUDPGlobalMaxSessions

	udpMaxDatagramSize     = 64 * 1024
	udpReadTimeout         = 5 * time.Second
	udpWriteTimeout        = time.Second
	udpUploadQueueCapacity = 64
	udpUploadQueueMaxBytes = udpMaxDatagramSize

	defaultUDPTargetCacheTTL       = 30 * time.Second
	defaultUDPTargetResolveTimeout = 2 * time.Second
	defaultUDPTargetRetryCooldown  = 2 * time.Second
)

type udpRunner struct {
	rule      Rule
	stats     boundRuleStats
	traffic   *ruleTrafficController
	resolver  *dnsresolver.Resolver
	target    *net.UDPAddr
	ipMatcher *sourceIPMatcher
	policyErr error

	dynamicEndpoint  string
	resolvedTarget   atomic.Pointer[net.UDPAddr]
	targetExpiresAt  atomic.Int64
	targetRetryAfter atomic.Int64
	resolvingTarget  atomic.Bool
	resolveMu        sync.Mutex
	targetTTL        time.Duration
	resolveTimeout   time.Duration
	retryCooldown    time.Duration
	now              func() time.Time
	lookupUDPAddr    func(context.Context, string, string) (*net.UDPAddr, error)

	ctx    context.Context
	cancel context.CancelFunc
	ln     *net.UDPConn

	mu       sync.Mutex
	sessions map[netip.AddrPort]*udpSession
	budget   *udpSessionBudget
	wg       sync.WaitGroup

	clientWriteMu    sync.Mutex
	clientWriteUntil time.Time
}

type udpSession struct {
	targetConn   *net.UDPConn
	dialedTarget *net.UDPAddr
	clientAddr   netip.AddrPort
	lastSeen     atomic.Int64
	closed       atomic.Bool
	readUntil    time.Time
	writeUntil   time.Time
	ctx          context.Context
	cancel       context.CancelFunc
	budget       *udpSessionBudget

	uploadLimiter   *rateLimiter
	downloadLimiter *rateLimiter
	uploadQueue     chan *udpQueuedPacket
	queuedBytes     atomic.Int64
	pendingDownload atomic.Int64
}

type udpQueuedPacket struct {
	data           []byte
	poolClass      int
	accountedBytes int64
}

var udpPacketPools = [...]sync.Pool{
	{New: func() any { return &udpQueuedPacket{data: make([]byte, 256), poolClass: 0} }},
	{New: func() any { return &udpQueuedPacket{data: make([]byte, 1024), poolClass: 1} }},
	{New: func() any { return &udpQueuedPacket{data: make([]byte, 4096), poolClass: 2} }},
	{New: func() any { return &udpQueuedPacket{data: make([]byte, 16*1024), poolClass: 3} }},
	{New: func() any { return &udpQueuedPacket{data: make([]byte, udpMaxDatagramSize), poolClass: 4} }},
}

// Keeping this buffer off the goroutine stack avoids the next stack-size class
// (about 128 KiB per active session) while retaining full-size UDP datagrams.
var udpReadBufferPool = sync.Pool{
	New: func() any { return new([udpMaxDatagramSize]byte) },
}

func newUDPRunner(rule Rule, collector *Collector) Runner {
	return newUDPRunnerWithTrafficAndResolver(rule, collector, newUDPSessionBudget(DefaultUDPGlobalMaxSessions), newRuleTrafficController(rule, nil), nil)
}

func newUDPRunnerWithBudget(rule Rule, collector *Collector, budget *udpSessionBudget) Runner {
	return newUDPRunnerWithTrafficAndResolver(rule, collector, budget, newRuleTrafficController(rule, nil), nil)
}

func newUDPRunnerWithTraffic(rule Rule, collector *Collector, budget *udpSessionBudget, traffic *ruleTrafficController) Runner {
	return newUDPRunnerWithTrafficAndResolver(rule, collector, budget, traffic, nil)
}

func newUDPRunnerWithTrafficAndResolver(rule Rule, collector *Collector, budget *udpSessionBudget, traffic *ruleTrafficController, resolver *dnsresolver.Resolver) Runner {
	ctx, cancel := context.WithCancel(context.Background())
	matcher, policyErr := compileSourceIPMatcher(rule.SourceIPMode, rule.SourceIPs)
	if budget == nil {
		budget = newUDPSessionBudget(DefaultUDPGlobalMaxSessions)
	}
	if resolver == nil {
		resolver = dnsresolver.New()
	}
	return &udpRunner{
		rule:           rule,
		stats:          collector.bindRule(rule.RuleID),
		traffic:        traffic,
		resolver:       resolver,
		ipMatcher:      matcher,
		policyErr:      policyErr,
		targetTTL:      defaultUDPTargetCacheTTL,
		resolveTimeout: defaultUDPTargetResolveTimeout,
		retryCooldown:  defaultUDPTargetRetryCooldown,
		now:            time.Now,
		ctx:            ctx,
		cancel:         cancel,
		sessions:       make(map[netip.AddrPort]*udpSession),
		budget:         budget,
	}
}

func (runner *udpRunner) Start() error {
	if runner.policyErr != nil {
		return runner.policyErr
	}
	listenHost := strings.Trim(strings.TrimSpace(runner.rule.ListenAddr), "[]")
	listenAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(listenHost, strconv.Itoa(runner.rule.ListenPort)))
	if err != nil {
		return err
	}

	targetHost := strings.Trim(strings.TrimSpace(runner.rule.TargetAddr), "[]")
	targetEndpoint := net.JoinHostPort(targetHost, strconv.Itoa(runner.rule.TargetPort))
	var staticTarget *net.UDPAddr
	if _, parseErr := netip.ParseAddr(targetHost); parseErr == nil {
		staticTarget, err = net.ResolveUDPAddr("udp", targetEndpoint)
		if err != nil {
			return err
		}
	}

	conn, err := net.ListenUDP("udp", listenAddr)
	if err != nil {
		return err
	}
	runner.ln = conn
	if staticTarget != nil {
		runner.target = staticTarget
		runner.dynamicEndpoint = ""
	} else {
		runner.dynamicEndpoint = targetEndpoint
		if warmErr := runner.refreshDynamicTarget(false); warmErr != nil {
			slog.Default().Warn(
				"initial UDP target resolution failed; will retry on incoming traffic",
				"component", "engine",
				"protocol", "udp",
				"rule_id", runner.rule.RuleID,
				"target", targetEndpoint,
				"error", warmErr,
			)
		}
	}

	runner.wg.Add(2)
	go runner.readLoop()
	go runner.cleanupLoop()
	return nil
}

func (runner *udpRunner) Stop() {
	runner.mu.Lock()
	runner.cancel()
	for key, session := range runner.sessions {
		runner.closeSessionLocked(key, session)
	}
	runner.mu.Unlock()
	if runner.ln != nil {
		_ = runner.ln.Close()
	}
	runner.wg.Wait()
}

func (runner *udpRunner) nowTime() time.Time {
	if runner.now != nil {
		return runner.now()
	}
	return time.Now()
}

func (runner *udpRunner) effectiveTargetTTL() time.Duration {
	if runner.targetTTL > 0 {
		return runner.targetTTL
	}
	return defaultUDPTargetCacheTTL
}

func (runner *udpRunner) effectiveResolveTimeout() time.Duration {
	if runner.resolveTimeout > 0 {
		return runner.resolveTimeout
	}
	return defaultUDPTargetResolveTimeout
}

func (runner *udpRunner) effectiveRetryCooldown() time.Duration {
	if runner.retryCooldown > 0 {
		return runner.retryCooldown
	}
	return defaultUDPTargetRetryCooldown
}

func (runner *udpRunner) lookupTarget(ctx context.Context, network, endpoint string) (*net.UDPAddr, error) {
	if runner.lookupUDPAddr != nil {
		return runner.lookupUDPAddr(ctx, network, endpoint)
	}
	return runner.resolver.ResolveUDPAddr(ctx, network, endpoint)
}

func (runner *udpRunner) currentTargetAddr() *net.UDPAddr {
	if runner.dynamicEndpoint == "" {
		return runner.target
	}
	nowNano := runner.nowTime().UnixNano()
	if cached := runner.resolvedTarget.Load(); cached != nil {
		if nowNano >= runner.targetExpiresAt.Load() && nowNano >= runner.targetRetryAfter.Load() {
			runner.triggerAsyncTargetRefresh()
		}
		return cached
	}
	if nowNano < runner.targetRetryAfter.Load() {
		return nil
	}
	_ = runner.refreshDynamicTarget(true)
	return runner.resolvedTarget.Load()
}

func (runner *udpRunner) triggerAsyncTargetRefresh() {
	if !runner.resolvingTarget.CompareAndSwap(false, true) {
		return
	}
	runner.mu.Lock()
	if runner.ctx.Err() != nil {
		runner.mu.Unlock()
		runner.resolvingTarget.Store(false)
		return
	}
	runner.wg.Add(1)
	runner.mu.Unlock()

	go func() {
		defer runner.wg.Done()
		defer runner.resolvingTarget.Store(false)
		_ = runner.refreshDynamicTarget(true)
	}()
}

func (runner *udpRunner) refreshDynamicTarget(applyCooldown bool) error {
	runner.resolveMu.Lock()
	defer runner.resolveMu.Unlock()

	now := runner.nowTime()
	if cached := runner.resolvedTarget.Load(); cached != nil && now.UnixNano() < runner.targetExpiresAt.Load() {
		return nil
	}
	resolveCtx, cancel := context.WithTimeout(runner.ctx, runner.effectiveResolveTimeout())
	resolved, err := runner.lookupTarget(resolveCtx, "udp", runner.dynamicEndpoint)
	cancel()
	finishNow := runner.nowTime()
	if err != nil || resolved == nil {
		if applyCooldown {
			runner.targetRetryAfter.Store(finishNow.Add(runner.effectiveRetryCooldown()).UnixNano())
		}
		if err == nil {
			err = errors.New("resolved nil UDP target")
		}
		return err
	}
	cloned := cloneUDPAddr(resolved)
	previous := runner.resolvedTarget.Swap(cloned)
	runner.targetExpiresAt.Store(finishNow.Add(runner.effectiveTargetTTL()).UnixNano())
	runner.targetRetryAfter.Store(0)
	if previous != nil && !udpAddrEqual(previous, cloned) {
		runner.evictStaleTargetSessions(cloned)
	}
	return nil
}

func (runner *udpRunner) evictStaleTargetSessions(activeTarget *net.UDPAddr) {
	runner.mu.Lock()
	for key, session := range runner.sessions {
		if session.dialedTarget != nil && !udpAddrEqual(session.dialedTarget, activeTarget) {
			runner.closeSessionLocked(key, session)
		}
	}
	runner.mu.Unlock()
}

func cloneUDPAddr(addr *net.UDPAddr) *net.UDPAddr {
	if addr == nil {
		return nil
	}
	ipCopy := make(net.IP, len(addr.IP))
	copy(ipCopy, addr.IP)
	return &net.UDPAddr{IP: ipCopy, Port: addr.Port, Zone: addr.Zone}
}

func udpAddrEqual(left, right *net.UDPAddr) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Port == right.Port && left.Zone == right.Zone && left.IP.Equal(right.IP)
}

func (runner *udpRunner) readLoop() {
	defer runner.wg.Done()
	buf := make([]byte, udpMaxDatagramSize)
	for {
		n, clientAddr, err := runner.ln.ReadFromUDPAddrPort(buf)
		if err != nil {
			select {
			case <-runner.ctx.Done():
				return
			default:
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		runner.handlePacket(clientAddr, buf[:n])
	}
}

func (runner *udpRunner) handlePacket(clientAddr netip.AddrPort, payload []byte) {
	if !clientAddr.IsValid() {
		return
	}
	if runner.ipMatcher != nil && !runner.ipMatcher.allows(clientAddr.Addr()) {
		runner.stats.incSourceIPDenied()
		return
	}
	if runner.traffic.quotaBlocked() {
		runner.stats.addQuotaRejectedBytes(int64(len(payload)))
		return
	}
	targetAddr := runner.currentTargetAddr()
	key := clientAddr
	now := runner.nowTime().UnixNano()

	runner.mu.Lock()
	if runner.dynamicEndpoint != "" {
		if latest := runner.resolvedTarget.Load(); latest != nil {
			targetAddr = latest
		}
	}
	session, ok := runner.sessions[key]
	if ok && session.dialedTarget != nil && targetAddr != nil && !udpAddrEqual(session.dialedTarget, targetAddr) {
		runner.closeSessionLocked(key, session)
		session = nil
		ok = false
	}
	if !ok {
		select {
		case <-runner.ctx.Done():
			runner.mu.Unlock()
			return
		default:
		}
		if len(runner.sessions) >= runner.sessionLimit() || !runner.budget.tryAcquire() {
			runner.stats.incUDPSessionRejected()
			runner.mu.Unlock()
			return
		}
		if targetAddr == nil {
			runner.budget.release()
			runner.mu.Unlock()
			return
		}
		targetConn, err := net.DialUDP("udp", nil, targetAddr)
		if err != nil {
			runner.budget.release()
			runner.mu.Unlock()
			return
		}
		sessionCtx, sessionCancel := context.WithCancel(runner.ctx)
		session = &udpSession{
			targetConn:   targetConn,
			dialedTarget: targetAddr,
			clientAddr:   clientAddr,
			ctx:          sessionCtx,
			cancel:       sessionCancel,
			budget:       runner.budget,
		}
		if runner.rule.SpeedLimit > 0 {
			session.uploadLimiter = newRateLimiter(runner.rule.SpeedLimit)
			session.downloadLimiter = newRateLimiter(runner.rule.SpeedLimit)
		}
		if runner.rule.SpeedLimit > 0 || runner.traffic.rateLimited(trafficUpload) || runner.rule.TrafficQuota != nil {
			session.uploadQueue = make(chan *udpQueuedPacket, udpUploadQueueCapacity)
		}
		session.lastSeen.Store(now)
		runner.sessions[key] = session
		runner.stats.incConns()
		runner.wg.Add(1)
		go runner.readFromTarget(key, session)
		if session.uploadQueue != nil {
			runner.wg.Add(1)
			go runner.uploadLoop(key, session)
		}
	}
	session.lastSeen.Store(now)
	runner.mu.Unlock()

	if session.uploadQueue != nil {
		runner.enqueueUpload(session, payload)
		return
	}
	if err := runner.writeToTarget(session, payload); err != nil {
		runner.removeSession(key, session)
		return
	}
	runner.stats.addUpload(int64(len(payload)))
}

func (runner *udpRunner) sessionLimit() int {
	if runner.rule.MaxConn > 0 {
		return runner.rule.MaxConn
	}
	return DefaultUDPRuleMaxSessions
}

func (runner *udpRunner) enqueueUpload(session *udpSession, payload []byte) {
	accountedBytes := udpQueuedPacketCapacity(len(payload))
	for {
		queued := session.queuedBytes.Load()
		if queued+accountedBytes > udpUploadQueueMaxBytes {
			runner.stats.incUDPPacketsDropped()
			return
		}
		if session.queuedBytes.CompareAndSwap(queued, queued+accountedBytes) {
			break
		}
	}

	packet := acquireUDPQueuedPacket(payload)
	select {
	case <-session.ctx.Done():
		session.queuedBytes.Add(-packet.accountedBytes)
		releaseUDPQueuedPacket(packet)
	case session.uploadQueue <- packet:
	default:
		session.queuedBytes.Add(-packet.accountedBytes)
		runner.stats.incUDPPacketsDropped()
		releaseUDPQueuedPacket(packet)
	}
}

func (runner *udpRunner) uploadLoop(key netip.AddrPort, session *udpSession) {
	defer runner.wg.Done()
	defer runner.drainUploadQueue(session)
	for {
		select {
		case <-session.ctx.Done():
			return
		case packet := <-session.uploadQueue:
			payload := packet.data
			if err := session.uploadLimiter.wait(session.ctx, len(payload)); err != nil {
				session.queuedBytes.Add(-packet.accountedBytes)
				releaseUDPQueuedPacket(packet)
				return
			}
			if err := runner.traffic.wait(session.ctx, trafficUpload, len(payload)); err != nil {
				session.queuedBytes.Add(-packet.accountedBytes)
				releaseUDPQueuedPacket(packet)
				return
			}
			allowed, reservation, quotaErr := runner.traffic.reserve(int64(len(payload)), true)
			if quotaErr != nil {
				session.queuedBytes.Add(-packet.accountedBytes)
				releaseUDPQueuedPacket(packet)
				if errors.Is(quotaErr, ErrQuotaStatePersist) {
					// A persistence failure is not a quota decision; tearing
					// the session down beats silently blackholing datagrams
					// one at a time while the persist gate is up.
					runner.removeSession(key, session)
					return
				}
				runner.stats.addQuotaRejectedBytes(int64(len(payload)))
				continue
			}
			if allowed != int64(len(payload)) {
				runner.stats.addQuotaRejectedBytes(int64(len(payload)))
				session.queuedBytes.Add(-packet.accountedBytes)
				releaseUDPQueuedPacket(packet)
				continue
			}
			if err := runner.writeToTarget(session, payload); err != nil {
				if reservation != nil {
					reservation.finish(0)
				}
				session.queuedBytes.Add(-packet.accountedBytes)
				releaseUDPQueuedPacket(packet)
				runner.removeSession(key, session)
				return
			}
			if reservation != nil {
				reservation.finish(int64(len(payload)))
			}
			runner.stats.addUpload(int64(len(payload)))
			session.lastSeen.Store(runner.nowTime().UnixNano())
			session.queuedBytes.Add(-packet.accountedBytes)
			releaseUDPQueuedPacket(packet)
		}
	}
}

func (runner *udpRunner) drainUploadQueue(session *udpSession) {
	for {
		select {
		case packet := <-session.uploadQueue:
			session.queuedBytes.Add(-packet.accountedBytes)
			releaseUDPQueuedPacket(packet)
		default:
			return
		}
	}
}

func acquireUDPQueuedPacket(payload []byte) *udpQueuedPacket {
	if len(payload) > udpMaxDatagramSize {
		data := make([]byte, len(payload))
		copy(data, payload)
		return &udpQueuedPacket{data: data, poolClass: -1, accountedBytes: int64(cap(data))}
	}
	poolClass := len(udpPacketPools) - 1
	switch size := len(payload); {
	case size <= 256:
		poolClass = 0
	case size <= 1024:
		poolClass = 1
	case size <= 4096:
		poolClass = 2
	case size <= 16*1024:
		poolClass = 3
	}
	packet := udpPacketPools[poolClass].Get().(*udpQueuedPacket)
	packet.data = packet.data[:len(payload)]
	packet.accountedBytes = int64(cap(packet.data))
	copy(packet.data, payload)
	return packet
}

func udpQueuedPacketCapacity(size int) int64 {
	switch {
	case size <= 256:
		return 256
	case size <= 1024:
		return 1024
	case size <= 4096:
		return 4096
	case size <= 16*1024:
		return 16 * 1024
	case size <= udpMaxDatagramSize:
		return udpMaxDatagramSize
	default:
		return int64(size)
	}
}

func releaseUDPQueuedPacket(packet *udpQueuedPacket) {
	if packet == nil || packet.poolClass < 0 || packet.poolClass >= len(udpPacketPools) {
		return
	}
	packet.data = packet.data[:cap(packet.data)]
	udpPacketPools[packet.poolClass].Put(packet)
}

func (runner *udpRunner) writeToTarget(session *udpSession, payload []byte) error {
	if err := refreshUDPWriteDeadline(session, time.Now()); err != nil {
		return err
	}
	_, err := session.targetConn.Write(payload)
	return err
}

func (runner *udpRunner) readFromTarget(key netip.AddrPort, session *udpSession) {
	defer runner.wg.Done()
	buf := udpReadBufferPool.Get().(*[udpMaxDatagramSize]byte)
	defer udpReadBufferPool.Put(buf)
	for {
		if err := refreshUDPReadDeadline(session, time.Now()); err != nil {
			runner.removeSession(key, session)
			return
		}
		n, err := session.targetConn.Read(buf[:])
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				select {
				case <-session.ctx.Done():
					runner.removeSession(key, session)
					return
				default:
					continue
				}
			}
			runner.removeSession(key, session)
			return
		}
		session.pendingDownload.Add(1)
		if session.downloadLimiter != nil {
			if err := session.downloadLimiter.wait(session.ctx, n); err != nil {
				session.pendingDownload.Add(-1)
				runner.removeSession(key, session)
				return
			}
		}
		if err := runner.traffic.wait(session.ctx, trafficDownload, n); err != nil {
			session.pendingDownload.Add(-1)
			runner.removeSession(key, session)
			return
		}
		allowed, reservation, quotaErr := runner.traffic.reserve(int64(n), true)
		if quotaErr != nil {
			session.pendingDownload.Add(-1)
			if errors.Is(quotaErr, ErrQuotaStatePersist) {
				// Mirror the upload path: tear the session down instead of
				// dropping datagrams one at a time against a broken store.
				runner.removeSession(key, session)
				return
			}
			runner.stats.addQuotaRejectedBytes(int64(n))
			continue
		}
		if allowed != int64(n) {
			runner.stats.addQuotaRejectedBytes(int64(n))
			session.pendingDownload.Add(-1)
			continue
		}
		if err := runner.writeToClient(buf[:n], session.clientAddr); err != nil {
			if reservation != nil {
				reservation.finish(0)
			}
			session.pendingDownload.Add(-1)
			runner.removeSession(key, session)
			return
		}
		if reservation != nil {
			reservation.finish(int64(n))
		}
		runner.stats.addDownload(int64(n))
		session.lastSeen.Store(runner.nowTime().UnixNano())
		session.pendingDownload.Add(-1)
	}
}

func refreshUDPReadDeadline(session *udpSession, now time.Time) error {
	if session.readUntil.Sub(now) > udpReadTimeout/2 {
		return nil
	}
	deadline := now.Add(udpReadTimeout)
	if err := session.targetConn.SetReadDeadline(deadline); err != nil {
		return err
	}
	session.readUntil = deadline
	return nil
}

func refreshUDPWriteDeadline(session *udpSession, now time.Time) error {
	if session.writeUntil.Sub(now) > udpWriteTimeout/2 {
		return nil
	}
	deadline := now.Add(udpWriteTimeout)
	if err := session.targetConn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	session.writeUntil = deadline
	return nil
}

func (runner *udpRunner) writeToClient(payload []byte, clientAddr netip.AddrPort) error {
	runner.clientWriteMu.Lock()
	defer runner.clientWriteMu.Unlock()
	now := time.Now()
	if runner.clientWriteUntil.Sub(now) <= udpWriteTimeout/2 {
		runner.clientWriteUntil = now.Add(udpWriteTimeout)
		if err := runner.ln.SetWriteDeadline(runner.clientWriteUntil); err != nil {
			return err
		}
	}
	_, err := runner.ln.WriteToUDPAddrPort(payload, clientAddr)
	return err
}

func (runner *udpRunner) cleanupLoop() {
	defer runner.wg.Done()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-runner.ctx.Done():
			return
		case <-ticker.C:
			runner.cleanupIdleSessions(60 * time.Second)
		}
	}
}

func (runner *udpRunner) cleanupIdleSessions(ttl time.Duration) {
	deadline := runner.nowTime().Add(-ttl).UnixNano()
	runner.mu.Lock()
	for key, session := range runner.sessions {
		if session.queuedBytes.Load() > 0 || session.pendingDownload.Load() > 0 {
			continue
		}
		if session.lastSeen.Load() < deadline {
			runner.closeSessionLocked(key, session)
		}
	}
	runner.mu.Unlock()
}

func (runner *udpRunner) removeSession(key netip.AddrPort, expected *udpSession) {
	runner.mu.Lock()
	session, ok := runner.sessions[key]
	if ok && session == expected {
		runner.closeSessionLocked(key, session)
	}
	runner.mu.Unlock()
}

func (runner *udpRunner) closeSessionLocked(key netip.AddrPort, session *udpSession) {
	current, ok := runner.sessions[key]
	if !ok || current != session || !session.closed.CompareAndSwap(false, true) {
		return
	}
	delete(runner.sessions, key)
	session.cancel()
	_ = session.targetConn.Close()
	session.budget.release()
	runner.stats.decConns()
}
