package ruleedit

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/precheck"
)

// fakeClient is an in-memory ruleedit.Client with configurable responses so
// tests never need a running daemon.
type fakeClient struct {
	snapshot    *controlapi.ConfigRulesResponse
	snapshotErr error

	precheckResp *controlapi.PrecheckResponse
	precheckErr  error
	applyResp    *controlapi.ApplyResponse
	applyErr     error

	precheckCalls int
	applyCalls    int

	precheckMatch string
	applyMatch    string
	precheckSeen  []controlapi.ConfigRulesRequest
	applySeen     []controlapi.ConfigRulesRequest
}

func (f *fakeClient) ConfigRules(context.Context) (*controlapi.ConfigRulesResponse, error) {
	return f.snapshot, f.snapshotErr
}

func (f *fakeClient) Precheck(_ context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.PrecheckResponse, error) {
	f.precheckCalls++
	f.precheckMatch = match
	f.precheckSeen = append(f.precheckSeen, draft)
	return f.precheckResp, f.precheckErr
}

func (f *fakeClient) Apply(_ context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.ApplyResponse, error) {
	f.applyCalls++
	f.applyMatch = match
	f.applySeen = append(f.applySeen, draft)
	return f.applyResp, f.applyErr
}

func writeSnapshot(rules ...engine.Rule) *controlapi.ConfigRulesResponse {
	return &controlapi.ConfigRulesResponse{
		Revision:       "rev-1",
		Writable:       true,
		UDPMaxSessions: 256,
		Rules:          rules,
		ETag:           `"rev-1"`,
	}
}

func baseSpec() RuleSpec {
	return RuleSpec{
		RuleID:     "web",
		Name:       "web forward",
		Protocol:   "tcp",
		ListenPort: 8080,
		TargetAddr: "203.0.113.10",
		TargetPort: 80,
	}
}

// rulesEqual compares the rule fields used by these tests.
func rulesEqual(a, b []engine.Rule) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		left, right := a[index], b[index]
		if left.RuleID != right.RuleID || left.Name != right.Name ||
			left.Protocol != right.Protocol || left.ListenAddr != right.ListenAddr ||
			left.ListenPort != right.ListenPort || left.TargetAddr != right.TargetAddr ||
			left.TargetPort != right.TargetPort || left.Enabled != right.Enabled ||
			left.CreatedTime != right.CreatedTime || left.Revision != right.Revision {
			return false
		}
	}
	return true
}

func TestBuildAppliesDefaults(t *testing.T) {
	rule, err := Build(baseSpec())
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	if rule.ListenAddr != "127.0.0.1" {
		t.Fatalf("listen address = %q, want the loopback default", rule.ListenAddr)
	}
	if !rule.Enabled {
		t.Fatalf("rule must default to enabled: %+v", rule)
	}
	if rule.Protocol != engine.ProtocolTCP {
		t.Fatalf("protocol = %q, want tcp", rule.Protocol)
	}

	// Protocol and name values are normalized and trimmed.
	input := baseSpec()
	input.Protocol = " UDP "
	input.Name = "  udp forward  "
	rule, err = Build(input)
	if err != nil {
		t.Fatalf("Build returned error: %v", err)
	}
	if rule.Protocol != engine.ProtocolUDP || rule.Name != "udp forward" {
		t.Fatalf("normalized rule = %+v", rule)
	}
}

func TestBuildRequiresLoopbackConfirmation(t *testing.T) {
	input := baseSpec()
	input.ListenAddr = "0.0.0.0"
	_, err := Build(input)
	if err == nil || !strings.Contains(err.Error(), "allow_non_loopback") {
		t.Fatalf("error = %v, want the non-loopback confirmation error", err)
	}

	input.AllowNonLoopback = true
	rule, err := Build(input)
	if err != nil {
		t.Fatalf("confirmed Build returned error: %v", err)
	}
	if rule.ListenAddr != "0.0.0.0" {
		t.Fatalf("listen address = %q, want 0.0.0.0", rule.ListenAddr)
	}
}

func TestBuildRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*RuleSpec)
		want string
	}{
		{"missing rule id", func(in *RuleSpec) { in.RuleID = " " }, "rule_id"},
		{"missing name", func(in *RuleSpec) { in.Name = " " }, "name"},
		{"unknown protocol", func(in *RuleSpec) { in.Protocol = "sctp" }, "protocol must be one of: tcp, udp, tcp+udp"},
		{"disabled protocol", func(in *RuleSpec) { in.Protocol = "http" }, "protocol must be one of: tcp, udp, tcp+udp"},
		{"listen port zero", func(in *RuleSpec) { in.ListenPort = 0 }, "listen_port must be between 1 and 65535"},
		{"listen port high", func(in *RuleSpec) { in.ListenPort = 70000 }, "listen_port must be between 1 and 65535"},
		{"missing target", func(in *RuleSpec) { in.TargetAddr = "" }, "target_addr is required"},
		{"target port high", func(in *RuleSpec) { in.TargetPort = 65536 }, "target_port must be between 1 and 65535"},
		{"bad rate unit", func(in *RuleSpec) { in.Bandwidth = &BandwidthSpec{Rate: "10 flops"} }, "bandwidth_limit.rate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := baseSpec()
			tc.mut(&input)
			_, err := Build(input)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestBuildRejectsBandwidthConflict(t *testing.T) {
	input := baseSpec()
	input.Bandwidth = &BandwidthSpec{Rate: "100 Mbps", Upload: "50 Mbps"}
	_, err := Build(input)
	if err == nil || !strings.Contains(err.Error(), "bandwidth_limit.rate cannot be combined with upload or download") {
		t.Fatalf("error = %v, want the rate/upload conflict error", err)
	}
}

func TestParseHelpers(t *testing.T) {
	rate, err := ParseRate("  ", "bandwidth_limit.rate")
	if err != nil || rate != 0 {
		t.Fatalf("empty ParseRate = (%v, %v), want (0, nil)", rate, err)
	}
	rate, err = ParseRate("100 Mbps", "bandwidth_limit.rate")
	if err != nil || rate != engine.ByteRate(12_500_000) {
		t.Fatalf("ParseRate = (%v, %v), want (12500000, nil)", rate, err)
	}
	if _, err := ParseRate("10 flops", "bandwidth_limit.rate"); err == nil || !strings.Contains(err.Error(), "bandwidth_limit.rate") {
		t.Fatalf("error = %v, want it to mention the field name", err)
	}

	size, err := ParseSize("", "traffic_quota.daily")
	if err != nil || size != 0 {
		t.Fatalf("empty ParseSize = (%v, %v), want (0, nil)", size, err)
	}
	size, err = ParseSize("50GB", "traffic_quota.daily")
	if err != nil || size != engine.ByteSize(50_000_000_000) {
		t.Fatalf("ParseSize = (%v, %v), want (50000000000, nil)", size, err)
	}

	limit, err := ParseBandwidth(BandwidthSpec{Upload: "50 Mbps"})
	if err != nil {
		t.Fatalf("ParseBandwidth returned error: %v", err)
	}
	if limit == nil || limit.Rate != 0 || limit.Upload != engine.ByteRate(6_250_000) || limit.Download != 0 {
		t.Fatalf("ParseBandwidth = %+v", limit)
	}

	quota, err := ParseQuota(QuotaSpec{Daily: "50GB", Timezone: " Asia/Shanghai "})
	if err != nil {
		t.Fatalf("ParseQuota returned error: %v", err)
	}
	if quota == nil || quota.Daily != engine.ByteSize(50_000_000_000) || quota.Monthly != 0 ||
		quota.Timezone != "Asia/Shanghai" || quota.Action != "block" {
		t.Fatalf("ParseQuota = %+v", quota)
	}
}

func TestFinalizeStandardizesAndValidates(t *testing.T) {
	rule := engine.Rule{RuleID: " web ", Name: " web ", Protocol: engine.ProtocolTCP, ListenPort: 8080, TargetAddr: "203.0.113.10", TargetPort: 80}
	if err := Finalize(&rule); err != nil {
		t.Fatalf("Finalize returned error: %v", err)
	}
	if rule.RuleID != "web" || rule.Name != "web" {
		t.Fatalf("rule was not standardized: %+v", rule)
	}

	invalid := engine.Rule{Protocol: engine.ProtocolTCP, ListenPort: 8080}
	err := Finalize(&invalid)
	if err == nil || !strings.HasPrefix(err.Error(), "invalid rule: ") {
		t.Fatalf("error = %v, want an invalid rule wrapper", err)
	}

	if err := Finalize(nil); err == nil {
		t.Fatalf("Finalize(nil) must fail")
	}
}

func TestUpsertCreatesAppendsAndKeepsInput(t *testing.T) {
	rule := engine.Rule{RuleID: "web", Name: "web"}
	next, created := Upsert(nil, rule)
	if !created || len(next) != 1 || next[0].RuleID != "web" {
		t.Fatalf("Upsert(nil, web) = (%v, %v)", next, created)
	}

	rules := []engine.Rule{
		{RuleID: "ssh", Name: "ssh", CreatedTime: 111},
		{RuleID: "web", Name: "old", CreatedTime: 222, Revision: 7},
	}
	before := append([]engine.Rule(nil), rules...)
	next, created = Upsert(rules, engine.Rule{RuleID: "proxy", Name: "proxy"})
	if !created || len(next) != 3 || next[2].RuleID != "proxy" {
		t.Fatalf("append upsert = (%v, %v)", next, created)
	}
	if !rulesEqual(rules, before) {
		t.Fatalf("input slice was modified: %+v", rules)
	}
}

func TestUpsertReplacesSamePosition(t *testing.T) {
	rules := []engine.Rule{
		{RuleID: "ssh", Name: "ssh", CreatedTime: 111},
		{RuleID: "web", Name: "old", CreatedTime: 222, Revision: 7},
	}
	before := append([]engine.Rule(nil), rules...)
	next, created := Upsert(rules, engine.Rule{RuleID: "web", Name: "new"})
	if created {
		t.Fatalf("replacing an existing rule must not report created")
	}
	if len(next) != 2 || next[0].RuleID != "ssh" || next[1].RuleID != "web" || next[1].Name != "new" {
		t.Fatalf("replace upsert = %+v", next)
	}
	if !rulesEqual(rules, before) {
		t.Fatalf("input slice was modified: %+v", rules)
	}
}

func TestDeleteRemovesRuleAndRejectsUnknownID(t *testing.T) {
	rules := []engine.Rule{{RuleID: "ssh", Name: "ssh"}, {RuleID: "web", Name: "web"}}
	before := append([]engine.Rule(nil), rules...)
	next, removed, err := Delete(rules, "web")
	if err != nil {
		t.Fatalf("Delete returned error: %v", err)
	}
	if removed.RuleID != "web" {
		t.Fatalf("removed rule = %+v", removed)
	}
	if len(next) != 1 || next[0].RuleID != "ssh" {
		t.Fatalf("rules after delete = %+v", next)
	}
	if !rulesEqual(rules, before) {
		t.Fatalf("input slice was modified: %+v", rules)
	}

	next, removed, err = Delete(rules, "nope")
	var notFound *NotFoundError
	if !errors.As(err, &notFound) || notFound.RuleID != "nope" {
		t.Fatalf("error = %v, want a NotFoundError for nope", err)
	}
	if err.Error() != `forwarding rule "nope" was not found` {
		t.Fatalf("error text = %q", err.Error())
	}
	if next != nil || removed.RuleID != "" {
		t.Fatalf("unknown delete = (%v, %+v)", next, removed)
	}
}

func TestSetEnabledTogglesAndReportsUnchanged(t *testing.T) {
	rules := []engine.Rule{{RuleID: "ssh", Name: "ssh", Enabled: true}, {RuleID: "web", Name: "web", Enabled: false}}
	before := append([]engine.Rule(nil), rules...)

	next, updated, err := SetEnabled(rules, "web", true)
	if err != nil {
		t.Fatalf("SetEnabled returned error: %v", err)
	}
	if !updated.Enabled || len(next) != 2 || !next[1].Enabled {
		t.Fatalf("enable = (%+v, %+v)", next, updated)
	}
	if !rulesEqual(rules, before) {
		t.Fatalf("input slice was modified: %+v", rules)
	}

	// Already in the requested state: ErrUnchanged with the untouched rule.
	next, updated, err = SetEnabled(rules, "ssh", true)
	if !errors.Is(err, ErrUnchanged) {
		t.Fatalf("error = %v, want ErrUnchanged", err)
	}
	if updated.RuleID != "ssh" || !updated.Enabled {
		t.Fatalf("unchanged rule = %+v", updated)
	}
	if !rulesEqual(next, before) {
		t.Fatalf("unchanged next = %+v", next)
	}

	if _, _, err := SetEnabled(rules, "nope", true); !errors.As(err, new(*NotFoundError)) {
		t.Fatalf("error = %v, want NotFoundError", err)
	}
}

func TestMutateDryRunPrechecksWithSnapshotContext(t *testing.T) {
	client := &fakeClient{snapshot: writeSnapshot(engine.Rule{RuleID: "ssh", Name: "ssh", Enabled: true})}
	client.precheckResp = &controlapi.PrecheckResponse{
		Revision: "rev-1",
		Diff:     []controlapi.ConfigRuleDiff{{RuleID: "web", ConfigAction: "add"}},
		Precheck: precheck.Result{OK: true},
	}
	replacement := engine.Rule{RuleID: "web", Name: "web", Protocol: engine.ProtocolTCP, ListenAddr: "127.0.0.1", ListenPort: 8080, TargetAddr: "203.0.113.10", TargetPort: 80, Enabled: true}

	result, err := Mutate(context.Background(), client, Mutation{
		RuleID: "web",
		DryRun: true,
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			return append(rules, replacement), &replacement, true, nil
		},
	})
	if err != nil {
		t.Fatalf("Mutate returned error: %v", err)
	}
	if client.precheckCalls != 1 || client.applyCalls != 0 {
		t.Fatalf("precheck calls = %d, apply calls = %d", client.precheckCalls, client.applyCalls)
	}
	if client.precheckMatch != `"rev-1"` {
		t.Fatalf("precheck If-Match = %q, want the snapshot ETag", client.precheckMatch)
	}
	draft := client.precheckSeen[0]
	if draft.UDPMaxSessions != 256 || len(draft.Rules) != 2 {
		t.Fatalf("draft must keep udp_max_sessions and the other rule: %+v", draft)
	}
	if !result.DryRun || result.Applied || !result.Created {
		t.Fatalf("unexpected dry-run result flags: %+v", result)
	}
	if result.Revision != "rev-1" {
		t.Fatalf("revision = %q, want the snapshot revision", result.Revision)
	}
	if result.Precheck == nil || !result.Precheck.OK {
		t.Fatalf("precheck result missing: %+v", result.Precheck)
	}
	if len(result.Diff) != 1 || result.Diff[0].RuleID != "web" {
		t.Fatalf("diff missing: %+v", result.Diff)
	}
	if result.Rule == nil || result.Rule.RuleID != "web" {
		t.Fatalf("result rule = %+v", result.Rule)
	}
}

func TestMutateAppliesAndPrefersResponseRule(t *testing.T) {
	client := &fakeClient{snapshot: writeSnapshot()}
	client.applyResp = &controlapi.ApplyResponse{
		Revision: "rev-2",
		Rules: []engine.Rule{
			{RuleID: "web", Name: "web forward", Protocol: engine.ProtocolTCP, ListenAddr: "127.0.0.1", ListenPort: 8080, TargetAddr: "198.51.100.7", TargetPort: 8080, Enabled: true, Revision: 9},
		},
		Result: engine.ApplyResult{AppliedRules: 1, TotalRules: 1},
	}
	callbackRule := engine.Rule{RuleID: "web", Name: "web forward", Protocol: engine.ProtocolTCP, ListenAddr: "127.0.0.1", ListenPort: 8080, TargetAddr: "203.0.113.10", TargetPort: 80, Enabled: true}

	result, err := Mutate(context.Background(), client, Mutation{
		RuleID: "web",
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			return append(rules, callbackRule), &callbackRule, true, nil
		},
	})
	if err != nil {
		t.Fatalf("Mutate returned error: %v", err)
	}
	if client.applyCalls != 1 || client.precheckCalls != 0 {
		t.Fatalf("apply calls = %d, precheck calls = %d", client.applyCalls, client.precheckCalls)
	}
	if client.applyMatch != `"rev-1"` {
		t.Fatalf("apply If-Match = %q, want the snapshot ETag", client.applyMatch)
	}
	if client.applySeen[0].UDPMaxSessions != 256 {
		t.Fatalf("apply draft lost udp_max_sessions: %+v", client.applySeen[0])
	}
	if !result.Applied || result.DryRun {
		t.Fatalf("unexpected apply result flags: %+v", result)
	}
	if result.Revision != "rev-2" {
		t.Fatalf("revision = %q, want rev-2 from the apply response", result.Revision)
	}
	// The reported rule comes from the daemon response, not the draft.
	if result.Rule == nil || result.Rule.TargetAddr != "198.51.100.7" || result.Rule.Revision != 9 {
		t.Fatalf("result rule = %+v, want the applied response rule", result.Rule)
	}
	if result.ApplyResult == nil || result.ApplyResult.AppliedRules != 1 {
		t.Fatalf("apply result = %+v", result.ApplyResult)
	}
}

func TestMutateUnchangedSkipsDaemon(t *testing.T) {
	client := &fakeClient{snapshot: writeSnapshot(engine.Rule{RuleID: "web", Name: "web", Enabled: true})}
	current := engine.Rule{RuleID: "web", Name: "web", Enabled: true}

	result, err := Mutate(context.Background(), client, Mutation{
		RuleID: "web",
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			return rules, &current, false, ErrUnchanged
		},
	})
	if err != nil {
		t.Fatalf("Mutate returned error: %v", err)
	}
	if !result.Unchanged || result.Applied || result.Created {
		t.Fatalf("unexpected unchanged flags: %+v", result)
	}
	if result.Rule == nil || result.Rule.RuleID != "web" {
		t.Fatalf("unchanged rule = %+v", result.Rule)
	}
	if client.precheckCalls != 0 || client.applyCalls != 0 {
		t.Fatalf("unchanged mutation contacted the daemon: precheck %d, apply %d", client.precheckCalls, client.applyCalls)
	}
}

func TestMutateGuardsSnapshotAndWritability(t *testing.T) {
	noop := func([]engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
		t.Fatal("mutation must not run before the snapshot guards")
		return nil, nil, false, nil
	}

	client := &fakeClient{snapshot: writeSnapshot()}
	client.snapshot.Writable = false
	_, err := Mutate(context.Background(), client, Mutation{RuleID: "web", Mutate: noop})
	if err == nil || !strings.Contains(err.Error(), "cannot write the daemon configuration") {
		t.Fatalf("error = %v, want the writable guard", err)
	}
	if client.precheckCalls != 0 || client.applyCalls != 0 {
		t.Fatalf("read-only snapshot reached the daemon: precheck %d, apply %d", client.precheckCalls, client.applyCalls)
	}

	client = &fakeClient{}
	if _, err := Mutate(context.Background(), client, Mutation{RuleID: "web", Mutate: noop}); err == nil || err.Error() != "read configured rules: empty response" {
		t.Fatalf("error = %v, want the empty snapshot response error", err)
	}

	snapshotErr := errors.New("connection refused")
	client = &fakeClient{snapshotErr: snapshotErr}
	_, err = Mutate(context.Background(), client, Mutation{RuleID: "web", Mutate: noop})
	if !errors.Is(err, snapshotErr) || !strings.Contains(err.Error(), "read configured rules") {
		t.Fatalf("error = %v, want read configured rules wrapping the snapshot error", err)
	}
}

func TestMutateEmptyDaemonResponses(t *testing.T) {
	client := &fakeClient{snapshot: writeSnapshot()}
	client.precheckResp = nil
	_, err := Mutate(context.Background(), client, Mutation{
		RuleID: "web",
		DryRun: true,
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			return rules, nil, false, nil
		},
	})
	if err == nil || err.Error() != "precheck draft: empty response" {
		t.Fatalf("error = %v, want the empty precheck response error", err)
	}

	client = &fakeClient{snapshot: writeSnapshot()}
	client.applyResp = nil
	_, err = Mutate(context.Background(), client, Mutation{
		RuleID: "web",
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			return rules, nil, false, nil
		},
	})
	if err == nil || err.Error() != "apply draft: empty response" {
		t.Fatalf("error = %v, want the empty apply response error", err)
	}
}

func TestMutateMapsWriteStatuses(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusPreconditionFailed, "the configuration was modified concurrently"},
		{http.StatusForbidden, "an admin management token is required"},
		{http.StatusUnprocessableEntity, "the draft failed precheck validation"},
		{http.StatusServiceUnavailable, "the daemon rejected the apply and rolled back"},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			mutate := func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
				return rules, nil, false, nil
			}

			client := &fakeClient{snapshot: writeSnapshot()}
			client.applyErr = &controlapi.APIError{StatusCode: tc.status, Message: "daemon said no"}
			_, err := Mutate(context.Background(), client, Mutation{RuleID: "web", Mutate: mutate})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "daemon said no") {
				t.Fatalf("daemon message was dropped: %v", err)
			}

			client = &fakeClient{snapshot: writeSnapshot()}
			client.precheckErr = &controlapi.APIError{StatusCode: tc.status, Message: "daemon said no"}
			_, err = Mutate(context.Background(), client, Mutation{RuleID: "web", DryRun: true, Mutate: mutate})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("dry-run error = %v, want it to mention %q", err, tc.want)
			}
			if client.applyCalls != 0 {
				t.Fatalf("failed precheck fell through to apply: %d calls", client.applyCalls)
			}
		})
	}
}
