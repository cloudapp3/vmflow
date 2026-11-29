// Package ruleedit implements the shared "change one forwarding rule" flow
// used by the MCP write tools and the vmflow rule CLI: read the configured
// rules snapshot, change a single rule in a copy, then precheck or apply the
// draft through the daemon management API with optimistic concurrency.
package ruleedit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/precheck"
)

const (
	defaultListenAddr = "127.0.0.1"
	maxRuleIDLength   = 64
	// maxRuleNameLength bounds rule names; it mirrors the mcpserver
	// maxFilterLength bound the extracted code used before the move.
	maxRuleNameLength = 256
)

// Client is the daemon management surface needed to change one rule;
// *controlapi.Client satisfies it directly.
type Client interface {
	ConfigRules(ctx context.Context) (*controlapi.ConfigRulesResponse, error)
	Precheck(ctx context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.PrecheckResponse, error)
	Apply(ctx context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.ApplyResponse, error)
}

// BandwidthSpec mirrors engine.BandwidthLimit with string quantities so
// clients send human-readable values such as "100 Mbps". Quantities parse
// through engine's own unit tables.
type BandwidthSpec struct {
	Rate     string `json:"rate,omitempty" jsonschema:"symmetric per-direction limit such as \"100 Mbps\" or \"12 MiB/s\"; cannot be combined with upload or download"`
	Upload   string `json:"upload,omitempty" jsonschema:"upload-only limit such as \"50 Mbps\"; cannot be combined with rate"`
	Download string `json:"download,omitempty" jsonschema:"download-only limit such as \"200 Mbps\"; cannot be combined with rate"`
}

// QuotaSpec mirrors engine.TrafficQuota with string quantities.
type QuotaSpec struct {
	Daily    string `json:"daily,omitempty" jsonschema:"calendar-day upload+download quota such as \"50GB\"; daily or monthly is required"`
	Monthly  string `json:"monthly,omitempty" jsonschema:"calendar-month quota such as \"1TB\""`
	Timezone string `json:"timezone,omitempty" jsonschema:"IANA timezone for quota windows; defaults to UTC"`
}

// RuleSpec is the complete desired state of one forwarding rule.
type RuleSpec struct {
	RuleID       string         `json:"rule_id" jsonschema:"unique rule ID; upserting an existing rule keeps its identity but replaces its configuration"`
	Name         string         `json:"name" jsonschema:"human-readable rule name"`
	Protocol     string         `json:"protocol" jsonschema:"protocol: tcp, udp, or tcp+udp"`
	ListenAddr   string         `json:"listen_addr,omitempty" jsonschema:"listen address; defaults to 127.0.0.1; a non-loopback address requires allow_non_loopback=true"`
	ListenPort   int            `json:"listen_port" jsonschema:"listen port between 1 and 65535"`
	TargetAddr   string         `json:"target_addr" jsonschema:"target address to forward traffic to"`
	TargetPort   int            `json:"target_port" jsonschema:"target port between 1 and 65535"`
	Enabled      *bool          `json:"enabled,omitempty" jsonschema:"whether the rule runs; defaults to true"`
	SpeedLimit   int64          `json:"speed_limit,omitempty" jsonschema:"legacy per-connection limit in bytes per second; 0 means unlimited; prefer bandwidth_limit"`
	Bandwidth    *BandwidthSpec `json:"bandwidth_limit,omitempty" jsonschema:"aggregate whole-rule bandwidth policy"`
	TrafficQuota *QuotaSpec     `json:"traffic_quota,omitempty" jsonschema:"durable daily and monthly traffic quota"`
	MaxConn      int            `json:"max_conn,omitempty" jsonschema:"maximum concurrent TCP connections; 0 means unlimited"`
	IdleTimeout  int            `json:"idle_timeout,omitempty" jsonschema:"idle timeout in seconds; 0 uses the daemon default"`
	SourceIPMode string         `json:"source_ip_mode,omitempty" jsonschema:"source policy: allowlist or denylist; required when source_ips is set"`
	SourceIPs    []string       `json:"source_ips,omitempty" jsonschema:"IPv4/IPv6 addresses or CIDRs matched by source_ip_mode"`
	Domains      []string       `json:"domains,omitempty" jsonschema:"domains bound to this rule (currently only used by https rules)"`
	Remark       string         `json:"remark,omitempty" jsonschema:"free-form note stored with the rule"`
	// AllowNonLoopback and DryRun are request options, not rule fields. They
	// live here so the MCP tool keeps its historical JSON input shape. Build
	// reads AllowNonLoopback and ignores DryRun.
	AllowNonLoopback bool `json:"allow_non_loopback,omitempty" jsonschema:"must be true to accept a listen address reachable from other hosts"`
	DryRun           bool `json:"dry_run,omitempty" jsonschema:"validate the change through daemon precheck without applying it"`
}

// ErrUnchanged signals a no-op mutation (for example enabling a rule that
// is already enabled); Mutate reports it without contacting the daemon.
var ErrUnchanged = errors.New("forwarding rule is already in the requested state")

// NotFoundError reports that no configured rule matches the requested ID.
type NotFoundError struct {
	RuleID string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("forwarding rule %q was not found", e.RuleID)
}

// NormalizeRuleID trims the requested rule ID and enforces the length bound.
func NormalizeRuleID(raw string) (string, error) {
	ruleID := strings.TrimSpace(raw)
	if ruleID == "" {
		return "", fmt.Errorf("rule_id is required")
	}
	if len(ruleID) > maxRuleIDLength {
		return "", fmt.Errorf("rule_id must not exceed %d bytes", maxRuleIDLength)
	}
	return ruleID, nil
}

// NormalizeProtocol accepts only the protocols the write tools may configure.
func NormalizeProtocol(value string) (engine.Protocol, error) {
	protocol := engine.Protocol(strings.ToLower(strings.TrimSpace(value)))
	switch protocol {
	case engine.ProtocolTCP, engine.ProtocolUDP, engine.ProtocolTCPUDP:
		return protocol, nil
	default:
		return "", fmt.Errorf("protocol must be one of: tcp, udp, tcp+udp")
	}
}

// IsLoopbackListenAddr reports whether addr limits listeners to this host. An
// empty address, 0.0.0.0, and :: listen on every interface, so they count as
// non-loopback exposure.
func IsLoopbackListenAddr(addr string) bool {
	host := strings.TrimSpace(addr)
	if host == "" {
		return false
	}
	if withoutPort, _, err := net.SplitHostPort(host); err == nil {
		host = withoutPort
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseRate parses a human-readable rate such as "100 Mbps". An empty value
// parses as the zero rate.
func ParseRate(value, field string) (engine.ByteRate, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	var rate engine.ByteRate
	if err := rate.UnmarshalText([]byte(value)); err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return rate, nil
}

// ParseSize parses a human-readable size such as "50GB". An empty value
// parses as the zero size.
func ParseSize(value, field string) (engine.ByteSize, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	var size engine.ByteSize
	if err := size.UnmarshalText([]byte(value)); err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	return size, nil
}

// ParseBandwidth converts the string quantities of a BandwidthSpec; fields
// left empty stay at the engine zero value.
func ParseBandwidth(in BandwidthSpec) (*engine.BandwidthLimit, error) {
	limit := &engine.BandwidthLimit{}
	if strings.TrimSpace(in.Rate) != "" {
		rate, err := ParseRate(in.Rate, "bandwidth_limit.rate")
		if err != nil {
			return nil, err
		}
		limit.Rate = rate
	}
	if strings.TrimSpace(in.Upload) != "" {
		upload, err := ParseRate(in.Upload, "bandwidth_limit.upload")
		if err != nil {
			return nil, err
		}
		limit.Upload = upload
	}
	if strings.TrimSpace(in.Download) != "" {
		download, err := ParseRate(in.Download, "bandwidth_limit.download")
		if err != nil {
			return nil, err
		}
		limit.Download = download
	}
	return limit, nil
}

// ParseQuota converts the string quantities of a QuotaSpec; fields left empty
// stay at the engine zero value and the quota action defaults to "block".
func ParseQuota(in QuotaSpec) (*engine.TrafficQuota, error) {
	quota := &engine.TrafficQuota{Timezone: strings.TrimSpace(in.Timezone)}
	if strings.TrimSpace(in.Daily) != "" {
		daily, err := ParseSize(in.Daily, "traffic_quota.daily")
		if err != nil {
			return nil, err
		}
		quota.Daily = daily
	}
	if strings.TrimSpace(in.Monthly) != "" {
		monthly, err := ParseSize(in.Monthly, "traffic_quota.monthly")
		if err != nil {
			return nil, err
		}
		quota.Monthly = monthly
	}
	quota.Action = "block"
	return quota, nil
}

// Build converts a RuleSpec into a validated engine.Rule.
func Build(spec RuleSpec) (engine.Rule, error) {
	ruleID, err := NormalizeRuleID(spec.RuleID)
	if err != nil {
		return engine.Rule{}, err
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return engine.Rule{}, fmt.Errorf("name is required")
	}
	if len(name) > maxRuleNameLength {
		return engine.Rule{}, fmt.Errorf("name must not exceed %d bytes", maxRuleNameLength)
	}
	protocol, err := NormalizeProtocol(spec.Protocol)
	if err != nil {
		return engine.Rule{}, err
	}
	listenAddr := strings.TrimSpace(spec.ListenAddr)
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}
	if !IsLoopbackListenAddr(listenAddr) && !spec.AllowNonLoopback {
		return engine.Rule{}, fmt.Errorf("listen_addr %q is not loopback; forwarding other hosts' traffic requires allow_non_loopback=true", listenAddr)
	}
	if spec.ListenPort < 1 || spec.ListenPort > 65535 {
		return engine.Rule{}, fmt.Errorf("listen_port must be between 1 and 65535")
	}
	targetAddr := strings.TrimSpace(spec.TargetAddr)
	if targetAddr == "" {
		return engine.Rule{}, fmt.Errorf("target_addr is required")
	}
	if spec.TargetPort < 1 || spec.TargetPort > 65535 {
		return engine.Rule{}, fmt.Errorf("target_port must be between 1 and 65535")
	}

	rule := engine.Rule{
		RuleID:       ruleID,
		Name:         name,
		Protocol:     protocol,
		ListenAddr:   listenAddr,
		ListenPort:   spec.ListenPort,
		TargetAddr:   targetAddr,
		TargetPort:   spec.TargetPort,
		Enabled:      true,
		SpeedLimit:   spec.SpeedLimit,
		MaxConn:      spec.MaxConn,
		IdleTimeout:  spec.IdleTimeout,
		SourceIPMode: engine.SourceIPMode(strings.TrimSpace(spec.SourceIPMode)),
		SourceIPs:    append([]string(nil), spec.SourceIPs...),
		Domains:      append([]string(nil), spec.Domains...),
		Remark:       strings.TrimSpace(spec.Remark),
	}
	if spec.Enabled != nil {
		rule.Enabled = *spec.Enabled
	}
	if spec.Bandwidth != nil {
		bandwidth, err := ParseBandwidth(*spec.Bandwidth)
		if err != nil {
			return engine.Rule{}, err
		}
		rule.Bandwidth = bandwidth
	}
	if spec.TrafficQuota != nil {
		quota, err := ParseQuota(*spec.TrafficQuota)
		if err != nil {
			return engine.Rule{}, err
		}
		rule.TrafficQuota = quota
	}

	if err := Finalize(&rule); err != nil {
		return engine.Rule{}, err
	}
	return rule, nil
}

// Finalize standardizes rule in place and validates it, wrapping validation
// failures in "invalid rule". It is applied to rules patched from a snapshot
// before the draft is submitted.
func Finalize(rule *engine.Rule) error {
	if rule == nil {
		return errors.New("invalid rule: rule is required")
	}
	*rule = rule.Standardize()
	if err := rule.Validate(); err != nil {
		return fmt.Errorf("invalid rule: %w", err)
	}
	return nil
}

// Upsert replaces the configured rule with the same ID, or appends the rule
// when the ID is new, and reports whether the rule was newly created. The
// input slice is never modified.
func Upsert(rules []engine.Rule, rule engine.Rule) ([]engine.Rule, bool) {
	for index := range rules {
		if rules[index].RuleID != rule.RuleID {
			continue
		}
		next := append([]engine.Rule(nil), rules...)
		next[index] = rule
		return next, false
	}
	return append(rules, rule), true
}

// Delete removes the rule with the given ID and returns it. The input slice
// is never modified.
func Delete(rules []engine.Rule, ruleID string) ([]engine.Rule, engine.Rule, error) {
	for index := range rules {
		if rules[index].RuleID != ruleID {
			continue
		}
		removed := rules[index]
		next := append([]engine.Rule(nil), rules...)
		return append(next[:index], next[index+1:]...), removed, nil
	}
	return nil, engine.Rule{}, &NotFoundError{RuleID: ruleID}
}

// SetEnabled enables or disables the rule with the given ID. When the rule
// already has the requested state it returns ErrUnchanged together with the
// untouched rule. The input slice is never modified.
func SetEnabled(rules []engine.Rule, ruleID string, enabled bool) ([]engine.Rule, engine.Rule, error) {
	for index := range rules {
		if rules[index].RuleID != ruleID {
			continue
		}
		if rules[index].Enabled == enabled {
			current := rules[index]
			return rules, current, ErrUnchanged
		}
		next := append([]engine.Rule(nil), rules...)
		next[index].Enabled = enabled
		updated := next[index]
		return next, updated, nil
	}
	return nil, engine.Rule{}, &NotFoundError{RuleID: ruleID}
}

// MapWriteError converts daemon write failures into actionable errors.
func MapWriteError(err error) error {
	switch controlapi.APIStatus(err) {
	case http.StatusPreconditionFailed:
		return fmt.Errorf("the configuration was modified concurrently; re-read it with list_forwarding_rules and retry: %w", err)
	case http.StatusForbidden:
		return fmt.Errorf("the daemon denied the write; an admin management token is required: %w", err)
	case http.StatusUnprocessableEntity:
		return fmt.Errorf("the draft failed precheck validation (port conflicts or invalid configuration): %w", err)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("the daemon rejected the apply and rolled back its running state; check daemon logs: %w", err)
	default:
		return fmt.Errorf("submit rule change: %w", err)
	}
}

// Mutation describes one single-rule change. RuleID selects the rule in the
// apply response; Mutate receives a copy of the configured rules and returns
// the replacement slice plus the resulting rule (nil when deleted).
type Mutation struct {
	RuleID string
	DryRun bool
	Mutate func(rules []engine.Rule) (next []engine.Rule, result *engine.Rule, created bool, err error)
}

// Result reports the outcome of one Mutate call.
type Result struct {
	Created, Unchanged, Applied, DryRun bool
	Revision                            string
	Rule                                *engine.Rule
	Diff                                []controlapi.ConfigRuleDiff
	Precheck                            *precheck.Result
	ApplyResult                         *engine.ApplyResult
}

// Mutate reads the current snapshot, checks that the session may write,
// applies one single-rule mutation to a copy, and either prechecks or applies
// the resulting draft with optimistic concurrency.
func Mutate(ctx context.Context, client Client, mutation Mutation) (Result, error) {
	result := Result{DryRun: mutation.DryRun}
	snapshot, err := client.ConfigRules(ctx)
	if err != nil {
		return result, fmt.Errorf("read configured rules: %w", err)
	}
	if snapshot == nil {
		return result, fmt.Errorf("read configured rules: empty response")
	}
	if !snapshot.Writable {
		return result, fmt.Errorf("this session cannot write the daemon configuration; when authentication is enabled, use an admin management token (get_vmflow_status reports the session role)")
	}

	rules, resultRule, created, err := mutation.Mutate(append([]engine.Rule(nil), snapshot.Rules...))
	if errors.Is(err, ErrUnchanged) {
		result.Unchanged = true
		result.Rule = resultRule
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if created {
		result.Created = true
	}
	result.Rule = resultRule

	draft := controlapi.ConfigRulesRequest{UDPMaxSessions: snapshot.UDPMaxSessions, Rules: rules}
	if mutation.DryRun {
		precheckResponse, err := client.Precheck(ctx, snapshot.ETag, draft)
		if err != nil {
			return result, MapWriteError(err)
		}
		if precheckResponse == nil {
			return result, fmt.Errorf("precheck draft: empty response")
		}
		precheckResult := precheckResponse.Precheck
		result.Precheck = &precheckResult
		result.Diff = precheckResponse.Diff
		result.Revision = snapshot.Revision
		return result, nil
	}

	applyResponse, err := client.Apply(ctx, snapshot.ETag, draft)
	if err != nil {
		return result, MapWriteError(err)
	}
	if applyResponse == nil {
		return result, fmt.Errorf("apply draft: empty response")
	}
	result.Applied = true
	result.Revision = applyResponse.Revision
	for index := range applyResponse.Rules {
		if applyResponse.Rules[index].RuleID == mutation.RuleID {
			normalized := applyResponse.Rules[index]
			result.Rule = &normalized
			break
		}
	}
	applyResult := applyResponse.Result
	result.ApplyResult = &applyResult
	return result, nil
}
