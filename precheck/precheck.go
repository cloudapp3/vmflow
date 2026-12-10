package precheck

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudapp3/vmflow/config"
	"github.com/cloudapp3/vmflow/dnsresolver"
	"github.com/cloudapp3/vmflow/engine"
)

type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Item is one precheck finding.
type Item struct {
	Severity Severity `json:"severity"`
	Check    string   `json:"check"`
	RuleID   string   `json:"rule_id,omitempty"`
	Message  string   `json:"message"`
}

// Result is the complete rule/config precheck result.
type Result struct {
	OK            bool   `json:"ok"`
	ErrorCount    int    `json:"error_count"`
	WarningCount  int    `json:"warning_count"`
	CheckedRules  int    `json:"checked_rules"`
	CheckedTimeMS int64  `json:"checked_time_ms"`
	Items         []Item `json:"items"`
}

// Options controls precheck behavior.
type Options struct {
	// CheckBind tests whether desired listen endpoints can be bound. Endpoints
	// already owned by the same running rule are skipped to avoid false reload
	// failures.
	CheckBind bool

	// CheckTargetResolve tests target address resolution for forwarding rules.
	CheckTargetResolve bool
}

// DefaultOptions returns production-safe precheck defaults.
func DefaultOptions() Options {
	return Options{CheckBind: true, CheckTargetResolve: true}
}

// Error wraps a failed precheck result.
type Error struct {
	Result Result
}

func (e *Error) Error() string {
	return "precheck failed"
}

// CheckConfig validates a loaded config against currently running rules.
func CheckConfig(cfg config.File, running []engine.Rule, opts Options) Result {
	start := time.Now()
	checker := &checker{
		cfg:              cfg,
		opts:             opts,
		seen:             make(map[string]struct{}, len(cfg.Rules)),
		endpoints:        newEndpointIndex(),
		runningEndpoints: indexRunningEndpoints(running),
		resolver:         dnsresolver.NewWithFallbacks(cfg.EffectiveDNSFallbacks()),
	}
	checker.checkUnknownFields()
	checker.checkRules()
	checker.checkForwardingLoops()
	checker.checkACME()

	result := Result{
		OK:            checker.errors == 0,
		ErrorCount:    checker.errors,
		WarningCount:  checker.warnings,
		CheckedRules:  len(cfg.Rules),
		CheckedTimeMS: time.Since(start).Milliseconds(),
		Items:         checker.items,
	}
	if result.Items == nil {
		result.Items = []Item{}
	}
	return result
}

type checker struct {
	cfg  config.File
	opts Options

	seen             map[string]struct{}
	endpoints        endpointIndex
	runningEndpoints map[runningEndpointKey]struct{}
	items            []Item
	errors           int
	warnings         int
	resolver         *dnsresolver.Resolver
}

type endpoint struct {
	Network string
	Addr    string
	Port    int
	RuleID  string
}

type endpointGroup struct {
	Network string
	Port    int
}

type endpointBucket struct {
	first    *endpoint
	wildcard *endpoint
	byAddr   map[string]endpoint
}

type endpointIndex map[endpointGroup]*endpointBucket

type runningEndpointKey struct {
	Network string
	Addr    string
	Port    int
	RuleID  string
}

func (c *checker) checkRules() {
	for _, rawRule := range c.cfg.Rules {
		rule := rawRule.Standardize()
		if _, ok := c.seen[rule.RuleID]; ok && rule.RuleID != "" {
			c.addError("duplicate_rule_id", rule.RuleID, "duplicate rule_id in desired snapshot")
		}
		if rule.RuleID != "" {
			c.seen[rule.RuleID] = struct{}{}
		}

		if err := rule.Validate(); err != nil {
			c.addError("rule_validate", rule.RuleID, err.Error())
			continue
		}
		c.checkSourceIPPolicy(rule)

		if rule.ListenPort > 0 && rule.ListenPort < 1024 && rule.Enabled {
			c.addWarning("privileged_port", rule.RuleID, fmt.Sprintf("listen_port %d may require elevated privileges", rule.ListenPort))
		}

		if rule.Protocol == engine.ProtocolHTTPS {
			c.checkHTTPSDomains(rule)
		}

		for _, ep := range endpointsForRule(rule) {
			c.checkEndpointConflict(ep)
			if c.opts.CheckBind && rule.Enabled && !c.ownedBySameRunningRule(ep) {
				c.checkBind(ep)
			}
		}

		if c.opts.CheckTargetResolve && rule.Enabled {
			c.checkTargetResolve(rule)
		}
	}
}

func (c *checker) checkSourceIPPolicy(rule engine.Rule) {
	type sourceEntry struct {
		index  int
		prefix netip.Prefix
	}
	entries := make([]sourceEntry, 0, len(rule.SourceIPs))
	seen := make(map[netip.Prefix]int, len(rule.SourceIPs))
	for index, raw := range rule.SourceIPs {
		prefix, err := engine.ParseSourceIPPrefix(raw)
		if err != nil {
			continue
		}
		if previous, ok := seen[prefix]; ok {
			c.addWarning("source_ip_duplicate", rule.RuleID, fmt.Sprintf("source_ips[%d] duplicates source_ips[%d] (%s)", index, previous, prefix))
			continue
		}
		seen[prefix] = index
		entries = append(entries, sourceEntry{index: index, prefix: prefix})
	}
	for _, candidate := range entries {
		for _, covering := range entries {
			if candidate.index == covering.index || candidate.prefix.Addr().BitLen() != covering.prefix.Addr().BitLen() {
				continue
			}
			if covering.prefix.Bits() < candidate.prefix.Bits() && covering.prefix.Contains(candidate.prefix.Addr()) {
				c.addWarning("source_ip_redundant", rule.RuleID, fmt.Sprintf("source_ips[%d] (%s) is covered by source_ips[%d] (%s)", candidate.index, candidate.prefix, covering.index, covering.prefix))
				break
			}
		}
	}
}

func (c *checker) checkEndpointConflict(ep endpoint) {
	if existing, ok := c.endpoints.conflict(ep); ok {
		c.addError("listen_conflict", ep.RuleID, fmt.Sprintf("listen %s/%s:%d conflicts with rule %s", ep.Network, displayAddr(ep.Addr), ep.Port, existing.RuleID))
	}
	c.endpoints.add(ep)
}

func (c *checker) checkBind(ep endpoint) {
	addr := net.JoinHostPort(ep.Addr, strconv.Itoa(ep.Port))
	switch ep.Network {
	case "tcp":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			c.addError("listen_bind", ep.RuleID, fmt.Sprintf("cannot bind tcp %s: %v", addr, err))
			return
		}
		_ = ln.Close()
	case "udp":
		udpAddr, err := net.ResolveUDPAddr("udp", addr)
		if err != nil {
			c.addError("listen_bind", ep.RuleID, fmt.Sprintf("cannot resolve udp listen %s: %v", addr, err))
			return
		}
		conn, err := net.ListenUDP("udp", udpAddr)
		if err != nil {
			c.addError("listen_bind", ep.RuleID, fmt.Sprintf("cannot bind udp %s: %v", addr, err))
			return
		}
		_ = conn.Close()
	}
}

func (c *checker) checkTargetResolve(rule engine.Rule) {
	ctx := context.Background()
	target := net.JoinHostPort(rule.TargetAddr, strconv.Itoa(rule.TargetPort))
	switch rule.Protocol {
	case engine.ProtocolHTTP:
		return
	case engine.ProtocolUDP:
		if _, err := c.resolver.ResolveUDPAddr(ctx, "udp", target); err != nil {
			c.addError("target_resolve", rule.RuleID, fmt.Sprintf("cannot resolve udp target: %v", err))
		}
	default:
		if _, err := c.resolver.ResolveTCPAddr(ctx, "tcp", target); err != nil {
			c.addError("target_resolve", rule.RuleID, fmt.Sprintf("cannot resolve tcp target: %v", err))
		}
	}
}

func (c *checker) checkHTTPSDomains(rule engine.Rule) {
	seen := make(map[string]struct{}, len(rule.Domains))
	for _, raw := range rule.Domains {
		domain := strings.ToLower(strings.TrimSpace(raw))
		if domain == "" {
			c.addError("https_domain", rule.RuleID, "https domain cannot be empty")
			continue
		}
		if strings.ContainsAny(domain, " \t\r\n/") {
			c.addError("https_domain", rule.RuleID, fmt.Sprintf("invalid https domain: %q", raw))
			continue
		}
		if _, ok := seen[domain]; ok {
			c.addWarning("https_domain", rule.RuleID, fmt.Sprintf("duplicate https domain: %s", domain))
		}
		seen[domain] = struct{}{}
	}
}

func (c *checker) checkACME() {
	hasHTTPS := false
	for _, rule := range c.cfg.Rules {
		if rule.Standardize().Protocol == engine.ProtocolHTTPS && rule.Enabled {
			hasHTTPS = true
			break
		}
	}
	if !hasHTTPS || strings.TrimSpace(c.cfg.AcmeHTTP01Addr) == "" {
		return
	}
	addr := strings.TrimSpace(c.cfg.AcmeHTTP01Addr)
	host, portValue, err := net.SplitHostPort(addr)
	if err != nil {
		c.addError("acme_http01_addr", "", fmt.Sprintf("invalid acme_http01_addr %q: %v", addr, err))
		return
	}
	port, err := strconv.Atoi(portValue)
	if err != nil || port <= 0 || port > 65535 {
		c.addError("acme_http01_addr", "", fmt.Sprintf("invalid acme_http01_addr port %q", portValue))
		return
	}
	ep := endpoint{Network: "tcp", Addr: normalizeAddr(host), Port: port}
	if existing, ok := c.endpoints.conflict(ep); ok {
		c.addError("acme_http01_addr", "", fmt.Sprintf("acme_http01_addr %s conflicts with rule %s", addr, existing.RuleID))
	}
	if c.opts.CheckBind {
		c.checkBind(ep)
	}
}

func (c *checker) ownedBySameRunningRule(ep endpoint) bool {
	_, ok := c.runningEndpoints[runningEndpointKey{
		Network: ep.Network,
		Addr:    normalizeAddr(ep.Addr),
		Port:    ep.Port,
		RuleID:  ep.RuleID,
	}]
	return ok
}

func newEndpointIndex() endpointIndex {
	return make(endpointIndex)
}

func (index endpointIndex) conflict(ep endpoint) (endpoint, bool) {
	bucket := index[endpointGroup{Network: ep.Network, Port: ep.Port}]
	if bucket == nil {
		return endpoint{}, false
	}
	addr := normalizeAddr(ep.Addr)
	if addr == "" {
		if bucket.first == nil {
			return endpoint{}, false
		}
		return *bucket.first, true
	}
	if bucket.wildcard != nil {
		return *bucket.wildcard, true
	}
	existing, ok := bucket.byAddr[addr]
	return existing, ok
}

func (index endpointIndex) add(ep endpoint) {
	ep.Addr = normalizeAddr(ep.Addr)
	group := endpointGroup{Network: ep.Network, Port: ep.Port}
	bucket := index[group]
	if bucket == nil {
		bucket = &endpointBucket{byAddr: make(map[string]endpoint)}
		index[group] = bucket
	}
	if bucket.first == nil {
		first := ep
		bucket.first = &first
	}
	if ep.Addr == "" {
		if bucket.wildcard == nil {
			wildcard := ep
			bucket.wildcard = &wildcard
		}
		return
	}
	if _, exists := bucket.byAddr[ep.Addr]; !exists {
		bucket.byAddr[ep.Addr] = ep
	}
}

func indexRunningEndpoints(running []engine.Rule) map[runningEndpointKey]struct{} {
	index := make(map[runningEndpointKey]struct{}, len(running))
	for _, rule := range running {
		rule = rule.Standardize()
		for _, ep := range endpointsForRule(rule) {
			index[runningEndpointKey{
				Network: ep.Network,
				Addr:    normalizeAddr(ep.Addr),
				Port:    ep.Port,
				RuleID:  ep.RuleID,
			}] = struct{}{}
		}
	}
	return index
}

func (c *checker) addError(check, ruleID, message string) {
	c.errors++
	c.items = append(c.items, Item{Severity: SeverityError, Check: check, RuleID: ruleID, Message: message})
}

func (c *checker) addWarning(check, ruleID, message string) {
	c.warnings++
	c.items = append(c.items, Item{Severity: SeverityWarning, Check: check, RuleID: ruleID, Message: message})
}

// checkUnknownFields reports config keys vmflow does not know. They are kept
// for compatibility, but a misspelled policy key silently loses its policy, so
// operators must see them before relying on the configuration.
func (c *checker) checkUnknownFields() {
	for _, field := range c.cfg.UnknownFields {
		c.addWarning("unknown_config_key", "", fmt.Sprintf("unknown config key %q is preserved but ignored", field))
	}
}

// flowNode is one endpoint traffic can enter through, normalized so wildcard
// listen addresses (0.0.0.0, ::) share one node per network and port.
type flowNode struct {
	Network string
	Addr    string
	Port    int
}

// loopRule is one enabled rule's place in the forwarding graph: the rule id and
// the literal endpoint its traffic exits towards on one network.
type loopRule struct {
	ruleID string
	target flowNode
}

type loopVisitState uint8

const (
	loopUnvisited loopVisitState = iota
	loopOnPath
	loopDone
)

// checkForwardingLoops reports rules whose forwarding target is served by
// another vmflow listener and closes a cycle, including a rule forwarding
// straight into its own listener. Such a chain loops traffic inside vmflow
// until a bandwidth or quota limit stops it, so every rule in the cycle is an
// error. Only literal target addresses can be followed statically; hostname
// targets are ignored here.
func (c *checker) checkForwardingLoops() {
	byNode := make(map[flowNode][]loopRule)
	for _, rawRule := range c.cfg.Rules {
		rule := rawRule.Standardize()
		if !rule.Enabled || rule.Validate() != nil {
			continue
		}
		networks, ok := forwardedNetworks(rule.Protocol)
		if !ok {
			continue
		}
		for _, network := range networks {
			node := flowNode{Network: network, Addr: normalizeAddr(rule.ListenAddr), Port: rule.ListenPort}
			byNode[node] = append(byNode[node], loopRule{
				ruleID: rule.RuleID,
				target: flowNode{Network: network, Addr: normalizeAddr(rule.TargetAddr), Port: rule.TargetPort},
			})
		}
	}
	if len(byNode) == 0 {
		return
	}
	detector := &loopDetector{byNode: byNode, state: make(map[flowNode]loopVisitState), reported: make(map[string]bool), checker: c}
	for node := range byNode {
		detector.visit(node)
	}
}

func forwardedNetworks(protocol engine.Protocol) ([]string, bool) {
	switch protocol {
	case engine.ProtocolTCP, engine.ProtocolHTTP, engine.ProtocolHTTPS:
		return []string{"tcp"}, true
	case engine.ProtocolUDP:
		return []string{"udp"}, true
	case engine.ProtocolTCPUDP:
		return []string{"tcp", "udp"}, true
	default:
		return nil, false
	}
}

// loopDetector walks the forwarding graph depth-first. A rule is part of a
// cycle when following targets from its listener leads back to a listener that
// is already on the current path; rules on the path before that entry point
// merely feed the cycle and are not blamed.
type loopDetector struct {
	byNode    map[flowNode][]loopRule
	state     map[flowNode]loopVisitState
	pathNodes []flowNode
	pathRules []loopRule
	reported  map[string]bool
	checker   *checker
}

func (d *loopDetector) visit(node flowNode) {
	if d.state[node] != loopUnvisited {
		return
	}
	d.state[node] = loopOnPath
	d.pathNodes = append(d.pathNodes, node)
	for _, rule := range d.byNode[node] {
		d.pathRules = append(d.pathRules, rule)
		for _, listener := range d.servingListener(rule.target) {
			switch d.state[listener] {
			case loopOnPath:
				d.reportCycle(listener)
			case loopUnvisited:
				d.visit(listener)
			}
		}
		d.pathRules = d.pathRules[:len(d.pathRules)-1]
	}
	d.pathNodes = d.pathNodes[:len(d.pathNodes)-1]
	d.state[node] = loopDone
}

// servingListener resolves the listener node that receives traffic sent to
// target: the exact endpoint, or a wildcard listener on the same network and
// port, which accepts every local address.
func (d *loopDetector) servingListener(target flowNode) []flowNode {
	if len(d.byNode[target]) > 0 {
		return []flowNode{target}
	}
	wildcard := flowNode{Network: target.Network, Addr: "", Port: target.Port}
	if len(d.byNode[wildcard]) > 0 {
		return []flowNode{wildcard}
	}
	return nil
}

func (d *loopDetector) reportCycle(entry flowNode) {
	start := 0
	for index, node := range d.pathNodes {
		if node == entry {
			start = index
			break
		}
	}
	var blamed, chain []string
	for _, rule := range d.pathRules[start:] {
		if !d.reported[rule.ruleID] {
			d.reported[rule.ruleID] = true
			blamed = append(blamed, rule.ruleID)
		}
		chain = append(chain, rule.ruleID)
	}
	if len(blamed) == 0 {
		return
	}
	chain = append(chain, chain[0])
	message := fmt.Sprintf("forwarding loop detected: %s", strings.Join(chain, " -> "))
	for _, ruleID := range blamed {
		d.checker.addError("forwarding_loop", ruleID, message)
	}
}

func endpointsForRule(rule engine.Rule) []endpoint {
	if !rule.Enabled {
		return nil
	}
	addr := normalizeAddr(rule.ListenAddr)
	switch rule.Protocol {
	case engine.ProtocolTCP, engine.ProtocolHTTP, engine.ProtocolHTTPS:
		return []endpoint{{Network: "tcp", Addr: addr, Port: rule.ListenPort, RuleID: rule.RuleID}}
	case engine.ProtocolUDP:
		return []endpoint{{Network: "udp", Addr: addr, Port: rule.ListenPort, RuleID: rule.RuleID}}
	case engine.ProtocolTCPUDP:
		return []endpoint{
			{Network: "tcp", Addr: addr, Port: rule.ListenPort, RuleID: rule.RuleID},
			{Network: "udp", Addr: addr, Port: rule.ListenPort, RuleID: rule.RuleID},
		}
	default:
		return nil
	}
}

func normalizeAddr(addr string) string {
	addr = strings.TrimSpace(strings.ToLower(addr))
	if addr == "0.0.0.0" || addr == "::" {
		return ""
	}
	return addr
}

func displayAddr(addr string) string {
	if addr == "" {
		return "*"
	}
	return addr
}

// SortItems sorts result items by severity/check/rule_id for stable output.
func SortItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Severity != items[j].Severity {
			return items[i].Severity < items[j].Severity
		}
		if items[i].Check != items[j].Check {
			return items[i].Check < items[j].Check
		}
		return items[i].RuleID < items[j].RuleID
	})
}
