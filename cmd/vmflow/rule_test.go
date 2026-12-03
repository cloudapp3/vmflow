package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudapp3/vmflow/config"
	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/internal/i18n"
	"github.com/cloudapp3/vmflow/internal/ruleedit"
)

func TestParseRuleOptionsRuleIDPlacement(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantID  string
		wantErr string
	}{
		{name: "id first", args: []string{"edit", "web", "-name", "renamed"}, wantID: "web"},
		{name: "id last", args: []string{"edit", "-name", "renamed", "web"}, wantID: "web"},
		{name: "rm id first", args: []string{"rm", "web", "-json"}, wantID: "web"},
		{name: "rm id last", args: []string{"rm", "-json", "web"}, wantID: "web"},
		{name: "disable id last", args: []string{"disable", "-dry-run", "web"}, wantID: "web"},
		{name: "id in middle rejected", args: []string{"edit", "-name", "renamed", "web", "-json"}, wantErr: "only one rule ID"},
		{name: "id missing", args: []string{"edit", "-name", "renamed"}, wantErr: "requires a rule ID"},
		{name: "id extra", args: []string{"rm", "web", "other"}, wantErr: "only one rule ID"},
		{name: "id blank", args: []string{"rm", "  "}, wantErr: "requires a rule ID"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			options, err := parseRuleOptions(tc.args, &output, i18n.New(i18n.English))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseRuleOptions(%v) error = %v, want containing %q", tc.args, err, tc.wantErr)
				}
				if options.action == "" {
					t.Fatalf("parseRuleOptions(%v) kept no action for the usage line: %+v", tc.args, options)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRuleOptions(%v) failed: %v", tc.args, err)
			}
			if options.ruleID != tc.wantID {
				t.Fatalf("parseRuleOptions(%v) rule ID = %q, want %q", tc.args, options.ruleID, tc.wantID)
			}
			if tc.args[0] == "edit" && (!options.patch.provided["name"] || options.patch.name != "renamed") {
				t.Fatalf("parseRuleOptions(%v) did not record the name patch: %+v", tc.args, options.patch)
			}
		})
	}

	t.Run("action aliases", func(t *testing.T) {
		var output bytes.Buffer
		for _, tc := range []struct {
			raw  string
			args []string
			want string
		}{
			{raw: "ls", args: []string{"ls"}, want: "list"},
			{raw: "LIST", args: []string{"LIST"}, want: "list"},
			{raw: "remove", args: []string{"remove", "web"}, want: "rm"},
		} {
			options, err := parseRuleOptions(tc.args, &output, i18n.New(i18n.English))
			if err != nil {
				t.Fatalf("parseRuleOptions(%q) failed: %v", tc.raw, err)
			}
			if options.action != tc.want {
				t.Fatalf("parseRuleOptions(%q) action = %q, want %q", tc.raw, options.action, tc.want)
			}
		}
	})
}

func TestParseRuleOptionsRejectsInvalidActionsAndRequiredFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no action", args: nil, wantErr: "specify an action"},
		{name: "unknown action", args: []string{"frobnicate"}, wantErr: "unknown action"},
		{name: "add without id or name", args: []string{"add"}, wantErr: "requires -id or -name"},
		{name: "add without listen port", args: []string{"add", "-name", "web"}, wantErr: "requires -listen-port"},
		{name: "add without target address", args: []string{"add", "-name", "web", "-listen-port", "8080"}, wantErr: "requires -target-address"},
		{name: "add without target port", args: []string{"add", "-name", "web", "-listen-port", "8080", "-target-address", "10.0.0.5"}, wantErr: "requires -target-port"},
		{name: "negative max conn", args: []string{"add", "-name", "web", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80", "-max-conn", "-5"}, wantErr: "-max-conn must not be negative"},
		{name: "negative idle timeout", args: []string{"add", "-name", "web", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80", "-idle-timeout", "-1"}, wantErr: "-idle-timeout must not be negative"},
		{name: "listen port too high", args: []string{"add", "-name", "web", "-listen-port", "70000", "-target-address", "10.0.0.5", "-target-port", "80"}, wantErr: "-listen-port must be between 1 and 65535"},
		{name: "target port too low", args: []string{"add", "-name", "web", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "0"}, wantErr: "requires -target-port"},
		{name: "invalid protocol", args: []string{"add", "-name", "web", "-protocol", "http", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80"}, wantErr: "protocol must be tcp, udp, or tcp+udp"},
		{name: "source ip without mode", args: []string{"add", "-name", "web", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80", "-source-ip", "10.0.0.1"}, wantErr: "source-ip-mode"},
		{name: "list rejects positionals", args: []string{"list", "extra"}, wantErr: "unexpected argument"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			_, err := parseRuleOptions(tc.args, &output, i18n.New(i18n.English))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parseRuleOptions(%v) error = %v, want containing %q", tc.args, err, tc.wantErr)
			}
		})
	}
}

func TestParseRuleOptionsAddSpec(t *testing.T) {
	var output bytes.Buffer
	options, err := parseRuleOptions([]string{
		"add", "-name", "Web Server", "-protocol", "udp", "-listen-port", "5353",
		"-target-address", " 10.0.0.5 ", "-target-port", "53", "-max-conn", "100",
		"-source-ip-mode", "allowlist", "-source-ip", "10.0.0.1,10.0.0.2", "-source-ip", "10.0.0.3",
	}, &output, i18n.New(i18n.English))
	if err != nil {
		t.Fatalf("parseRuleOptions add failed: %v", err)
	}
	if options.action != "add" || options.spec.DryRun || options.spec.AllowNonLoopback {
		t.Fatalf("unexpected add options: %+v", options)
	}
	spec := options.spec
	if spec.RuleID != "web-server" || spec.Name != "Web Server" {
		t.Fatalf("rule ID = %q, name = %q, want slug web-server and name Web Server", spec.RuleID, spec.Name)
	}
	if spec.Protocol != "udp" || spec.ListenAddr != "127.0.0.1" || spec.ListenPort != 5353 {
		t.Fatalf("unexpected listen fields: %+v", spec)
	}
	if spec.TargetAddr != "10.0.0.5" || spec.TargetPort != 53 {
		t.Fatalf("unexpected target fields: %+v", spec)
	}
	if spec.MaxConn != 100 || len(spec.SourceIPs) != 3 || spec.SourceIPMode != "allowlist" {
		t.Fatalf("unexpected policy fields: %+v", spec)
	}

	options, err = parseRuleOptions([]string{"add", "-id", "web", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80", "-disabled"}, &output, i18n.New(i18n.English))
	if err != nil {
		t.Fatalf("parseRuleOptions add -id -disabled failed: %v", err)
	}
	if options.spec.RuleID != "web" || options.spec.Name != "web" {
		t.Fatalf("-id did not derive the name: %+v", options.spec)
	}
	if options.spec.Enabled == nil || *options.spec.Enabled {
		t.Fatalf("-disabled must create the rule disabled: %+v", options.spec.Enabled)
	}

	// An explicitly empty -listen-address is the loopback default, not an
	// empty address that would trip the non-loopback gate.
	options, err = parseRuleOptions([]string{"add", "-name", "local", "-listen-address=", "-listen-port", "8080", "-target-address", "10.0.0.5", "-target-port", "80"}, &output, i18n.New(i18n.English))
	if err != nil {
		t.Fatalf("parseRuleOptions add -listen-address= failed: %v", err)
	}
	if options.spec.ListenAddr != "127.0.0.1" {
		t.Fatalf("-listen-address= left the listen address %q, want the loopback default", options.spec.ListenAddr)
	}
}

func TestParseRuleOptionsEditPatch(t *testing.T) {
	var output bytes.Buffer
	options, err := parseRuleOptions([]string{
		"edit", "web", "-bandwidth", "100 Mbps", "-bandwidth-upload", "",
		"-quota-daily=", "-source-ip=", "-remark", "note",
	}, &output, i18n.New(i18n.English))
	if err != nil {
		t.Fatalf("parseRuleOptions edit failed: %v", err)
	}
	provided := options.patch.provided
	for _, name := range []string{"bandwidth", "bandwidth-upload", "quota-daily", "source-ip", "remark"} {
		if !provided[name] {
			t.Fatalf("edit patch did not record -%s as provided: %+v", name, provided)
		}
	}
	if provided["target-port"] || provided["listen-port"] {
		t.Fatalf("edit patch recorded flags that were not given: %+v", provided)
	}
	if options.patch.bandwidth != "100 Mbps" || options.patch.bandwidthUpload != "" {
		t.Fatalf("unexpected bandwidth patch: %+v", options.patch)
	}

	if _, err := parseRuleOptions([]string{"edit", "web", "-protocol", "http"}, &output, i18n.New(i18n.English)); err == nil || !strings.Contains(err.Error(), "protocol must be tcp, udp, or tcp+udp") {
		t.Fatalf("edit with an invalid protocol error = %v, want the protocol message", err)
	}
	if _, err := parseRuleOptions([]string{"edit", "web", "-listen-port", "0"}, &output, i18n.New(i18n.English)); err == nil || !strings.Contains(err.Error(), "-listen-port must be between 1 and 65535") {
		t.Fatalf("edit with an invalid listen port error = %v, want port range", err)
	}
	if _, err := parseRuleOptions([]string{"edit", "web", "-max-conn", "-1"}, &output, i18n.New(i18n.English)); err == nil || !strings.Contains(err.Error(), "-max-conn must not be negative") {
		t.Fatalf("edit with a negative max-conn error = %v, want negative", err)
	}
	if _, err := parseRuleOptions([]string{"edit", "web", "-bandwidth", "fast"}, &output, i18n.New(i18n.English)); err == nil || !strings.Contains(err.Error(), "invalid forwarding rule") {
		t.Fatalf("edit with an unparsable bandwidth error = %v, want invalid rule", err)
	}
}

func TestParseRuleOptionsHelp(t *testing.T) {
	var output bytes.Buffer
	if _, err := parseRuleOptions([]string{"-h"}, &output, i18n.New(i18n.English)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help error = %v, want flag.ErrHelp", err)
	}
	text := output.String()
	if !strings.Contains(text, "vmflow rule") || !strings.Contains(text, "Usage:") {
		t.Fatalf("unexpected rule help: %q", text)
	}
	if strings.Contains(text, "cli.rule") {
		t.Fatalf("rule help leaked a translation key: %s", text)
	}

	output.Reset()
	if _, err := parseRuleOptions([]string{"add", "-h"}, &output, i18n.New(i18n.English)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("add help error = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(output.String(), "vmflow rule add") {
		t.Fatalf("add help does not mention the action: %q", output.String())
	}
}

func TestParseRuleOptionsHelpInChinese(t *testing.T) {
	var output bytes.Buffer
	if _, err := parseRuleOptions([]string{"-h"}, &output, i18n.New(i18n.SimplifiedChinese)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help error = %v, want flag.ErrHelp", err)
	}
	text := output.String()
	for _, want := range []string{"用法", "管理转发规则", "停用一条规则"} {
		if !strings.Contains(text, want) {
			t.Fatalf("Chinese rule help does not contain %q: %s", want, text)
		}
	}
	if strings.Contains(text, "cli.rule") {
		t.Fatalf("Chinese rule help leaked a translation key: %s", text)
	}

	output.Reset()
	if _, err := parseRuleOptions([]string{"add", "-h"}, &output, i18n.New(i18n.SimplifiedChinese)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("add help error = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{"源 IP 策略", "对称限速"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("Chinese add help does not contain %q: %s", want, output.String())
		}
	}

	output.Reset()
	if _, err := parseRuleOptions([]string{"rm", "-h"}, &output, i18n.New(i18n.SimplifiedChinese)); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("rm help error = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(output.String(), "用法：vmflow rule rm") {
		t.Fatalf("Chinese rm help is missing the action usage: %q", output.String())
	}
}

func TestRulePatchApplyPreservesUnsetFields(t *testing.T) {
	base := engine.Rule{
		RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP,
		ListenAddr: "127.0.0.1", ListenPort: 8080,
		TargetAddr: "10.0.0.5", TargetPort: 80,
		Enabled: false, SpeedLimit: 1024, MaxConn: 10, IdleTimeout: 30,
		Domains: []string{"example.com"}, Remark: "note",
		Revision: 7, CreatedTime: 1234,
	}
	got, err := (rulePatch{provided: map[string]bool{"target-port": true}, targetPort: 8081}).apply(base)
	if err != nil {
		t.Fatalf("patch apply failed: %v", err)
	}
	if got.TargetPort != 8081 {
		t.Fatalf("target port = %d, want 8081", got.TargetPort)
	}
	if got.Enabled || got.SpeedLimit != 1024 || got.MaxConn != 10 || got.IdleTimeout != 30 {
		t.Fatalf("unset fields changed: %+v", got)
	}
	if got.CreatedTime != 1234 || got.Revision != 7 {
		t.Fatalf("metadata changed: created=%d revision=%d", got.CreatedTime, got.Revision)
	}
	if !strings.EqualFold(string(got.Protocol), "tcp") || got.Name != "web" || got.ListenPort != 8080 || got.Remark != "note" {
		t.Fatalf("unset fields changed: %+v", got)
	}
	if len(got.Domains) != 1 || got.Domains[0] != "example.com" {
		t.Fatalf("domains changed: %+v", got.Domains)
	}
}

func TestRulePatchApplyPolicyFamilies(t *testing.T) {
	rate, err := ruleedit.ParseRate("100 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := ruleedit.ParseRate("50 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	download, err := ruleedit.ParseRate("200 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	daily, err := ruleedit.ParseSize("50GB", "test")
	if err != nil {
		t.Fatal(err)
	}
	monthly, err := ruleedit.ParseSize("1TB", "test")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("bandwidth set and clear", func(t *testing.T) {
		got, err := (rulePatch{provided: map[string]bool{"bandwidth": true}, bandwidth: "100 Mbps"}).apply(engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2})
		if err != nil {
			t.Fatalf("bandwidth set failed: %v", err)
		}
		if got.Bandwidth == nil || got.Bandwidth.Rate != rate {
			t.Fatalf("bandwidth = %+v, want rate %d", got.Bandwidth, rate)
		}

		got, err = (rulePatch{provided: map[string]bool{"bandwidth": true}}).apply(got)
		if err != nil {
			t.Fatalf("bandwidth clear failed: %v", err)
		}
		if got.Bandwidth != nil {
			t.Fatalf("bandwidth = %+v, want cleared", got.Bandwidth)
		}
	})

	t.Run("directional bandwidth edits only their own field", func(t *testing.T) {
		base := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2, Bandwidth: &engine.BandwidthLimit{Rate: rate}}
		// Adding a directional limit while a symmetric rate exists fails validation.
		_, err := (rulePatch{provided: map[string]bool{"bandwidth-upload": true}, bandwidthUpload: "50 Mbps"}).apply(base)
		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("upload with existing rate error = %v, want a conflict", err)
		}

		mixed := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2, Bandwidth: &engine.BandwidthLimit{Upload: upload, Download: download}}
		got, err := (rulePatch{provided: map[string]bool{"bandwidth-upload": true}}).apply(mixed)
		if err != nil {
			t.Fatalf("upload clear failed: %v", err)
		}
		if got.Bandwidth.Upload != 0 || got.Bandwidth.Download != download {
			t.Fatalf("bandwidth = %+v, want upload cleared and download preserved", got.Bandwidth)
		}
	})

	t.Run("quota set and clear", func(t *testing.T) {
		got, err := (rulePatch{provided: map[string]bool{"quota-daily": true}, quotaDaily: "50GB"}).apply(engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2})
		if err != nil {
			t.Fatalf("quota set failed: %v", err)
		}
		if got.TrafficQuota == nil || got.TrafficQuota.Daily != daily || got.TrafficQuota.Action != "block" {
			t.Fatalf("quota = %+v, want daily %d", got.TrafficQuota, daily)
		}

		got.TrafficQuota = &engine.TrafficQuota{Daily: daily, Monthly: monthly, Action: "block"}
		got, err = (rulePatch{provided: map[string]bool{"quota-daily": true}, quotaDaily: ""}).apply(got)
		if err != nil {
			t.Fatalf("daily clear failed: %v", err)
		}
		if got.TrafficQuota == nil || got.TrafficQuota.Daily != 0 || got.TrafficQuota.Monthly != monthly {
			t.Fatalf("quota = %+v, want daily cleared and monthly preserved", got.TrafficQuota)
		}

		got, err = (rulePatch{provided: map[string]bool{"quota-monthly": true}, quotaMonthly: ""}).apply(got)
		if err != nil {
			t.Fatalf("monthly clear failed: %v", err)
		}
		if got.TrafficQuota != nil {
			t.Fatalf("quota = %+v, want removed", got.TrafficQuota)
		}
	})

	t.Run("quota timezone edits in place", func(t *testing.T) {
		base := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2, TrafficQuota: &engine.TrafficQuota{Daily: daily, Action: "block"}}
		got, err := (rulePatch{provided: map[string]bool{"quota-timezone": true}, quotaTimezone: "Asia/Shanghai"}).apply(base)
		if err != nil {
			t.Fatalf("timezone change failed: %v", err)
		}
		if got.TrafficQuota == nil || got.TrafficQuota.Timezone != "Asia/Shanghai" || got.TrafficQuota.Daily != daily {
			t.Fatalf("quota = %+v, want timezone changed and daily preserved", got.TrafficQuota)
		}
	})
}

func TestRulePatchApplySourceIPConstraints(t *testing.T) {
	base := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2}

	t.Run("set with mode", func(t *testing.T) {
		got, err := (rulePatch{
			provided:     map[string]bool{"source-ip": true, "source-ip-mode": true},
			sourceIPs:    []string{"10.0.0.1", "10.0.0.2"},
			sourceIPMode: "denylist",
		}).apply(base)
		if err != nil {
			t.Fatalf("source-ip set failed: %v", err)
		}
		if got.SourceIPMode != engine.SourceIPModeDenylist || len(got.SourceIPs) != 2 {
			t.Fatalf("source policy = %q %v, want denylist with 2 entries", got.SourceIPMode, got.SourceIPs)
		}
	})

	t.Run("set keeps the existing mode", func(t *testing.T) {
		existing := base
		existing.SourceIPMode = engine.SourceIPModeAllowlist
		got, err := (rulePatch{provided: map[string]bool{"source-ip": true}, sourceIPs: []string{"10.0.0.9"}}).apply(existing)
		if err != nil {
			t.Fatalf("source-ip set failed: %v", err)
		}
		if got.SourceIPMode != engine.SourceIPModeAllowlist || len(got.SourceIPs) != 1 {
			t.Fatalf("source policy = %q %v, want allowlist preserved", got.SourceIPMode, got.SourceIPs)
		}
	})

	t.Run("set without any mode fails", func(t *testing.T) {
		_, err := (rulePatch{provided: map[string]bool{"source-ip": true}, sourceIPs: []string{"10.0.0.9"}}).apply(base)
		if !errors.Is(err, errRuleSourceIPModeRequired) {
			t.Fatalf("source-ip without mode error = %v, want errRuleSourceIPModeRequired", err)
		}
	})

	t.Run("clear resets the policy", func(t *testing.T) {
		existing := base
		existing.SourceIPMode = engine.SourceIPModeDenylist
		existing.SourceIPs = []string{"10.0.0.1"}
		got, err := (rulePatch{provided: map[string]bool{"source-ip": true}}).apply(existing)
		if err != nil {
			t.Fatalf("source-ip clear failed: %v", err)
		}
		if got.SourceIPMode != "" || len(got.SourceIPs) != 0 {
			t.Fatalf("source policy = %q %v, want cleared", got.SourceIPMode, got.SourceIPs)
		}
	})

	t.Run("mode without entries fails validation", func(t *testing.T) {
		_, err := (rulePatch{provided: map[string]bool{"source-ip-mode": true}, sourceIPMode: "allowlist"}).apply(base)
		if err == nil || !strings.Contains(err.Error(), "source_ip_mode") {
			t.Fatalf("mode-only error = %v, want source_ip_mode validation failure", err)
		}
	})
}

func TestPolicySummary(t *testing.T) {
	rate, err := ruleedit.ParseRate("100 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := ruleedit.ParseRate("50 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	download, err := ruleedit.ParseRate("200 Mbps", "test")
	if err != nil {
		t.Fatal(err)
	}
	daily, err := ruleedit.ParseSize("50GB", "test")
	if err != nil {
		t.Fatal(err)
	}
	monthly, err := ruleedit.ParseSize("1TB", "test")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		rule engine.Rule
		want string
	}{
		{name: "empty", rule: engine.Rule{}, want: ""},
		{name: "symmetric bandwidth", rule: engine.Rule{Bandwidth: &engine.BandwidthLimit{Rate: rate}}, want: "bandwidth 100 Mbps"},
		{name: "directional bandwidth", rule: engine.Rule{Bandwidth: &engine.BandwidthLimit{Upload: upload, Download: download}}, want: "upload 50 Mbps, download 200 Mbps"},
		{name: "quotas", rule: engine.Rule{TrafficQuota: &engine.TrafficQuota{Daily: daily, Monthly: monthly}}, want: "daily 50 GB, monthly 1 TB"},
		{name: "allowlist and max conn", rule: engine.Rule{SourceIPMode: engine.SourceIPModeAllowlist, SourceIPs: []string{"a", "b"}, MaxConn: 100}, want: "allowlist 2, max_conn 100"},
		{name: "denylist", rule: engine.Rule{SourceIPMode: engine.SourceIPModeDenylist, SourceIPs: []string{"a"}}, want: "denylist 1"},
		{
			name: "everything",
			rule: engine.Rule{
				Bandwidth:    &engine.BandwidthLimit{Rate: rate},
				TrafficQuota: &engine.TrafficQuota{Daily: daily},
				SourceIPMode: engine.SourceIPModeAllowlist,
				SourceIPs:    []string{"a"},
				MaxConn:      100,
			},
			want: "bandwidth 100 Mbps, daily 50 GB, allowlist 1, max_conn 100",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := policySummary(tc.rule); got != tc.want {
				t.Fatalf("policySummary() = %q, want %q", got, tc.want)
			}
		})
	}
}

// ── end-to-end tests against an in-process daemon ───────────────────

const ruleTestConfigTemplate = `version: 1
auth:
  enabled: true
  tokens:
    - name: admin
      token: admin-secret
      role: admin
    - name: viewer
      token: viewer-secret
      role: viewer
rules: []
`

func freeRulePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// startRuleTestDaemon runs an in-process daemon with authentication enabled and
// returns its management address together with the config path it writes to.
func startRuleTestDaemon(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(ruleTestConfigTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ControlPort = freeRulePort(t)

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan error, 1)
	done := make(chan error, 1)
	var readyInfo runtimeReadyInfo
	reporter := func(info runtimeReadyInfo) { readyInfo = info }
	go func() {
		done <- runForwardingWithReadyAndReporter(ctx, cfg, cfg, configPath, testLogger(), ready, reporter)
	}()
	select {
	case err := <-ready:
		if err != nil {
			cancel()
			t.Fatalf("daemon readiness failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for daemon readiness")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon shutdown failed: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for daemon shutdown")
		}
	})
	return readyInfo.ControlAddress, configPath
}

// runRuleCommand parses and executes one rule command against the daemon at
// address, returning its stdout and stderr. Exit codes map to the returned
// error: parse failures and runtime failures surface as errors. The connection
// flags are placed so both positional ID forms stay valid.
func runRuleCommand(t *testing.T, address, token string, args []string) (string, string, error) {
	t.Helper()
	if len(args) == 0 {
		t.Fatal("runRuleCommand requires an action")
	}
	rest := args[1:]
	full := []string{args[0]}
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		full = append(full, rest[0])
		rest = rest[1:]
	}
	full = append(full, "-addr", address, "-token", token)
	full = append(full, rest...)
	translator := i18n.New(i18n.English)
	options, err := parseRuleOptions(full, io.Discard, translator)
	if err != nil {
		return "", "", err
	}
	client := controlapi.NewClient(options.addr, options.token)
	var stdout, stderr bytes.Buffer
	err = executeRule(context.Background(), client, options, strings.NewReader(""), &stdout, &stderr, translator)
	return stdout.String(), stderr.String(), err
}

func ruleDiskRules(t *testing.T, configPath string) []engine.Rule {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		t.Fatalf("parse written config: %v", err)
	}
	return cfg.Rules
}

func assertRuleOnDisk(t *testing.T, configPath, ruleID string) engine.Rule {
	t.Helper()
	for _, rule := range ruleDiskRules(t, configPath) {
		if rule.RuleID == ruleID {
			return rule
		}
	}
	t.Fatalf("rule %q is missing from %s", ruleID, configPath)
	return engine.Rule{}
}

func TestRuleEndToEndAgainstRunningDaemon(t *testing.T) {
	address, configPath := startRuleTestDaemon(t)
	runRule := func(args []string) (string, error) {
		t.Helper()
		stdout, _, err := runRuleCommand(t, address, "admin-secret", args)
		return stdout, err
	}

	t.Run("list starts empty", func(t *testing.T) {
		stdout, err := runRule([]string{"list"})
		if err != nil {
			t.Fatalf("rule list failed: %v", err)
		}
		if !strings.Contains(stdout, "Rule ID") || !strings.Contains(stdout, "State") {
			t.Fatalf("rule list table missing headers: %q", stdout)
		}
		if rules := ruleDiskRules(t, configPath); len(rules) != 0 {
			t.Fatalf("expected an empty config, got %+v", rules)
		}
	})

	var listenPort int
	t.Run("add applies and persists", func(t *testing.T) {
		listenPort = freeRulePort(t)
		stdout, err := runRule([]string{"add", "-name", "web", "-listen-port", strconv.Itoa(listenPort), "-target-address", "127.0.0.1", "-target-port", "22"})
		if err != nil {
			t.Fatalf("rule add failed: %v", err)
		}
		wantSummary := fmt.Sprintf("Rule: web (tcp 127.0.0.1:%d -> 127.0.0.1:22)", listenPort)
		if !strings.Contains(stdout, wantSummary) {
			t.Fatalf("rule add summary = %q, want containing %q", stdout, wantSummary)
		}
		if !strings.Contains(stdout, "added and applied") {
			t.Fatalf("rule add output = %q, want the applied action", stdout)
		}
		rule := assertRuleOnDisk(t, configPath, "web")
		if rule.TargetPort != 22 || rule.ListenPort != listenPort || !rule.Enabled {
			t.Fatalf("persisted rule = %+v", rule)
		}
	})

	t.Run("list renders the rule and json", func(t *testing.T) {
		stdout, err := runRule([]string{"list"})
		if err != nil {
			t.Fatalf("rule list failed: %v", err)
		}
		if !strings.Contains(stdout, "web") || !strings.Contains(stdout, strconv.Itoa(listenPort)) {
			t.Fatalf("rule list table = %q, want the web row", stdout)
		}

		stdout, err = runRule([]string{"list", "-json"})
		if err != nil {
			t.Fatalf("rule list -json failed: %v", err)
		}
		var listed struct {
			Revision string        `json:"revision"`
			Writable bool          `json:"writable"`
			Rules    []engine.Rule `json:"rules"`
		}
		if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
			t.Fatalf("decode list -json output %q: %v", stdout, err)
		}
		if !listed.Writable || len(listed.Rules) != 1 || listed.Rules[0].RuleID != "web" {
			t.Fatalf("list -json payload = %+v", listed)
		}
	})

	t.Run("edit changes only given fields", func(t *testing.T) {
		stdout, err := runRule([]string{"edit", "web", "-target-port", "2222", "-remark", "changed"})
		if err != nil {
			t.Fatalf("rule edit failed: %v", err)
		}
		if !strings.Contains(stdout, "updated and applied") {
			t.Fatalf("rule edit output = %q, want the updated action", stdout)
		}
		rule := assertRuleOnDisk(t, configPath, "web")
		if rule.TargetPort != 2222 || rule.Remark != "changed" {
			t.Fatalf("persisted rule = %+v", rule)
		}
		if rule.ListenPort != listenPort || !rule.Enabled || rule.SpeedLimit != 0 {
			t.Fatalf("edit changed unset fields: %+v", rule)
		}

		stdout, err = runRule([]string{"edit", "-name", "web-renamed", "web"})
		if err != nil {
			t.Fatalf("rule edit with trailing ID failed: %v", err)
		}
		if rule := assertRuleOnDisk(t, configPath, "web"); rule.Name != "web-renamed" {
			t.Fatalf("persisted rule name = %q, want web-renamed", rule.Name)
		}
	})

	t.Run("disable enable and unchanged", func(t *testing.T) {
		stdout, err := runRule([]string{"disable", "web"})
		if err != nil {
			t.Fatalf("rule disable failed: %v", err)
		}
		if !strings.Contains(stdout, "disabled") {
			t.Fatalf("rule disable output = %q", stdout)
		}
		if rule := assertRuleOnDisk(t, configPath, "web"); rule.Enabled {
			t.Fatalf("rule still enabled after disable: %+v", rule)
		}

		stdout, err = runRule([]string{"disable", "web"})
		if err != nil {
			t.Fatalf("second disable failed: %v", err)
		}
		if !strings.Contains(stdout, "already in the requested state") {
			t.Fatalf("unchanged output = %q", stdout)
		}

		stdout, err = runRule([]string{"enable", "-json", "web"})
		if err != nil {
			t.Fatalf("rule enable failed: %v", err)
		}
		var output ruleChangeOutput
		if err := json.Unmarshal([]byte(stdout), &output); err != nil {
			t.Fatalf("decode enable -json output %q: %v", stdout, err)
		}
		if output.Action != "enabled" || !output.Applied {
			t.Fatalf("enable -json payload = %+v", output)
		}
		if rule := assertRuleOnDisk(t, configPath, "web"); !rule.Enabled {
			t.Fatalf("rule still disabled after enable: %+v", rule)
		}
	})

	t.Run("dry-run prechecks without applying", func(t *testing.T) {
		port := freeRulePort(t)
		stdout, err := runRule([]string{"add", "-id", "draft", "-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22", "-dry-run"})
		if err != nil {
			t.Fatalf("rule add -dry-run failed: %v", err)
		}
		if !strings.Contains(stdout, "precheck passed") || !strings.Contains(stdout, "-dry-run") {
			t.Fatalf("dry-run output = %q", stdout)
		}
		for _, rule := range ruleDiskRules(t, configPath) {
			if rule.RuleID == "draft" {
				t.Fatalf("dry-run persisted the rule: %+v", rule)
			}
		}

		stdout, err = runRule([]string{"add", "-id", "draft", "-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22", "-dry-run", "-json"})
		if err != nil {
			t.Fatalf("rule add -dry-run -json failed: %v", err)
		}
		var output ruleChangeOutput
		if err := json.Unmarshal([]byte(stdout), &output); err != nil {
			t.Fatalf("decode dry-run -json output %q: %v", stdout, err)
		}
		if output.Action != "created" || output.Applied || !output.DryRun {
			t.Fatalf("dry-run -json payload = %+v", output)
		}
	})

	t.Run("duplicate id fails", func(t *testing.T) {
		port := freeRulePort(t)
		_, _, err := runRuleCommand(t, address, "admin-secret", []string{"add", "-id", "web", "-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22"})
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "vmflow rule edit web") {
			t.Fatalf("duplicate add error = %v, want the exists hint", err)
		}
	})

	t.Run("viewer token is read-only", func(t *testing.T) {
		_, _, err := runRuleCommand(t, address, "viewer-secret", []string{"disable", "web"})
		if err == nil || !strings.Contains(err.Error(), "cannot modify rules") {
			t.Fatalf("viewer disable error = %v, want the read-only message", err)
		}
	})

	t.Run("non-loopback listen requires yes outside a terminal", func(t *testing.T) {
		port := freeRulePort(t)
		_, _, err := runRuleCommand(t, address, "admin-secret", []string{
			"add", "-name", "public", "-listen-address", "192.0.2.10",
			"-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22",
		})
		if err == nil || !strings.Contains(err.Error(), "may accept remote traffic") {
			t.Fatalf("non-loopback add error = %v, want the remote traffic refusal", err)
		}
		for _, rule := range ruleDiskRules(t, configPath) {
			if rule.RuleID == "public" {
				t.Fatalf("non-loopback add persisted the rule: %+v", rule)
			}
		}
	})

	t.Run("rm deletes and reports missing", func(t *testing.T) {
		stdout, err := runRule([]string{"rm", "web"})
		if err != nil {
			t.Fatalf("rule rm failed: %v", err)
		}
		if !strings.Contains(stdout, "deleted") {
			t.Fatalf("rule rm output = %q", stdout)
		}
		for _, rule := range ruleDiskRules(t, configPath) {
			if rule.RuleID == "web" {
				t.Fatalf("rule rm left the rule on disk: %+v", rule)
			}
		}

		_, _, err = runRuleCommand(t, address, "admin-secret", []string{"rm", "web"})
		if err == nil || !strings.Contains(err.Error(), "rule not found: web") {
			t.Fatalf("rm of a missing rule error = %v, want not found", err)
		}
		_, _, err = runRuleCommand(t, address, "admin-secret", []string{"enable", "missing"})
		if err == nil || !strings.Contains(err.Error(), "rule not found: missing") {
			t.Fatalf("enable of a missing rule error = %v, want not found", err)
		}
	})

	t.Run("wrong token gets the token hint", func(t *testing.T) {
		for _, action := range [][]string{{"list"}, {"disable", "web"}} {
			_, _, err := runRuleCommand(t, address, "not-a-token", action)
			if err == nil || !strings.Contains(err.Error(), "VMFLOW_CONTROL_TOKEN") {
				t.Fatalf("%v with a wrong token error = %v, want the token hint", action, err)
			}
		}
	})
}

func TestRuleAddJSONOutput(t *testing.T) {
	address, configPath := startRuleTestDaemon(t)
	port := freeRulePort(t)
	stdout, _, err := runRuleCommand(t, address, "admin-secret", []string{
		"add", "-id", "webj", "-listen-port", strconv.Itoa(port),
		"-target-address", "127.0.0.1", "-target-port", "22", "-json",
	})
	if err != nil {
		t.Fatalf("rule add -json failed: %v", err)
	}
	var output ruleChangeOutput
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		t.Fatalf("decode add -json output %q: %v", stdout, err)
	}
	if output.Action != "created" || !output.Applied || output.DryRun {
		t.Fatalf("add -json payload = %+v", output)
	}
	if output.Revision == "" || output.Rule == nil || output.Rule.RuleID != "webj" || output.ApplyResult == nil {
		t.Fatalf("add -json payload = %+v", output)
	}
	if rule := assertRuleOnDisk(t, configPath, "webj"); rule.RuleID != "webj" {
		t.Fatalf("persisted rule = %+v", rule)
	}
}

func TestRuleExplainsStoppedDaemon(t *testing.T) {
	closed := freeRulePort(t)
	address := fmt.Sprintf("http://127.0.0.1:%d", closed)
	_, _, err := runRuleCommand(t, address, "admin-secret", []string{"list"})
	if err == nil || !strings.Contains(err.Error(), "daemon is not running ("+address+")") || !strings.Contains(err.Error(), "vmflow init") {
		t.Fatalf("list against a stopped daemon error = %v, want the daemon_stopped hint naming the address", err)
	}
	_, _, err = runRuleCommand(t, address, "admin-secret", []string{"add", "-name", "web", "-listen-port", "1", "-target-address", "127.0.0.1", "-target-port", "2"})
	if err == nil || !strings.Contains(err.Error(), "daemon is not running ("+address+")") {
		t.Fatalf("add against a stopped daemon error = %v, want the daemon_stopped hint naming the address", err)
	}
}

// A port that accepts connections but is not a vmflow daemon must not be
// reported as "not running"; the message names the address and the failure.
func TestRuleReportsUnreachableNonDaemonPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			_ = connection.Close()
		}
	}()
	address := "http://" + listener.Addr().String()

	_, _, err = runRuleCommand(t, address, "admin-secret", []string{"list"})
	if err == nil || strings.Contains(err.Error(), "not running") || !strings.Contains(err.Error(), address) {
		t.Fatalf("list against a non-daemon port error = %v, want a request failure naming %s", err, address)
	}
}

// The table pads by display width, so CJK headers (two cells per character)
// line up with ASCII data the way text/tabwriter cannot do.
func TestWriteRuleTableAlignsCJKHeaders(t *testing.T) {
	var output bytes.Buffer
	writeRuleTable(&output,
		[]string{"规则 ID", "状态", "协议"},
		[][]string{{"web", "启用", "tcp"}, {"db", "停用", "tcp+udp"}},
	)
	want := "规则 ID  状态  协议\n" +
		"web      启用  tcp\n" +
		"db       停用  tcp+udp\n"
	if got := output.String(); got != want {
		t.Fatalf("writeRuleTable() =\n%q\nwant\n%q", got, want)
	}
}

// A precheck error leaves the configuration untouched and nothing on stdout.
func TestRulePrecheckFailureAppliesNothing(t *testing.T) {
	address, configPath := startRuleTestDaemon(t)
	port := freeRulePort(t)
	stdout, _, err := runRuleCommand(t, address, "admin-secret", []string{
		"add", "-id", "first", "-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22",
	})
	if err != nil {
		t.Fatalf("first add failed: %v", err)
	}

	stdout, stderr, err := runRuleCommand(t, address, "admin-secret", []string{
		"add", "-id", "second", "-listen-port", strconv.Itoa(port), "-target-address", "127.0.0.1", "-target-port", "22",
	})
	if err == nil || !strings.Contains(err.Error(), "precheck failed") {
		t.Fatalf("conflicting add error = %v, want a precheck failure", err)
	}
	if stdout != "" {
		t.Fatalf("failed precheck wrote to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "second") {
		t.Fatalf("precheck findings do not name the rejected rule: %q", stderr)
	}
	assertRuleOnDisk(t, configPath, "first")
	for _, rule := range ruleDiskRules(t, configPath) {
		if rule.RuleID == "second" {
			t.Fatalf("rejected rule reached the configuration: %+v", rule)
		}
	}
}

// In an interactive session a non-loopback listen address asks first: "n"
// stops before the daemon is contacted, "y" carries on.
func TestRuleInteractiveNonLoopbackConfirmation(t *testing.T) {
	address, configPath := startRuleTestDaemon(t)
	// 192.0.2.10 (TEST-NET-1) cannot be bound here, so an accepted change ends
	// in a precheck error and never opens a public listener from a test.
	args := []string{"add", "-name", "public", "-listen-address", "192.0.2.10", "-listen-port", "28084", "-target-address", "127.0.0.1", "-target-port", "22"}

	for _, answer := range []string{"n", "y"} {
		full := append([]string{"add", "-addr", address, "-token", "admin-secret"}, args[1:]...)
		options, err := parseRuleOptions(full, io.Discard, i18n.New(i18n.English))
		if err != nil {
			t.Fatalf("parse with answer %q failed: %v", answer, err)
		}
		options.interactive = true
		var stdout, stderr bytes.Buffer
		err = executeRule(context.Background(), controlapi.NewClient(options.addr, options.token), options, strings.NewReader(answer+"\n"), &stdout, &stderr, i18n.New(i18n.English))
		if !strings.Contains(stdout.String(), "may accept remote traffic") {
			t.Fatalf("answer %q: the confirmation prompt was not shown: %q", answer, stdout.String())
		}
		switch answer {
		case "n":
			if !errors.Is(err, errRuleAborted) {
				t.Fatalf("declining the prompt error = %v, want errRuleAborted", err)
			}
		case "y":
			// Accepting goes on to the daemon; the unbindable address then
			// fails precheck instead of being applied.
			if err == nil || !strings.Contains(err.Error(), "precheck failed") {
				t.Fatalf("accepting the prompt error = %v, want the precheck failure", err)
			}
		}
	}
	for _, rule := range ruleDiskRules(t, configPath) {
		if rule.RuleID == "public" {
			t.Fatalf("a confirmed-but-unbindable rule reached the configuration: %+v", rule)
		}
	}
}

func TestRuleRequestDetailIsOneShortLine(t *testing.T) {
	detail := ruleRequestDetail(errors.New("<!DOCTYPE HTML>\n<html>\n  <body>Error code: 404</body>\n</html>\n"))
	if want := "<!DOCTYPE HTML> <html> <body>Error code: 404</body> </html>"; detail != want {
		t.Fatalf("ruleRequestDetail() = %q, want %q", detail, want)
	}
	if long := ruleRequestDetail(errors.New(strings.Repeat("x", 500))); len([]rune(long)) != 201 || !strings.HasSuffix(long, "…") {
		t.Fatalf("long detail = %q (%d runes), want 200 runes plus an ellipsis", long, len([]rune(long)))
	}
}

// The daemon answers 503 for opposite outcomes: a change that is already
// running but unconfirmed on disk, and a failed change whose rollback failed.
func TestRuleMutationErrorMapsWriteOutcomes(t *testing.T) {
	translator := i18n.New(i18n.English)
	options := ruleOptions{addr: "http://127.0.0.1:19090"}
	wrapped := func(status int, body string) error {
		return fmt.Errorf("submit rule change: %w", &controlapi.APIError{StatusCode: status, Body: []byte(body)})
	}

	err := ruleMutationError(options, wrapped(http.StatusServiceUnavailable,
		`{"error":"configuration committed but durability could not be confirmed","committed":true}`), translator)
	if err == nil || !strings.Contains(err.Error(), "already running") || strings.Contains(err.Error(), "degraded") {
		t.Fatalf("committed 503 error = %v, want the already-running notice", err)
	}
	err = ruleMutationError(options, wrapped(http.StatusServiceUnavailable, `{"error":"configuration could not be applied","transaction":{}}`), translator)
	if err == nil || !strings.Contains(err.Error(), "may be degraded") || strings.Contains(err.Error(), "already running") {
		t.Fatalf("rolled-back 503 error = %v, want the neutral degraded notice", err)
	}
	for status, want := range map[int]string{
		http.StatusPreconditionFailed:  "modified by another client",
		http.StatusForbidden:           "cannot modify rules",
		http.StatusUnprocessableEntity: "rejected this change",
		http.StatusUnauthorized:        "VMFLOW_CONTROL_TOKEN",
	} {
		if err := ruleMutationError(options, wrapped(status, `{}`), translator); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("mutation status %d error = %v, want it to mention %q", status, err, want)
		}
	}
}

// The write-specific wording never leaks into a plain read.
func TestRuleReadErrorsStayGeneric(t *testing.T) {
	translator := i18n.New(i18n.English)
	options := ruleOptions{addr: "http://127.0.0.1:19090"}

	err := ruleRequestError(options, &controlapi.APIError{
		StatusCode: http.StatusServiceUnavailable,
		Message:    "configuration committed but durability could not be confirmed",
		Body:       []byte(`{"committed":true}`),
	}, translator)
	if err == nil || !strings.Contains(err.Error(), options.addr) ||
		strings.Contains(err.Error(), "already running") || strings.Contains(err.Error(), "degraded") {
		t.Fatalf("read 503 error = %v, want a plain request failure naming the daemon", err)
	}
	err = ruleRequestError(options, &controlapi.APIError{StatusCode: http.StatusUnauthorized, Message: "unauthorized"}, translator)
	if err == nil || !strings.Contains(err.Error(), "VMFLOW_CONTROL_TOKEN") {
		t.Fatalf("read 401 error = %v, want the token hint", err)
	}
}

func TestWriteRuleAbortedKeepsJSONStdoutClean(t *testing.T) {
	translator := i18n.New(i18n.English)
	var stdout, stderr bytes.Buffer
	writeRuleAborted(&stdout, &stderr, ruleOptions{asJSON: true}, translator)
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "canceled") {
		t.Fatalf("-json abort wrote stdout=%q stderr=%q, want the notice on stderr only", stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	writeRuleAborted(&stdout, &stderr, ruleOptions{}, translator)
	if stderr.Len() != 0 || !strings.Contains(stdout.String(), "canceled") {
		t.Fatalf("plain abort wrote stdout=%q stderr=%q, want the notice on stdout", stdout.String(), stderr.String())
	}
}

func TestRuleEndpoint(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1":   "127.0.0.1:443",
		"fd00::1":     "[fd00::1]:443",
		"[fd00::1]":   "[fd00::1]:443",
		" 127.0.0.1 ": "127.0.0.1:443",
	} {
		if got := ruleEndpoint(addr, 443); got != want {
			t.Fatalf("ruleEndpoint(%q, 443) = %q, want %q", addr, got, want)
		}
	}
}

func TestRulePatchApplyRejectsTimezoneWithoutQuota(t *testing.T) {
	base := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2}
	timezoneOnly := rulePatch{provided: map[string]bool{"quota-timezone": true}, quotaTimezone: "Asia/Shanghai"}

	// Without a quota the timezone would be dropped silently; that is an error.
	if _, err := timezoneOnly.apply(base); !errors.Is(err, errRuleQuotaTimezoneWithoutQuota) {
		t.Fatalf("timezone without quota error = %v, want errRuleQuotaTimezoneWithoutQuota", err)
	}
	_, err := applyRulePatch(timezoneOnly, base, i18n.New(i18n.English))
	if err == nil || !strings.Contains(err.Error(), "no traffic quota") {
		t.Fatalf("localized timezone error = %v, want it to mention the missing quota", err)
	}

	// An existing quota keeps its limit and takes the timezone.
	withQuota := base
	withQuota.TrafficQuota = &engine.TrafficQuota{Daily: engine.ByteSize(1)}
	got, err := timezoneOnly.apply(withQuota)
	if err != nil || got.TrafficQuota == nil || got.TrafficQuota.Timezone != "Asia/Shanghai" || got.TrafficQuota.Daily != 1 {
		t.Fatalf("timezone on an existing quota = (%+v, %v)", got.TrafficQuota, err)
	}
	// A quota given in the same edit takes the timezone too.
	got, err = (rulePatch{
		provided:      map[string]bool{"quota-daily": true, "quota-timezone": true},
		quotaDaily:    "1GB",
		quotaTimezone: "Asia/Shanghai",
	}).apply(base)
	if err != nil || got.TrafficQuota == nil || got.TrafficQuota.Timezone != "Asia/Shanghai" || got.TrafficQuota.Daily == 0 {
		t.Fatalf("timezone with a new quota = (%+v, %v)", got.TrafficQuota, err)
	}
}

func TestApplyRulePatchDoesNotRepeatInvalidRulePrefix(t *testing.T) {
	base := engine.Rule{
		RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenPort: 1, TargetAddr: "10.0.0.5", TargetPort: 2,
		Bandwidth: &engine.BandwidthLimit{Rate: engine.ByteRate(1)},
	}
	_, err := applyRulePatch(rulePatch{provided: map[string]bool{"bandwidth-upload": true}, bandwidthUpload: "50 Mbps"}, base, i18n.New(i18n.English))
	if err == nil || !strings.HasPrefix(err.Error(), "invalid forwarding rule: bandwidth_limit.rate cannot be combined") {
		t.Fatalf("patch validation error = %v, want one localized prefix followed by the engine message", err)
	}
}
