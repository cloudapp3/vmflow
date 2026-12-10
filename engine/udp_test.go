package engine

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUDPDefaultRuleSessionLimitRejectsOverflow(t *testing.T) {
	collector := NewCollector()
	runner := newUDPRunner(Rule{RuleID: "udp-default-limit"}, collector).(*udpRunner)
	defer runner.cancel()

	if got := runner.sessionLimit(); got != DefaultUDPRuleMaxSessions {
		t.Fatalf("session limit = %d, want %d", got, DefaultUDPRuleMaxSessions)
	}
	for port := 1; port <= DefaultUDPRuleMaxSessions; port++ {
		key := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
		runner.sessions[key] = &udpSession{}
	}

	overflowKey := netip.MustParseAddrPort("127.0.0.1:65000")
	runner.handlePacket(overflowKey, []byte("drop"))
	if got := len(runner.sessions); got != DefaultUDPRuleMaxSessions {
		t.Fatalf("sessions = %d, want %d", got, DefaultUDPRuleMaxSessions)
	}
	if got := collector.Snapshot("udp-default-limit").UDPSessionRejected; got != 1 {
		t.Fatalf("rejected sessions = %d, want 1", got)
	}
	_, active := runner.budget.snapshot()
	if active != 0 {
		t.Fatalf("budget active = %d, want 0", active)
	}
}

func TestUDPSourceIPDenyBeforeSessionAdmission(t *testing.T) {
	collector := NewCollector()
	budget := newUDPSessionBudget(1)
	runner := newUDPRunnerWithBudget(Rule{
		RuleID: "udp-source-deny", SourceIPMode: SourceIPModeAllowlist,
		SourceIPs: []string{"192.0.2.0/24"},
	}, collector, budget).(*udpRunner)
	defer runner.cancel()

	runner.handlePacket(netip.MustParseAddrPort("127.0.0.1:12001"), []byte("denied"))
	if got := len(runner.sessions); got != 0 {
		t.Fatalf("denied UDP packet created %d sessions", got)
	}
	if _, active := budget.snapshot(); active != 0 {
		t.Fatalf("denied UDP packet consumed budget: %d", active)
	}
	if got := collector.Snapshot("udp-source-deny").SourceIPDenied; got != 1 {
		t.Fatalf("source IP denied counter = %d, want 1", got)
	}
}

func TestUDPRunnerBudgetPairsSessionCreateAndClose(t *testing.T) {
	target, stopTarget := startUDPSink(t)
	defer stopTarget()

	budget := newUDPSessionBudget(1)
	runner := newUDPRunnerWithBudget(
		Rule{RuleID: "udp-budget", MaxConn: 10},
		NewCollector(),
		budget,
	).(*udpRunner)
	runner.target = target

	firstKey := netip.MustParseAddrPort("127.0.0.1:12001")
	secondKey := netip.MustParseAddrPort("127.0.0.1:12002")
	runner.handlePacket(firstKey, []byte("first"))
	runner.handlePacket(secondKey, []byte("second"))

	runner.mu.Lock()
	if got := len(runner.sessions); got != 1 {
		runner.mu.Unlock()
		runner.Stop()
		t.Fatalf("sessions = %d, want 1", got)
	}
	first := runner.sessions[firstKey]
	runner.mu.Unlock()
	if first == nil {
		runner.Stop()
		t.Fatal("first session was not admitted")
	}
	if _, active := budget.snapshot(); active != 1 {
		runner.Stop()
		t.Fatalf("budget active = %d, want 1", active)
	}

	runner.removeSession(firstKey, first)
	if _, active := budget.snapshot(); active != 0 {
		runner.Stop()
		t.Fatalf("budget active after close = %d, want 0", active)
	}
	runner.handlePacket(secondKey, []byte("second"))
	if _, active := budget.snapshot(); active != 1 {
		runner.Stop()
		t.Fatalf("budget active after reuse = %d, want 1", active)
	}

	runner.Stop()
	if _, active := budget.snapshot(); active != 0 {
		t.Fatalf("budget active after stop = %d, want 0", active)
	}
}

func TestUDPRemoveSessionRequiresExpectedGeneration(t *testing.T) {
	target, stopTarget := startUDPSink(t)
	defer stopTarget()

	budget := newUDPSessionBudget(2)
	runner := newUDPRunnerWithBudget(
		Rule{RuleID: "udp-generation"},
		NewCollector(),
		budget,
	).(*udpRunner)
	runner.target = target
	key := netip.MustParseAddrPort("127.0.0.1:13001")

	runner.handlePacket(key, []byte("old"))
	old := udpSessionForKey(t, runner, key)
	runner.removeSession(key, old)
	runner.handlePacket(key, []byte("new"))
	current := udpSessionForKey(t, runner, key)
	if current == old {
		runner.Stop()
		t.Fatal("expected a new session generation")
	}

	runner.removeSession(key, old)
	if got := udpSessionForKey(t, runner, key); got != current {
		runner.Stop()
		t.Fatal("stale cleanup removed the current session")
	}
	if _, active := budget.snapshot(); active != 1 {
		runner.Stop()
		t.Fatalf("budget active = %d, want 1", active)
	}

	runner.Stop()
}

func TestUDPCleanupPreservesSessionsWithPendingTraffic(t *testing.T) {
	target, stopTarget := startUDPSink(t)
	defer stopTarget()

	budget := newUDPSessionBudget(1)
	runner := newUDPRunnerWithBudget(
		Rule{RuleID: "udp-pending-cleanup"},
		NewCollector(),
		budget,
	).(*udpRunner)
	runner.target = target
	defer runner.Stop()

	key := netip.MustParseAddrPort("127.0.0.1:13201")
	runner.handlePacket(key, []byte("create"))
	session := udpSessionForKey(t, runner, key)
	ttl := time.Second
	markIdle := func() {
		session.lastSeen.Store(time.Now().Add(-2 * ttl).UnixNano())
	}

	markIdle()
	session.queuedBytes.Store(1)
	runner.cleanupIdleSessions(ttl)
	if got := udpSessionForKey(t, runner, key); got != session {
		t.Fatal("cleanup removed a session with queued upload data")
	}
	session.queuedBytes.Store(0)

	markIdle()
	session.pendingDownload.Store(1)
	runner.cleanupIdleSessions(ttl)
	if got := udpSessionForKey(t, runner, key); got != session {
		t.Fatal("cleanup removed a session with a pending download")
	}
	session.pendingDownload.Store(0)

	markIdle()
	runner.cleanupIdleSessions(ttl)
	runner.mu.Lock()
	_, exists := runner.sessions[key]
	runner.mu.Unlock()
	if exists {
		t.Fatal("cleanup kept an idle session after pending traffic cleared")
	}
	if _, active := budget.snapshot(); active != 0 {
		t.Fatalf("budget active after cleanup = %d, want 0", active)
	}
}

func TestTCPUDPRunnerStopPreservesSharedConnectionCount(t *testing.T) {
	target, stopTarget := startUDPSink(t)
	defer stopTarget()
	collector := NewCollector()
	udp := newUDPRunner(Rule{RuleID: "combined"}, collector).(*udpRunner)
	udp.target = target
	key := netip.MustParseAddrPort("127.0.0.1:13501")
	udp.handlePacket(key, []byte("active"))
	if got := collector.Snapshot("combined").Conns; got != 1 {
		udp.Stop()
		t.Fatalf("connections = %d before TCP stop, want 1", got)
	}

	tcp := newTCPRunner(Rule{RuleID: "combined"}, collector).(*tcpRunner)
	tcp.Stop()
	if got := collector.Snapshot("combined").Conns; got != 1 {
		udp.Stop()
		t.Fatalf("TCP stop reset shared UDP connection count to %d", got)
	}
	udp.Stop()
	if got := collector.Snapshot("combined").Conns; got != 0 {
		t.Fatalf("connections = %d after both runners stopped, want 0", got)
	}
}

func TestUDPSpeedLimitDoesNotBlockOtherSessions(t *testing.T) {
	target, packets, stopTarget := startUDPRecorder(t)
	defer stopTarget()

	rule := udpTestRule("udp-limit-isolation", target)
	rule.SpeedLimit = 1
	runner := newUDPRunner(rule, NewCollector()).(*udpRunner)
	if err := runner.Start(); err != nil {
		t.Fatalf("start UDP runner: %v", err)
	}
	defer runner.Stop()

	first := listenUDPClient(t)
	defer first.Close()
	second := listenUDPClient(t)
	defer second.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()

	if _, err := first.WriteToUDPAddrPort([]byte("AA"), forwardAddr); err != nil {
		t.Fatalf("write slow packet: %v", err)
	}
	waitForUDPSessionCount(t, runner, 1)
	if _, err := second.WriteToUDPAddrPort([]byte("B"), forwardAddr); err != nil {
		t.Fatalf("write independent packet: %v", err)
	}

	select {
	case got := <-packets:
		if string(got) != "B" {
			t.Fatalf("first forwarded packet = %q, want independent packet B", got)
		}
	case <-time.After(750 * time.Millisecond):
		t.Fatal("a throttled session blocked another UDP session")
	}
}

func TestUDPLimitedUploadQueueDropsWhenFull(t *testing.T) {
	collector := NewCollector()
	runner := newUDPRunner(Rule{RuleID: "udp-queue-full"}, collector).(*udpRunner)
	defer runner.cancel()
	sessionCtx, sessionCancel := context.WithCancel(runner.ctx)
	defer sessionCancel()
	session := &udpSession{
		ctx:         sessionCtx,
		uploadQueue: make(chan *udpQueuedPacket, 1),
	}
	queued := acquireUDPQueuedPacket([]byte("already queued"))
	session.uploadQueue <- queued
	defer func() { releaseUDPQueuedPacket(<-session.uploadQueue) }()
	session.queuedBytes.Store(queued.accountedBytes)

	runner.enqueueUpload(session, []byte("drop"))
	if got := collector.Snapshot("udp-queue-full").UDPPacketsDropped; got != 1 {
		t.Fatalf("dropped packets = %d, want 1", got)
	}
	if got := session.queuedBytes.Load(); got != queued.accountedBytes {
		t.Fatalf("queued bytes = %d after drop", got)
	}
}

func TestUDPLimitedUploadQueueReusesPacketBuffers(t *testing.T) {
	runner := newUDPRunner(Rule{RuleID: "udp-queue-pool"}, NewCollector()).(*udpRunner)
	defer runner.cancel()
	sessionCtx, sessionCancel := context.WithCancel(runner.ctx)
	defer sessionCancel()
	session := &udpSession{
		ctx:         sessionCtx,
		uploadQueue: make(chan *udpQueuedPacket, 1),
	}
	payload := make([]byte, 1400)

	runner.enqueueUpload(session, payload)
	packet := <-session.uploadQueue
	session.queuedBytes.Add(-packet.accountedBytes)
	releaseUDPQueuedPacket(packet)

	allocs := testing.AllocsPerRun(1000, func() {
		runner.enqueueUpload(session, payload)
		packet := <-session.uploadQueue
		session.queuedBytes.Add(-packet.accountedBytes)
		releaseUDPQueuedPacket(packet)
	})
	if allocs != 0 {
		t.Fatalf("limited UDP queue allocated %.2f objects per packet", allocs)
	}
}

func TestUDPLimitedUploadQueueAccountsForPooledCapacity(t *testing.T) {
	collector := NewCollector()
	runner := newUDPRunner(Rule{RuleID: "udp-queue-capacity"}, collector).(*udpRunner)
	defer runner.cancel()
	sessionCtx, sessionCancel := context.WithCancel(runner.ctx)
	defer sessionCancel()
	session := &udpSession{
		ctx:         sessionCtx,
		uploadQueue: make(chan *udpQueuedPacket, udpUploadQueueCapacity),
	}
	payload := make([]byte, 1025)

	for range 17 {
		runner.enqueueUpload(session, payload)
	}
	if got := len(session.uploadQueue); got != 16 {
		t.Fatalf("queued packets = %d, want 16 buffers within 64 KiB", got)
	}
	if got := session.queuedBytes.Load(); got != udpUploadQueueMaxBytes {
		t.Fatalf("accounted queue bytes = %d, want %d", got, udpUploadQueueMaxBytes)
	}
	if got := collector.Snapshot("udp-queue-capacity").UDPPacketsDropped; got != 1 {
		t.Fatalf("dropped packets = %d, want 1", got)
	}
	runner.drainUploadQueue(session)
	if got := session.queuedBytes.Load(); got != 0 {
		t.Fatalf("accounted queue bytes after drain = %d, want 0", got)
	}
}

func TestUDPLimitedUploadRefreshesActivityBeforeClearingPending(t *testing.T) {
	target, packets, stopTarget := startUDPRecorder(t)
	defer stopTarget()

	rule := udpTestRule("udp-upload-activity", target)
	rule.SpeedLimit = 1024
	runner := newUDPRunner(rule, NewCollector()).(*udpRunner)
	runner.target = target
	defer runner.Stop()

	key := netip.MustParseAddrPort("127.0.0.1:14201")
	runner.handlePacket(key, []byte("create"))
	session := udpSessionForKey(t, runner, key)
	select {
	case <-packets:
	case <-time.After(2 * time.Second):
		t.Fatal("initial packet was not forwarded")
	}
	waitForUDPQueuedBytes(t, session, 0)

	oldActivity := time.Now().Add(-2 * time.Minute).UnixNano()
	session.lastSeen.Store(oldActivity)
	runner.enqueueUpload(session, []byte("refresh"))
	select {
	case <-packets:
	case <-time.After(2 * time.Second):
		t.Fatal("queued packet was not forwarded")
	}
	waitForUDPQueuedBytes(t, session, 0)
	if got := session.lastSeen.Load(); got <= oldActivity {
		t.Fatalf("last activity = %d, want newer than %d", got, oldActivity)
	}
}

func TestUDPUnlimitedBasicForwarding(t *testing.T) {
	target, stopTarget := startUDPEchoTarget(t)
	defer stopTarget()

	rule := udpTestRule("udp-echo", target)
	collector := NewCollector()
	runner := newUDPRunner(rule, collector).(*udpRunner)
	if err := runner.Start(); err != nil {
		t.Fatalf("start UDP runner: %v", err)
	}
	defer runner.Stop()

	client := listenUDPClient(t)
	defer client.Close()
	payload := []byte("hello-vmflow-udp")
	if _, err := client.WriteToUDPAddrPort(payload, runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()); err != nil {
		t.Fatalf("write to runner: %v", err)
	}
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 64)
	n, _, err := client.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("read echoed payload: %v", err)
	}
	if got := string(buf[:n]); got != string(payload) {
		t.Fatalf("echoed payload = %q, want %q", got, payload)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		snapshot := collector.Snapshot(rule.RuleID)
		if snapshot.UploadBytes == int64(len(payload)) && snapshot.DownloadBytes == int64(len(payload)) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("traffic snapshot = %+v", collector.Snapshot(rule.RuleID))
}

func TestUDPQuotaBlocksWholeDatagramsAndReopensNextDay(t *testing.T) {
	target, stopTarget := startUDPEchoTarget(t)
	defer stopTarget()

	var nowUnix atomic.Int64
	nowUnix.Store(time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC).Unix())
	ledger, err := newQuotaLedger(nil, func() time.Time { return time.Unix(nowUnix.Load(), 0) })
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("quota")
	rule := udpTestRule("udp-quota", target)
	rule.TrafficQuota = &TrafficQuota{
		Daily: ByteSize(2 * len(payload)), Timezone: "UTC", Action: "block",
	}
	collector := NewCollector()
	runner := newUDPRunnerWithTraffic(
		rule,
		collector,
		newUDPSessionBudget(DefaultUDPGlobalMaxSessions),
		newRuleTrafficController(rule, ledger),
	).(*udpRunner)
	if err := runner.Start(); err != nil {
		t.Fatalf("start UDP quota runner: %v", err)
	}
	defer runner.Stop()

	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()
	sendAndReceive := func() {
		t.Helper()
		if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := client.WriteToUDPAddrPort(payload, forwardAddr); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(payload))
		n, _, err := client.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("read quota echo: %v", err)
		}
		if string(buf[:n]) != string(payload) {
			t.Fatalf("quota echo = %q, want %q", buf[:n], payload)
		}
	}
	waitForPeriod := func(period string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snapshot := ledger.snapshot(rule.RuleID, rule.TrafficQuota)
			if snapshot != nil && snapshot.Blocked && snapshot.Daily != nil && snapshot.Daily.Period == period && snapshot.Daily.UsedBytes == int64(2*len(payload)) {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("quota period did not become exhausted: %+v", ledger.snapshot(rule.RuleID, rule.TrafficQuota))
	}

	sendAndReceive()
	waitForPeriod("2026-08-02")
	if err := client.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.WriteToUDPAddrPort(payload, forwardAddr); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(payload))
	if _, _, err := client.ReadFromUDPAddrPort(buf); err == nil {
		t.Fatal("quota-exhausted UDP datagram unexpectedly received a response")
	}
	deadline := time.Now().Add(2 * time.Second)
	for collector.Snapshot(rule.RuleID).QuotaRejectedBytes < int64(len(payload)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := collector.Snapshot(rule.RuleID).QuotaRejectedBytes; got != int64(len(payload)) {
		t.Fatalf("quota rejected bytes = %d, want %d", got, len(payload))
	}

	nowUnix.Add(int64(24 * time.Hour / time.Second))
	sendAndReceive()
	waitForPeriod("2026-08-03")
}

// TestUDPPersistFailureTearsDownSessionWithoutQuotaReject pins that a quota
// state persistence failure is not misreported as quota rejection: the session
// is torn down and quota_rejected_bytes stays at zero while the persist gate
// blocks traffic.
func TestUDPPersistFailureTearsDownSessionWithoutQuotaReject(t *testing.T) {
	target, stopTarget := startUDPEchoTarget(t)
	defer stopTarget()

	store := &memoryQuotaStore{saveErr: errors.New("disk on fire")}
	ledger, err := newQuotaLedger(store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("persist")
	rule := udpTestRule("udp-persist", target)
	rule.TrafficQuota = &TrafficQuota{
		Daily: ByteSize(1 << 20), Timezone: "UTC", Action: "block",
	}
	collector := NewCollector()
	runner := newUDPRunnerWithTraffic(
		rule,
		collector,
		newUDPSessionBudget(DefaultUDPGlobalMaxSessions),
		newRuleTrafficController(rule, ledger),
	).(*udpRunner)
	if err := runner.Start(); err != nil {
		t.Fatalf("start UDP persist runner: %v", err)
	}
	defer runner.Stop()

	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()

	send := func() {
		t.Helper()
		if _, err := client.WriteToUDPAddrPort(payload, forwardAddr); err != nil {
			t.Fatal(err)
		}
	}
	waitForSessions := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			runner.mu.Lock()
			count := len(runner.sessions)
			runner.mu.Unlock()
			if count == want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		runner.mu.Lock()
		count := len(runner.sessions)
		runner.mu.Unlock()
		t.Fatalf("active sessions = %d, want %d", count, want)
	}
	waitForUsed := func(minBytes int64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if snapshot := ledger.snapshot(rule.RuleID, rule.TrafficQuota); snapshot != nil && snapshot.Daily != nil && snapshot.Daily.UsedBytes >= minBytes {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("used bytes never reached %d: %+v", minBytes, ledger.snapshot(rule.RuleID, rule.TrafficQuota))
	}

	// The first datagram is granted and forwarded; its watermark flush fails
	// in the background and raises the persist gate (either copy direction may
	// already have torn the session down by then).
	send()
	waitForUsed(int64(len(payload)))
	ledger.waitIdle()
	if _, _, err := ledger.reserve(rule.RuleID, rule.TrafficQuota, 1, true, 1); !errors.Is(err, ErrQuotaStatePersist) {
		t.Fatalf("persist gate not observable: %v", err)
	}
	// The next datagram must tear its session down instead of being counted
	// as quota rejection, and no echo arrives while the gate is up.
	send()
	waitForSessions(0)
	if err := client.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(payload))
	if _, _, err := client.ReadFromUDPAddrPort(buf); err == nil {
		t.Fatal("gated datagram unexpectedly received a response")
	}
	if got := collector.Snapshot(rule.RuleID).QuotaRejectedBytes; got != 0 {
		t.Fatalf("persist failure counted as quota rejection: %d bytes", got)
	}
}

func TestUDPForwardsZeroLengthDatagram(t *testing.T) {
	target, stopTarget := startUDPEchoTarget(t)
	defer stopTarget()

	rule := udpTestRule("udp-empty-datagram", target)
	runner := newUDPRunner(rule, NewCollector()).(*udpRunner)
	if err := runner.Start(); err != nil {
		t.Fatalf("start UDP runner: %v", err)
	}
	defer runner.Stop()

	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()
	if n, err := client.WriteToUDPAddrPort(nil, forwardAddr); err != nil || n != 0 {
		t.Fatalf("write empty datagram = (%d, %v), want (0, nil)", n, err)
	}
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 1)
	n, _, err := client.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("read empty echoed datagram: %v", err)
	}
	if n != 0 {
		t.Fatalf("echoed datagram length = %d, want 0", n)
	}
}

func TestUDPUnlimitedHotPathDoesNotAllocate(t *testing.T) {
	target, stopTarget := startUDPSink(t)
	defer stopTarget()

	runner := newUDPRunnerWithBudget(
		Rule{RuleID: "udp-no-limit-alloc"},
		NewCollector(),
		newUDPSessionBudget(2),
	).(*udpRunner)
	runner.target = target
	defer runner.Stop()

	key := netip.MustParseAddrPort("127.0.0.1:14001")
	payload := []byte("allocation-check")
	runner.handlePacket(key, payload)
	if session := udpSessionForKey(t, runner, key); session.uploadQueue != nil {
		t.Fatal("unlimited session unexpectedly created an upload queue")
	}

	allocs := testing.AllocsPerRun(1000, func() {
		runner.handlePacket(key, payload)
	})
	if allocs != 0 {
		t.Fatalf("unlimited UDP hot path allocations = %.2f, want 0", allocs)
	}
}

func udpTestRule(ruleID string, target *net.UDPAddr) Rule {
	return Rule{
		RuleID:     ruleID,
		Name:       ruleID,
		Protocol:   ProtocolUDP,
		ListenAddr: "127.0.0.1",
		ListenPort: 0,
		TargetAddr: target.IP.String(),
		TargetPort: target.Port,
		Enabled:    true,
	}
}

func listenUDPClient(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen UDP client: %v", err)
	}
	return conn
}

func startUDPSink(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen UDP sink: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64*1024)
		for {
			if _, _, err := conn.ReadFromUDPAddrPort(buf); err != nil {
				return
			}
		}
	}()
	var once sync.Once
	return conn.LocalAddr().(*net.UDPAddr), func() {
		once.Do(func() {
			_ = conn.Close()
			<-done
		})
	}
}

func startUDPRecorder(t *testing.T) (*net.UDPAddr, <-chan []byte, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen UDP recorder: %v", err)
	}
	packets := make(chan []byte, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64*1024)
		for {
			n, _, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			packet := append([]byte(nil), buf[:n]...)
			select {
			case packets <- packet:
			default:
			}
		}
	}()
	var once sync.Once
	return conn.LocalAddr().(*net.UDPAddr), packets, func() {
		once.Do(func() {
			_ = conn.Close()
			<-done
		})
	}
}

func startUDPEchoTarget(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen UDP echo target: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64*1024)
		for {
			n, addr, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if _, err := conn.WriteToUDPAddrPort(buf[:n], addr); err != nil {
				return
			}
		}
	}()
	var once sync.Once
	return conn.LocalAddr().(*net.UDPAddr), func() {
		once.Do(func() {
			_ = conn.Close()
			<-done
		})
	}
}

func udpSessionForKey(t *testing.T, runner *udpRunner, key netip.AddrPort) *udpSession {
	t.Helper()
	runner.mu.Lock()
	defer runner.mu.Unlock()
	session := runner.sessions[key]
	if session == nil {
		t.Fatalf("missing UDP session for %s", key)
	}
	return session
}

func waitForUDPSessionCount(t *testing.T, runner *udpRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runner.mu.Lock()
		got := len(runner.sessions)
		runner.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("UDP session count did not reach %d", want)
}

func waitForUDPQueuedBytes(t *testing.T, session *udpSession, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := session.queuedBytes.Load(); got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("UDP queued bytes did not reach %d; got %d", want, session.queuedBytes.Load())
}

func TestUDPRunnerStartsWhenTargetHostnameTemporarilyUnresolvableAndRecovers(t *testing.T) {
	target, stopTarget := startUDPEchoTarget(t)
	defer stopTarget()

	var dnsHealthy atomic.Bool
	rule := Rule{
		RuleID:     "udp-boot-dns-recovery",
		Name:       "udp-boot-dns-recovery",
		Protocol:   ProtocolUDP,
		ListenAddr: "127.0.0.1",
		ListenPort: 0,
		TargetAddr: "ddns-boot.example.internal",
		TargetPort: target.Port,
		Enabled:    true,
	}
	collector := NewCollector()
	runner := newUDPRunner(rule, collector).(*udpRunner)
	runner.retryCooldown = 20 * time.Millisecond
	runner.lookupUDPAddr = func(_ context.Context, _, _ string) (*net.UDPAddr, error) {
		if !dnsHealthy.Load() {
			return nil, errors.New("temporary boot DNS failure")
		}
		return cloneUDPAddr(target), nil
	}

	// Start must succeed even though DNS is unavailable at boot.
	if err := runner.Start(); err != nil {
		t.Fatalf("Start failed during temporary DNS outage: %v", err)
	}
	defer runner.Stop()

	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()

	// Packet sent while DNS is still down is dropped safely without crashing.
	if _, err := client.WriteToUDPAddrPort([]byte("before-dns"), forwardAddr); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)

	// Once DNS recovers, forwarding works without restarting the rule or daemon.
	dnsHealthy.Store(true)
	payload := []byte("after-dns-recovery")
	if _, err := client.WriteToUDPAddrPort(payload, forwardAddr); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := client.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("read echoed payload after DNS recovery: %v", err)
	}
	if got := string(buf[:n]); got != string(payload) {
		t.Fatalf("echoed payload = %q, want %q", got, payload)
	}
}

func TestUDPRunnerRefreshesDDNSTargetAndMigratesActiveSession(t *testing.T) {
	targetA, stopA := startTaggedUDPEchoTarget(t, "A:")
	defer stopA()
	targetB, stopB := startTaggedUDPEchoTarget(t, "B:")
	defer stopB()

	var nowNano atomic.Int64
	baseTime := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	nowNano.Store(baseTime.UnixNano())

	var activeTarget atomic.Pointer[net.UDPAddr]
	activeTarget.Store(targetA)

	rule := Rule{
		RuleID:     "udp-ddns-cutover",
		Name:       "udp-ddns-cutover",
		Protocol:   ProtocolUDP,
		ListenAddr: "127.0.0.1",
		ListenPort: 0,
		TargetAddr: "ddns.example.internal",
		TargetPort: targetA.Port,
		Enabled:    true,
	}
	runner := newUDPRunner(rule, NewCollector()).(*udpRunner)
	runner.targetTTL = 30 * time.Second
	runner.now = func() time.Time { return time.Unix(0, nowNano.Load()) }
	runner.lookupUDPAddr = func(_ context.Context, _, _ string) (*net.UDPAddr, error) {
		return cloneUDPAddr(activeTarget.Load()), nil
	}
	if err := runner.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer runner.Stop()

	// Single persistent client socket simulates a long-lived WireGuard/QUIC peer.
	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()

	exchange := func(msg string) string {
		t.Helper()
		if _, err := client.WriteToUDPAddrPort([]byte(msg), forwardAddr); err != nil {
			t.Fatal(err)
		}
		if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, _, err := client.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("read UDP response: %v", err)
		}
		return string(buf[:n])
	}

	if got := exchange("ping"); got != "A:ping" {
		t.Fatalf("initial response = %q, want A:ping", got)
	}

	// DDNS record flips to targetB and TTL expires.
	activeTarget.Store(targetB)
	nowNano.Store(baseTime.Add(31 * time.Second).UnixNano())

	// Trigger background refresh and verify the persistent peer cuts over to B.
	// An in-flight datagram sent to A while its socket is being torn down on
	// cutover may time out once before the replacement session to B is dialed.
	deadline := time.Now().Add(2 * time.Second)
	migrated := false
	for time.Now().Before(deadline) {
		if _, err := client.WriteToUDPAddrPort([]byte("ping"), forwardAddr); err != nil {
			t.Fatal(err)
		}
		if err := client.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, _, err := client.ReadFromUDPAddrPort(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			t.Fatalf("read UDP response during cutover: %v", err)
		}
		if string(buf[:n]) == "B:ping" {
			migrated = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !migrated {
		t.Fatal("active UDP session did not migrate to updated DDNS target B")
	}
}

func TestUDPRunnerRetainsLastKnownGoodTargetDuringTransientDNSFailure(t *testing.T) {
	target, stopTarget := startTaggedUDPEchoTarget(t, "OK:")
	defer stopTarget()

	var nowNano atomic.Int64
	baseTime := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	nowNano.Store(baseTime.UnixNano())

	var failDNS atomic.Bool
	rule := Rule{
		RuleID:     "udp-stale-on-error",
		Name:       "udp-stale-on-error",
		Protocol:   ProtocolUDP,
		ListenAddr: "127.0.0.1",
		ListenPort: 0,
		TargetAddr: "resilient.example.internal",
		TargetPort: target.Port,
		Enabled:    true,
	}
	runner := newUDPRunner(rule, NewCollector()).(*udpRunner)
	runner.targetTTL = 10 * time.Second
	runner.now = func() time.Time { return time.Unix(0, nowNano.Load()) }
	runner.lookupUDPAddr = func(_ context.Context, _, _ string) (*net.UDPAddr, error) {
		if failDNS.Load() {
			return nil, errors.New("upstream DNS timeout")
		}
		return cloneUDPAddr(target), nil
	}
	if err := runner.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer runner.Stop()

	failDNS.Store(true)
	nowNano.Store(baseTime.Add(20 * time.Second).UnixNano())

	client := listenUDPClient(t)
	defer client.Close()
	forwardAddr := runner.ln.LocalAddr().(*net.UDPAddr).AddrPort()
	if _, err := client.WriteToUDPAddrPort([]byte("still-alive"), forwardAddr); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, _, err := client.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatalf("read echoed payload during DNS outage: %v", err)
	}
	if got := string(buf[:n]); got != "OK:still-alive" {
		t.Fatalf("response = %q, want OK:still-alive", got)
	}
}

func startTaggedUDPEchoTarget(t *testing.T, prefix string) (*net.UDPAddr, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen tagged UDP echo target: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64*1024)
		for {
			n, addr, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			reply := append([]byte(prefix), buf[:n]...)
			if _, err := conn.WriteToUDPAddrPort(reply, addr); err != nil {
				return
			}
		}
	}()
	var once sync.Once
	return conn.LocalAddr().(*net.UDPAddr), func() {
		once.Do(func() {
			_ = conn.Close()
			<-done
		})
	}
}
