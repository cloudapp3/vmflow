package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudapp3/vmflow/engine"
)

func TestBundledConfigStartsWithoutForwarding(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "examples", "config.yaml"))
	if err != nil {
		t.Fatalf("load bundled config: %v", err)
	}
	if len(cfg.Rules) == 0 {
		t.Fatal("bundled config should retain a discoverable example rule")
	}
	if cfg.Language != "en" || cfg.InvalidLanguage != "" {
		t.Fatalf("bundled language = %q, invalid = %q", cfg.Language, cfg.InvalidLanguage)
	}
	for _, rule := range cfg.Rules {
		if rule.Enabled {
			t.Fatalf("bundled rule %q is enabled", rule.RuleID)
		}
		if rule.ListenAddr != "127.0.0.1" {
			t.Fatalf("bundled rule %q listens on %q, want loopback", rule.RuleID, rule.ListenAddr)
		}
	}
}

func TestParseLanguageDefaultsNormalizesAndFallsBack(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		want        string
		wantInvalid string
	}{
		{name: "missing defaults English", raw: "version: 1\nrules: []\n", want: "en"},
		{name: "English", raw: "version: 1\nlanguage: en\nrules: []\n", want: "en"},
		{name: "Chinese alias", raw: "version: 1\nlanguage: zh\nrules: []\n", want: "zh-CN"},
		{name: "Chinese locale", raw: "version: 1\nlanguage: zh_CN.UTF-8\nrules: []\n", want: "zh-CN"},
		{name: "unsupported falls back", raw: "version: 1\nlanguage: de\nrules: []\n", want: "en", wantInvalid: "de"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := Parse([]byte(test.raw))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Language != test.want || cfg.InvalidLanguage != test.wantInvalid {
				t.Fatalf("language = %q, invalid = %q; want %q, %q", cfg.Language, cfg.InvalidLanguage, test.want, test.wantInvalid)
			}
		})
	}
}

func TestParseDefaultsControlPort(t *testing.T) {
	cfg, err := Parse([]byte(`
rules:
  - rule_id: r1
    name: r1
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: true
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.Version != 1 {
		t.Fatalf("expected version 1, got %d", cfg.Version)
	}
	if cfg.ControlPort != DefaultControlPort {
		t.Fatalf("expected default control port %d, got %d", DefaultControlPort, cfg.ControlPort)
	}
	if cfg.ControlListenAddress() != DefaultControlListenAddr {
		t.Fatalf("expected default control addr %s, got %s", DefaultControlListenAddr, cfg.ControlListenAddress())
	}
	if cfg.UDPMaxSessions != engine.DefaultUDPGlobalMaxSessions {
		t.Fatalf("expected default UDP session limit %d, got %d", engine.DefaultUDPGlobalMaxSessions, cfg.UDPMaxSessions)
	}
}

func TestParseSourceIPPolicy(t *testing.T) {
	cfg, err := Parse([]byte(`
rules:
  - rule_id: protected
    name: protected
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: false
    source_ip_mode: allowlist
    source_ips:
      - 192.0.2.1
      - 2001:db8::/32
`))
	if err != nil {
		t.Fatal(err)
	}
	rule := cfg.Rules[0]
	if rule.SourceIPMode != engine.SourceIPModeAllowlist || len(rule.SourceIPs) != 2 {
		t.Fatalf("source IP policy = %+v", rule)
	}
}

func TestParseRejectsInvalidSourceIPPolicy(t *testing.T) {
	_, err := Parse([]byte(`
rules:
  - rule_id: invalid
    name: invalid
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: false
    source_ip_mode: allowlist
    source_ips: [example.com]
`))
	if err == nil || !strings.Contains(err.Error(), "source_ips[0]") {
		t.Fatalf("invalid source IP policy error = %v", err)
	}
}

func TestParseRejectsUnsupportedVersion(t *testing.T) {
	if _, err := Parse([]byte("version: 99\nrules: []\n")); err == nil || !strings.Contains(err.Error(), "unsupported config version") {
		t.Fatalf("expected unsupported version error, got %v", err)
	}
}

func TestParseControlPort(t *testing.T) {
	cfg, err := Parse([]byte("control_port: 19123\nrules: []\n"))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.ControlPort != 19123 || cfg.ControlListenAddress() != "127.0.0.1:19123" {
		t.Fatalf("unexpected control listener: port=%d addr=%q", cfg.ControlPort, cfg.ControlListenAddress())
	}
}

func TestParseRejectsInvalidControlPort(t *testing.T) {
	for _, value := range []string{"-1", "65536"} {
		if _, err := Parse([]byte("control_port: " + value + "\nrules: []\n")); err == nil || !strings.Contains(err.Error(), "control_port") {
			t.Fatalf("control_port=%s error = %v, want validation error", value, err)
		}
	}
}

func TestParseMigratesLoopbackControlListenAddr(t *testing.T) {
	tests := []struct {
		addr string
		port int
	}{
		{addr: "127.0.0.1:19123", port: 19123},
		{addr: "localhost:19124", port: 19124},
		{addr: "[::1]:19125", port: 19125},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			cfg, err := Parse([]byte("control_listen_addr: '" + tt.addr + "'\nrules: []\n"))
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if !cfg.UsedDeprecatedControlListenAddr {
				t.Fatal("legacy field usage was not recorded")
			}
			if cfg.ControlPort != tt.port || cfg.ControlListenAddress() != "127.0.0.1:"+strconv.Itoa(tt.port) {
				t.Fatalf("legacy address was not mapped to fixed loopback: %q", cfg.ControlListenAddress())
			}
			encoded, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "control_listen_addr") {
				t.Fatalf("legacy field leaked into JSON: %s", encoded)
			}
		})
	}
}

func TestParseRejectsRemoteOrConflictingLegacyControlListenAddr(t *testing.T) {
	tests := []string{
		"control_listen_addr: 0.0.0.0:19090\nrules: []\n",
		"control_listen_addr: ':19090'\nrules: []\n",
		"control_port: 19090\ncontrol_listen_addr: 127.0.0.1:19090\nrules: []\n",
	}
	for _, raw := range tests {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Fatalf("Parse(%q) succeeded, want rejection", raw)
		}
	}
}

func TestParseUDPMaxSessions(t *testing.T) {
	cfg, err := Parse([]byte("udp_max_sessions: 2048\nrules: []\n"))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.UDPMaxSessions != 2048 {
		t.Fatalf("udp_max_sessions = %d, want 2048", cfg.UDPMaxSessions)
	}
}

func TestParseRejectsInvalidUDPMaxSessions(t *testing.T) {
	for _, value := range []string{"-1", "4097"} {
		if _, err := Parse([]byte("udp_max_sessions: " + value + "\nrules: []\n")); err == nil {
			t.Fatalf("expected udp_max_sessions=%s to be rejected", value)
		}
	}
}

func TestParseRejectsDuplicateRuleID(t *testing.T) {
	_, err := Parse([]byte(`
rules:
  - rule_id: dup
    name: a
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: true
  - rule_id: dup
    name: b
    protocol: udp
    listen_addr: 127.0.0.1
    listen_port: 2202
    target_addr: 127.0.0.1
    target_port: 53
    enabled: true
`))
	if err == nil {
		t.Fatal("expected duplicate rule id error")
	}
}

func TestParseAuthAndLogDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
log:
  format: json
auth:
  enabled: true
  tokens:
    - name: admin
      token: secret
      role: admin
rules:
  - rule_id: r1
    name: r1
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: false
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.Log.Level != DefaultLogLevel || cfg.Log.Format != "json" {
		t.Fatalf("unexpected log config: %+v", cfg.Log)
	}
	if !cfg.Auth.Enabled || len(cfg.Auth.Tokens) != 1 || cfg.Auth.Tokens[0].Role != AuthRoleAdmin {
		t.Fatalf("unexpected auth config: %+v", cfg.Auth)
	}
}

func TestParseRejectsAuthEnabledWithoutToken(t *testing.T) {
	_, err := Parse([]byte(`
auth:
  enabled: true
rules: []
`))
	if err == nil {
		t.Fatal("expected auth token error")
	}
}

func TestParseRejectsInvalidAuthRole(t *testing.T) {
	_, err := Parse([]byte(`
auth:
  enabled: true
  tokens:
    - token: secret
      role: owner
rules: []
`))
	if err == nil {
		t.Fatal("expected invalid role error")
	}
}

func TestParseRejectsClientCAWithoutServerKeyPair(t *testing.T) {
	_, err := Parse([]byte(`
control_tls:
  client_ca_file: clients-ca.crt
rules: []
`))
	if err == nil {
		t.Fatal("expected client CA without server cert and key to be rejected")
	}
}

func TestParseBotControlToken(t *testing.T) {
	cfg, err := Parse([]byte(`
bot_token: "123:abc"
bot_chat: 111
bot_control_token: "admin-secret"
rules: []
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.BotToken != "123:abc" || cfg.BotChat != 111 || cfg.BotControlToken != "admin-secret" {
		t.Fatalf("bot fields = %q %d %q", cfg.BotToken, cfg.BotChat, cfg.BotControlToken)
	}
}

func TestParseStatsConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
stats:
  persist: true
  path: " /var/lib/vmflow/stats.json "
  flush_interval: " 30s "
rules: []
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if !cfg.Stats.Persist || cfg.Stats.Path != "/var/lib/vmflow/stats.json" || cfg.Stats.FlushInterval != "30s" {
		t.Fatalf("stats config = %+v", cfg.Stats)
	}
}

func TestParseRejectsInvalidStatsFlushInterval(t *testing.T) {
	for _, interval := range []string{"invalid", "500ms", "0s", "-1s"} {
		t.Run(interval, func(t *testing.T) {
			_, err := Parse([]byte("version: 1\nstats:\n  flush_interval: " + interval + "\nrules: []\n"))
			if err == nil {
				t.Fatalf("flush interval %q should fail", interval)
			}
		})
	}
}

// TestParseCollectsUnknownFieldsWithoutRejecting pins the extension-point
// contract: unknown keys are preserved and reported with their document paths
// instead of failing the parse, so a misspelled policy key such as
// "bandwith_limit" is visible to operators rather than silently dropping the
// rule's policy.
func TestParseCollectsUnknownFieldsWithoutRejecting(t *testing.T) {
	cfg, err := Parse([]byte(`
custom_extension: keep
rules:
  - rule_id: typo
    name: typo
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: false
    bandwith_limit:
      rate: 1024
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	want := []string{"custom_extension", "rules[0].bandwith_limit"}
	if !reflect.DeepEqual(cfg.UnknownFields, want) {
		t.Fatalf("unknown fields = %v, want %v", cfg.UnknownFields, want)
	}
}

func TestParseCollectsUnknownNestedPolicyFields(t *testing.T) {
	cfg, err := Parse([]byte(`
rules:
  - rule_id: nested-typo
    name: nested-typo
    protocol: tcp
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    enabled: false
    bandwidth_limit:
      rate: 1024
      raate: 2048
    traffic_quota:
      daily: 1000
      action: block
      timezne: UTC
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	want := []string{"rules[0].bandwidth_limit.raate", "rules[0].traffic_quota.timezne"}
	if !reflect.DeepEqual(cfg.UnknownFields, want) {
		t.Fatalf("unknown fields = %v, want %v", cfg.UnknownFields, want)
	}
}

func TestParseKnownConfigYieldsNoUnknownFields(t *testing.T) {
	cfg, err := Parse([]byte(`version: 1
rule_defaults: &rule_defaults
  protocol: tcp
  enabled: false
rules: # keep rules comment
  - <<: *rule_defaults
    rule_id: known
    name: known
    listen_addr: 127.0.0.1
    listen_port: 2201
    target_addr: 127.0.0.1
    target_port: 22
    bandwidth_limit:
      rate: 1024
    traffic_quota:
      daily: 1000
      action: block
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if len(cfg.UnknownFields) != 0 {
		t.Fatalf("unknown fields = %v, want none", cfg.UnknownFields)
	}
	if cfg.Rules[0].Bandwidth == nil || cfg.Rules[0].TrafficQuota == nil {
		t.Fatalf("anchor-merged policy was lost: %+v", cfg.Rules[0])
	}
}

func TestParseDNSFallbacksDefaultsCustomAndSystemOnly(t *testing.T) {
	omitted, err := Parse([]byte("version: 1\nrules: []\n"))
	if err != nil {
		t.Fatalf("parse omitted dns_fallbacks: %v", err)
	}
	if omitted.DNSFallbacks != nil {
		t.Fatalf("expected nil DNSFallbacks when omitted, got %v", *omitted.DNSFallbacks)
	}
	if want := []string{"223.5.5.5:53", "119.29.29.29:53"}; !reflect.DeepEqual(omitted.EffectiveDNSFallbacks(), want) {
		t.Fatalf("default EffectiveDNSFallbacks = %v, want %v", omitted.EffectiveDNSFallbacks(), want)
	}

	overseas, err := Parse([]byte("version: 1\ndns_fallbacks:\n  - 1.1.1.1\n  - 8.8.8.8:53\n  - 2606:4700:4700::1111\n  - 1.1.1.1:53\nrules: []\n"))
	if err != nil {
		t.Fatalf("parse overseas dns_fallbacks: %v", err)
	}
	if len(overseas.UnknownFields) != 0 {
		t.Fatalf("dns_fallbacks flagged as unknown field: %v", overseas.UnknownFields)
	}
	wantOverseas := []string{"1.1.1.1:53", "8.8.8.8:53", "[2606:4700:4700::1111]:53"}
	if !reflect.DeepEqual(overseas.EffectiveDNSFallbacks(), wantOverseas) {
		t.Fatalf("overseas EffectiveDNSFallbacks = %v, want %v", overseas.EffectiveDNSFallbacks(), wantOverseas)
	}

	disabled, err := Parse([]byte("version: 1\ndns_fallbacks: []\nrules: []\n"))
	if err != nil {
		t.Fatalf("parse empty dns_fallbacks: %v", err)
	}
	if disabled.DNSFallbacks == nil || len(disabled.EffectiveDNSFallbacks()) != 0 {
		t.Fatalf("empty dns_fallbacks should disable fallbacks, got %v", disabled.EffectiveDNSFallbacks())
	}
}

func TestParseRejectsInvalidDNSFallbacks(t *testing.T) {
	invalid := []string{
		"version: 1\ndns_fallbacks: [dns.google]\nrules: []\n",
		"version: 1\ndns_fallbacks: ['1.1.1.1:99999']\nrules: []\n",
		"version: 1\ndns_fallbacks: ['0.0.0.0']\nrules: []\n",
		"version: 1\ndns_fallbacks: ['1.1.1.1','1.0.0.1','8.8.8.8','8.8.4.4','9.9.9.9','149.112.112.112','208.67.222.222','208.67.220.220','4.2.2.1']\nrules: []\n",
	}
	for _, raw := range invalid {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Fatalf("expected invalid dns_fallbacks to fail: %s", raw)
		}
	}
}
