package mcpserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/internal/ruleedit"
	"github.com/cloudapp3/vmflow/precheck"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	toolUpsertForwardingRule     = "upsert_forwarding_rule"
	toolDeleteForwardingRule     = "delete_forwarding_rule"
	toolSetForwardingRuleEnabled = "set_forwarding_rule_enabled"
)

var (
	writeAnnotations = &mcp.ToolAnnotations{
		ReadOnlyHint:   false,
		OpenWorldHint:  boolPtr(false),
		IdempotentHint: true,
	}
	deleteAnnotations = &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		OpenWorldHint:   boolPtr(false),
		IdempotentHint:  true,
		DestructiveHint: boolPtr(true),
	}
)

// bandwidthLimitInput, trafficQuotaInput, and upsertForwardingRuleInput are
// the write-tool input types, shared verbatim with the vmflow rule CLI
// through the ruleedit package.
type (
	bandwidthLimitInput       = ruleedit.BandwidthSpec
	trafficQuotaInput         = ruleedit.QuotaSpec
	upsertForwardingRuleInput = ruleedit.RuleSpec
)

type deleteForwardingRuleInput struct {
	RuleID string `json:"rule_id" jsonschema:"ID of the rule to delete"`
	DryRun bool   `json:"dry_run,omitempty" jsonschema:"validate the deletion through daemon precheck without applying it"`
}

type setForwardingRuleEnabledInput struct {
	RuleID  string `json:"rule_id" jsonschema:"ID of the rule to enable or disable"`
	Enabled bool   `json:"enabled" jsonschema:"true starts the rule, false stops it"`
	DryRun  bool   `json:"dry_run,omitempty" jsonschema:"validate the change through daemon precheck without applying it"`
}

// mutateForwardingRuleOutput is the shared result of one write-tool call.
type mutateForwardingRuleOutput struct {
	Action      string                      `json:"action"`
	Applied     bool                        `json:"applied"`
	DryRun      bool                        `json:"dry_run"`
	Revision    string                      `json:"revision,omitempty"`
	Rule        *forwardingRuleView         `json:"rule,omitempty"`
	Diff        []controlapi.ConfigRuleDiff `json:"diff,omitempty"`
	Precheck    *precheck.Result            `json:"precheck,omitempty"`
	ApplyResult *engine.ApplyResult         `json:"apply_result,omitempty"`
	Issues      []string                    `json:"issues"`
}

func registerWriteTools(server *mcp.Server, handlers *toolHandlers) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        toolUpsertForwardingRule,
		Title:       "Create or update a forwarding rule",
		Description: "Create one forwarding rule or replace the configuration of an existing rule by rule_id. Other rules are left untouched. The input is the complete desired rule state, so inspect the current rule with get_forwarding_rule before modifying it. Set dry_run=true to validate without applying.",
		Annotations: writeAnnotations,
	}, handlers.upsertForwardingRule)
	mcp.AddTool(server, &mcp.Tool{
		Name:        toolDeleteForwardingRule,
		Title:       "Delete a forwarding rule",
		Description: "Remove one forwarding rule by rule_id and stop its listeners. Other rules are left untouched. Set dry_run=true to validate without applying.",
		Annotations: deleteAnnotations,
	}, handlers.deleteForwardingRule)
	mcp.AddTool(server, &mcp.Tool{
		Name:        toolSetForwardingRuleEnabled,
		Title:       "Start or stop a forwarding rule",
		Description: "Enable or disable one forwarding rule by rule_id without changing its configuration. Set dry_run=true to validate without applying.",
		Annotations: writeAnnotations,
	}, handlers.setForwardingRuleEnabled)
}

// ruleEditClient adapts the MCP read and write backends to the shared
// ruleedit.Client interface.
type ruleEditClient struct {
	read  backend
	write writeBackend
}

func (c ruleEditClient) ConfigRules(ctx context.Context) (*controlapi.ConfigRulesResponse, error) {
	return c.read.ConfigRules(ctx)
}

func (c ruleEditClient) Precheck(ctx context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.PrecheckResponse, error) {
	return c.write.Precheck(ctx, match, draft)
}

func (c ruleEditClient) Apply(ctx context.Context, match string, draft controlapi.ConfigRulesRequest) (*controlapi.ApplyResponse, error) {
	return c.write.Apply(ctx, match, draft)
}

func (t *toolHandlers) upsertForwardingRule(ctx context.Context, _ *mcp.CallToolRequest, input upsertForwardingRuleInput) (*mcp.CallToolResult, mutateForwardingRuleOutput, error) {
	rule, err := ruleedit.Build(input)
	if err != nil {
		return nil, mutateForwardingRuleOutput{}, err
	}
	return t.mutateRule(ctx, rule.RuleID, input.DryRun, "updated", func(rules []engine.Rule) ([]engine.Rule, bool, *engine.Rule, error) {
		for index := range rules {
			if rules[index].RuleID != rule.RuleID {
				continue
			}
			// Preserve server-managed identity fields; the daemon bumps
			// revision and updated_time on commit.
			rule.CreatedTime = rules[index].CreatedTime
			rule.Revision = rules[index].Revision
			break
		}
		next, created := ruleedit.Upsert(rules, rule)
		return next, created, &rule, nil
	})
}

func (t *toolHandlers) deleteForwardingRule(ctx context.Context, _ *mcp.CallToolRequest, input deleteForwardingRuleInput) (*mcp.CallToolResult, mutateForwardingRuleOutput, error) {
	ruleID, err := ruleedit.NormalizeRuleID(input.RuleID)
	if err != nil {
		return nil, mutateForwardingRuleOutput{}, err
	}
	return t.mutateRule(ctx, ruleID, input.DryRun, "deleted", func(rules []engine.Rule) ([]engine.Rule, bool, *engine.Rule, error) {
		next, removed, err := ruleedit.Delete(rules, ruleID)
		if err != nil {
			return nil, false, nil, err
		}
		return next, false, &removed, nil
	})
}

func (t *toolHandlers) setForwardingRuleEnabled(ctx context.Context, _ *mcp.CallToolRequest, input setForwardingRuleEnabledInput) (*mcp.CallToolResult, mutateForwardingRuleOutput, error) {
	ruleID, err := ruleedit.NormalizeRuleID(input.RuleID)
	if err != nil {
		return nil, mutateForwardingRuleOutput{}, err
	}
	action := "disabled"
	if input.Enabled {
		action = "enabled"
	}
	return t.mutateRule(ctx, ruleID, input.DryRun, action, func(rules []engine.Rule) ([]engine.Rule, bool, *engine.Rule, error) {
		next, updated, err := ruleedit.SetEnabled(rules, ruleID, input.Enabled)
		if err != nil {
			if errors.Is(err, ruleedit.ErrUnchanged) {
				return next, false, &updated, err
			}
			return nil, false, nil, err
		}
		return next, false, &updated, nil
	})
}

// mutateRule keeps the MCP-specific parts of the shared single-rule flow:
// gating on write mode, validating the rule ID, acquiring tool capacity, and
// mapping the shared result onto mutateForwardingRuleOutput.
func (t *toolHandlers) mutateRule(ctx context.Context, rawRuleID string, dryRun bool, action string, mutate func(rules []engine.Rule) ([]engine.Rule, bool, *engine.Rule, error)) (*mcp.CallToolResult, mutateForwardingRuleOutput, error) {
	out := mutateForwardingRuleOutput{Action: action, DryRun: dryRun, Issues: []string{}}
	if t.write == nil {
		return nil, out, writeDisabled()
	}
	ruleID, err := ruleedit.NormalizeRuleID(rawRuleID)
	if err != nil {
		return nil, out, err
	}

	ctx, release, err := t.acquire(ctx, precheckToolTimeout)
	if err != nil {
		return nil, out, err
	}
	defer release()

	result, err := ruleedit.Mutate(ctx, ruleEditClient{read: t.backend, write: t.write}, ruleedit.Mutation{
		RuleID: ruleID,
		DryRun: dryRun,
		Mutate: func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			next, created, resultRule, err := mutate(rules)
			return next, resultRule, created, err
		},
	})
	if err != nil {
		return nil, out, err
	}
	return nil, writeResultToOutput(action, result, out), nil
}

// writeResultToOutput maps a ruleedit.Result onto the MCP output structure,
// preserving the action labels and issue strings the write tools report.
func writeResultToOutput(action string, result ruleedit.Result, out mutateForwardingRuleOutput) mutateForwardingRuleOutput {
	switch {
	case result.Unchanged:
		out.Action = "unchanged"
	case result.Created:
		out.Action = "created"
	}
	out.Applied = result.Applied
	out.Revision = result.Revision
	out.Rule = ruleViewPtr(result.Rule)
	out.Diff = result.Diff
	out.Precheck = result.Precheck
	out.ApplyResult = result.ApplyResult
	if result.Unchanged {
		out.Issues = append(out.Issues, ruleedit.ErrUnchanged.Error())
	}
	if out.Precheck != nil && !out.Precheck.OK {
		out.Issues = append(out.Issues, fmt.Sprintf("precheck reported %d error(s) and %d warning(s)", out.Precheck.ErrorCount, out.Precheck.WarningCount))
	}
	return out
}
