package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/internal/i18n"
	"github.com/cloudapp3/vmflow/internal/ruleedit"
	"github.com/cloudapp3/vmflow/precheck"
)

// ruleProbeTimeout bounds the daemon reachability probe used to explain
// transport failures. It matches the status command's interactive timeout.
const ruleProbeTimeout = 2 * time.Second

var (
	// errRuleAborted reports that the user declined a confirmation prompt.
	errRuleAborted = errors.New("rule change canceled")
	// errRuleSourceIPModeRequired is returned by rulePatch.apply when source IP
	// entries are set without a policy; callers localize it.
	errRuleSourceIPModeRequired = errors.New("source_ip entries require source_ip_mode")
	// errRuleQuotaTimezoneWithoutQuota is returned by rulePatch.apply when a
	// quota timezone is set on a rule that has no quota.
	errRuleQuotaTimezoneWithoutQuota = errors.New("quota timezone requires a traffic quota")
)

// ruleExistsError carries an already-localized "rule already exists" message
// out of a Mutate closure without re-wrapping it.
type ruleExistsError struct {
	message string
}

func (e *ruleExistsError) Error() string {
	return e.message
}

type ruleOptions struct {
	action          string // list|add|edit|rm|enable|disable
	ruleID          string
	addr            string
	token           string
	addressExplicit bool
	tls             controlapi.ClientTLSOptions
	headers         controlapi.HeaderFlags
	dryRun          bool
	yes             bool
	asJSON          bool
	interactive     bool
	configPath      string
	spec            ruleedit.RuleSpec // add
	patch           rulePatch         // edit
}

// rulePatch holds the explicitly provided edit flags. Apply rewrites only the
// provided fields; empty values clear their policy field.
type rulePatch struct {
	name              string
	protocol          string
	listenAddr        string
	listenPort        int
	targetAddr        string
	targetPort        int
	maxConn           int
	idleTimeout       int
	bandwidth         string
	bandwidthUpload   string
	bandwidthDownload string
	quotaDaily        string
	quotaMonthly      string
	quotaTimezone     string
	sourceIPMode      string
	sourceIPs         []string
	remark            string
	provided          map[string]bool
}

func runRuleWithTranslator(args []string, translator *i18n.Translator) {
	translator = translatorOrEnglish(translator)
	options, err := parseRuleOptions(args, os.Stderr, translator)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, ruleUsageLine(options.action, translator))
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(2)
	}
	options.interactive = isTerminalFile(os.Stdin) && isTerminalFile(os.Stdout)

	httpClient := &http.Client{Timeout: 10 * time.Second}
	if options.tls.Any() {
		client, tlsErr := controlapi.NewHTTPClient(options.tls, 10*time.Second)
		if tlsErr != nil {
			fmt.Fprintf(os.Stderr, "%s\n", translator.Tf("cli.error.tls", tlsErr))
			os.Exit(1)
		}
		httpClient = client
	}
	client := controlapi.NewClient(options.addr, options.token)
	client.SetHTTPClient(httpClient)
	client.SetHeaders(options.headers.HTTPHeader())

	if err := executeRule(context.Background(), client, options, os.Stdin, os.Stdout, os.Stderr, translator); err != nil {
		if errors.Is(err, errRuleAborted) {
			writeRuleAborted(os.Stdout, os.Stderr, options, translator)
			return
		}
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}
}

// writeRuleAborted reports a declined confirmation. With -json the notice goes
// to stderr so stdout stays pure JSON.
func writeRuleAborted(stdout, stderr io.Writer, options ruleOptions, translator *i18n.Translator) {
	if options.asJSON {
		fmt.Fprintln(stderr, translator.T("cli.rule.aborted"))
		return
	}
	fmt.Fprintln(stdout, translator.T("cli.rule.aborted"))
}

func ruleUsageLine(action string, translator *i18n.Translator) string {
	translator = translatorOrEnglish(translator)
	switch action {
	case "list", "add":
		return translator.Tf("cli.rule.usage.action", action)
	case "edit", "rm", "enable", "disable":
		return translator.Tf("cli.rule.usage.action_id", action)
	default:
		return translator.T("cli.rule.usage_short")
	}
}

func parseRuleOptions(args []string, output io.Writer, translator *i18n.Translator) (ruleOptions, error) {
	translator = translatorOrEnglish(translator)
	if len(args) == 0 {
		return ruleOptions{}, fmt.Errorf("%s", translator.T("cli.rule.error.action_required"))
	}
	// A leading flag selects no action; parse it with the shared usage so
	// `vmflow rule -h` prints the full help and exits successfully.
	if strings.HasPrefix(args[0], "-") {
		fs := flag.NewFlagSet("rule", flag.ContinueOnError)
		fs.SetOutput(output)
		fs.Usage = func() {
			fmt.Fprintln(output, translator.T("cli.rule.usage"))
			fs.PrintDefaults()
		}
		registerRuleConnectionFlags(fs, output, translator)
		if err := fs.Parse(args); err != nil {
			return ruleOptions{}, err
		}
		return ruleOptions{}, fmt.Errorf("%s", translator.T("cli.rule.error.action_required"))
	}
	action := normalizeRuleAction(args[0])
	if action == "" {
		return ruleOptions{}, fmt.Errorf("%s", translator.Tf("cli.rule.error.unknown_action", args[0]))
	}
	var (
		options ruleOptions
		err     error
	)
	switch action {
	case "list":
		options, err = parseRuleListOptions(args[1:], output, translator)
	case "add":
		options, err = parseRuleAddOptions(args[1:], output, translator)
	case "edit":
		options, err = parseRuleEditOptions(args[1:], output, translator)
	default: // rm, enable, disable
		options, err = parseRuleTargetOptions(action, args[1:], output, translator)
	}
	if err != nil {
		// Keep the action so the caller can print the matching usage line.
		options.action = action
		return options, err
	}
	return options, nil
}

func normalizeRuleAction(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "list", "ls":
		return "list"
	case "add":
		return "add"
	case "edit":
		return "edit"
	case "rm", "remove":
		return "rm"
	case "enable":
		return "enable"
	case "disable":
		return "disable"
	default:
		return ""
	}
}

// ruleConnectionFlags carries the shared daemon connection flags.
type ruleConnectionFlags struct {
	addr       *string
	token      *string
	tls        *controlapi.ClientTLSFlags
	headers    *controlapi.HeaderFlags
	configPath string
}

func registerRuleConnectionFlags(fs *flag.FlagSet, output io.Writer, translator *i18n.Translator) ruleConnectionFlags {
	translator = translatorOrEnglish(translator)
	defaults := loadManagementDefaultsWithTranslator(output, translator)
	connection := ruleConnectionFlags{
		addr:       fs.String("addr", defaults.Address, translator.T("cli.ctl.flag.address")),
		token:      fs.String("token", defaults.Token, translator.T("cli.ctl.flag.token")),
		tls:        controlapi.AddClientTLSFlags(fs),
		headers:    controlapi.AddHeaderFlags(fs),
		configPath: defaults.ConfigPath,
	}
	localizeControlClientFlags(fs, translator)
	return connection
}

func (c ruleConnectionFlags) apply(options *ruleOptions, fs *flag.FlagSet) {
	options.addr = strings.TrimSpace(*c.addr)
	options.token = strings.TrimSpace(*c.token)
	options.tls = c.tls.Opts()
	options.headers = *c.headers
	options.configPath = c.configPath
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "addr" {
			options.addressExplicit = true
		}
	})
}

// ruleValueFlags holds the parsed rule field flags shared by add and edit.
type ruleValueFlags struct {
	id                *string
	name              *string
	protocol          *string
	listenAddr        *string
	listenPort        *int
	targetAddr        *string
	targetPort        *int
	disabled          *bool
	maxConn           *int
	idleTimeout       *int
	bandwidth         *string
	bandwidthUpload   *string
	bandwidthDownload *string
	quotaDaily        *string
	quotaMonthly      *string
	quotaTimezone     *string
	sourceIPMode      *string
	sourceIPs         *[]string
	remark            *string
}

// stringListValue collects repeatable, comma-separated -source-ip entries.
// Empty values are still recorded by flag.Visit so edit can clear the list.
type stringListValue struct {
	target *[]string
}

func (v stringListValue) String() string {
	if v.target == nil {
		return ""
	}
	return strings.Join(*v.target, ",")
}

func (v stringListValue) Set(value string) error {
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			*v.target = append(*v.target, item)
		}
	}
	return nil
}

func registerRuleValueFlags(fs *flag.FlagSet, translator *i18n.Translator, identity bool) ruleValueFlags {
	translator = translatorOrEnglish(translator)
	flags := ruleValueFlags{}
	if identity {
		flags.id = fs.String("id", "", translator.T("cli.rule.flag.id"))
	}
	flags.name = fs.String("name", "", translator.T("cli.rule.flag.name"))
	flags.protocol = fs.String("protocol", "tcp", translator.T("cli.rule.flag.protocol"))
	flags.listenAddr = fs.String("listen-address", "127.0.0.1", translator.T("cli.rule.flag.listen_address"))
	flags.listenPort = fs.Int("listen-port", 0, translator.T("cli.rule.flag.listen_port"))
	flags.targetAddr = fs.String("target-address", "", translator.T("cli.rule.flag.target_address"))
	flags.targetPort = fs.Int("target-port", 0, translator.T("cli.rule.flag.target_port"))
	if identity {
		flags.disabled = fs.Bool("disabled", false, translator.T("cli.rule.flag.disabled"))
	}
	flags.maxConn = fs.Int("max-conn", 0, translator.T("cli.rule.flag.max_conn"))
	flags.idleTimeout = fs.Int("idle-timeout", 0, translator.T("cli.rule.flag.idle_timeout"))
	flags.bandwidth = fs.String("bandwidth", "", translator.T("cli.rule.flag.bandwidth"))
	flags.bandwidthUpload = fs.String("bandwidth-upload", "", translator.T("cli.rule.flag.bandwidth_upload"))
	flags.bandwidthDownload = fs.String("bandwidth-download", "", translator.T("cli.rule.flag.bandwidth_download"))
	flags.quotaDaily = fs.String("quota-daily", "", translator.T("cli.rule.flag.quota_daily"))
	flags.quotaMonthly = fs.String("quota-monthly", "", translator.T("cli.rule.flag.quota_monthly"))
	flags.quotaTimezone = fs.String("quota-timezone", "UTC", translator.T("cli.rule.flag.quota_timezone"))
	flags.sourceIPMode = fs.String("source-ip-mode", "", translator.T("cli.rule.flag.source_ip_mode"))
	sourceIPs := []string{}
	flags.sourceIPs = &sourceIPs
	fs.Var(stringListValue{target: &sourceIPs}, "source-ip", translator.T("cli.rule.flag.source_ip"))
	flags.remark = fs.String("remark", "", translator.T("cli.rule.flag.remark"))
	return flags
}

func parseRuleListOptions(args []string, output io.Writer, translator *i18n.Translator) (ruleOptions, error) {
	translator = translatorOrEnglish(translator)
	fs := flag.NewFlagSet("rule list", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintln(output, translator.Tf("cli.rule.usage.action", "list"))
		fs.PrintDefaults()
	}
	asJSON := fs.Bool("json", false, translator.T("cli.rule.flag.json"))
	connection := registerRuleConnectionFlags(fs, output, translator)
	if err := fs.Parse(args); err != nil {
		return ruleOptions{action: "list"}, err
	}
	if extra := fs.Args(); len(extra) != 0 {
		return ruleOptions{action: "list"}, fmt.Errorf("%s", translator.Tf("cli.error.unexpected_arguments", extra))
	}
	options := ruleOptions{action: "list", asJSON: *asJSON}
	connection.apply(&options, fs)
	return options, nil
}

func parseRuleAddOptions(args []string, output io.Writer, translator *i18n.Translator) (ruleOptions, error) {
	translator = translatorOrEnglish(translator)
	fs := flag.NewFlagSet("rule add", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintln(output, translator.Tf("cli.rule.usage.action", "add"))
		fs.PrintDefaults()
	}
	flags := registerRuleValueFlags(fs, translator, true)
	dryRun := fs.Bool("dry-run", false, translator.T("cli.rule.flag.dry_run"))
	yes := fs.Bool("yes", false, translator.T("cli.rule.flag.yes"))
	asJSON := fs.Bool("json", false, translator.T("cli.rule.flag.json"))
	connection := registerRuleConnectionFlags(fs, output, translator)
	if err := fs.Parse(args); err != nil {
		return ruleOptions{action: "add"}, err
	}
	if extra := fs.Args(); len(extra) != 0 {
		return ruleOptions{action: "add"}, fmt.Errorf("%s", translator.Tf("cli.error.unexpected_arguments", extra))
	}
	options := ruleOptions{action: "add", dryRun: *dryRun, yes: *yes, asJSON: *asJSON}
	connection.apply(&options, fs)

	id := strings.TrimSpace(*flags.id)
	name := strings.TrimSpace(*flags.name)
	if id == "" && name == "" {
		return options, fmt.Errorf("%s", translator.T("cli.rule.error.id_or_name_required"))
	}
	if id == "" {
		id = slugRuleID(name)
	}
	if name == "" {
		name = id
	}
	if flags.listenPort != nil && *flags.listenPort == 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.flag_required", "listen-port"))
	}
	if strings.TrimSpace(*flags.targetAddr) == "" {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.flag_required", "target-address"))
	}
	if *flags.targetPort == 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.flag_required", "target-port"))
	}
	if *flags.listenPort < 1 || *flags.listenPort > 65535 {
		return options, fmt.Errorf("%s", translator.Tf("cli.init.error.port_range", "-listen-port"))
	}
	if *flags.targetPort < 1 || *flags.targetPort > 65535 {
		return options, fmt.Errorf("%s", translator.Tf("cli.init.error.port_range", "-target-port"))
	}
	if *flags.maxConn < 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.negative", "max-conn"))
	}
	if *flags.idleTimeout < 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.negative", "idle-timeout"))
	}
	if len(*flags.sourceIPs) > 0 && strings.TrimSpace(*flags.sourceIPMode) == "" {
		return options, fmt.Errorf("%s", translator.T("cli.rule.error.source_ip_mode_required"))
	}

	if _, err := ruleedit.NormalizeProtocol(*flags.protocol); err != nil {
		return options, fmt.Errorf("%s", translator.T("cli.init.error.protocol"))
	}

	// An explicitly empty -listen-address means the loopback default, exactly
	// like leaving it out, so it must not trip the non-loopback gate.
	listenAddr := strings.TrimSpace(*flags.listenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1"
	}

	spec := ruleedit.RuleSpec{
		RuleID:       id,
		Name:         name,
		Protocol:     *flags.protocol,
		ListenAddr:   listenAddr,
		ListenPort:   *flags.listenPort,
		TargetAddr:   strings.TrimSpace(*flags.targetAddr),
		TargetPort:   *flags.targetPort,
		MaxConn:      *flags.maxConn,
		IdleTimeout:  *flags.idleTimeout,
		SourceIPMode: strings.TrimSpace(*flags.sourceIPMode),
		SourceIPs:    append([]string(nil), *flags.sourceIPs...),
		Remark:       strings.TrimSpace(*flags.remark),
	}
	if flags.disabled != nil && *flags.disabled {
		enabled := false
		spec.Enabled = &enabled
	}
	if strings.TrimSpace(*flags.bandwidth) != "" || strings.TrimSpace(*flags.bandwidthUpload) != "" || strings.TrimSpace(*flags.bandwidthDownload) != "" {
		spec.Bandwidth = &ruleedit.BandwidthSpec{
			Rate:     *flags.bandwidth,
			Upload:   *flags.bandwidthUpload,
			Download: *flags.bandwidthDownload,
		}
	}
	if strings.TrimSpace(*flags.quotaDaily) != "" || strings.TrimSpace(*flags.quotaMonthly) != "" {
		spec.TrafficQuota = &ruleedit.QuotaSpec{
			Daily:    *flags.quotaDaily,
			Monthly:  *flags.quotaMonthly,
			Timezone: *flags.quotaTimezone,
		}
	}
	// Validate everything except the non-loopback gate now, so usage errors
	// exit with code 2 before the daemon is contacted. The gate itself is
	// enforced by the confirmation flow in executeRule.
	validateSpec := spec
	validateSpec.AllowNonLoopback = true
	if _, err := ruleedit.Build(validateSpec); err != nil {
		return options, ruleInvalidRuleError(err, translator)
	}
	spec.AllowNonLoopback = *yes
	options.spec = spec
	return options, nil
}

func parseRuleEditOptions(args []string, output io.Writer, translator *i18n.Translator) (ruleOptions, error) {
	translator = translatorOrEnglish(translator)
	fs := flag.NewFlagSet("rule edit", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintln(output, translator.Tf("cli.rule.usage.action_id", "edit"))
		fs.PrintDefaults()
	}
	flags := registerRuleValueFlags(fs, translator, false)
	dryRun := fs.Bool("dry-run", false, translator.T("cli.rule.flag.dry_run"))
	yes := fs.Bool("yes", false, translator.T("cli.rule.flag.yes"))
	asJSON := fs.Bool("json", false, translator.T("cli.rule.flag.json"))
	connection := registerRuleConnectionFlags(fs, output, translator)
	ruleID, err := parseRulePositionalID(fs, args, "edit", translator)
	if err != nil {
		return ruleOptions{action: "edit"}, err
	}
	options := ruleOptions{action: "edit", ruleID: ruleID, dryRun: *dryRun, yes: *yes, asJSON: *asJSON}
	connection.apply(&options, fs)

	patch := rulePatch{provided: map[string]bool{}}
	fs.Visit(func(item *flag.Flag) {
		patch.provided[item.Name] = true
	})
	patch.name = strings.TrimSpace(*flags.name)
	patch.protocol = *flags.protocol
	patch.listenAddr = strings.TrimSpace(*flags.listenAddr)
	patch.listenPort = *flags.listenPort
	patch.targetAddr = strings.TrimSpace(*flags.targetAddr)
	patch.targetPort = *flags.targetPort
	patch.maxConn = *flags.maxConn
	patch.idleTimeout = *flags.idleTimeout
	patch.bandwidth = *flags.bandwidth
	patch.bandwidthUpload = *flags.bandwidthUpload
	patch.bandwidthDownload = *flags.bandwidthDownload
	patch.quotaDaily = *flags.quotaDaily
	patch.quotaMonthly = *flags.quotaMonthly
	patch.quotaTimezone = *flags.quotaTimezone
	patch.sourceIPMode = *flags.sourceIPMode
	patch.sourceIPs = append([]string(nil), *flags.sourceIPs...)
	patch.remark = *flags.remark

	if patch.provided["protocol"] {
		if _, err := ruleedit.NormalizeProtocol(patch.protocol); err != nil {
			return options, fmt.Errorf("%s", translator.T("cli.init.error.protocol"))
		}
	}
	if patch.provided["listen-port"] && (patch.listenPort < 1 || patch.listenPort > 65535) {
		return options, fmt.Errorf("%s", translator.Tf("cli.init.error.port_range", "-listen-port"))
	}
	if patch.provided["target-port"] && (patch.targetPort < 1 || patch.targetPort > 65535) {
		return options, fmt.Errorf("%s", translator.Tf("cli.init.error.port_range", "-target-port"))
	}
	if patch.provided["max-conn"] && patch.maxConn < 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.negative", "max-conn"))
	}
	if patch.provided["idle-timeout"] && patch.idleTimeout < 0 {
		return options, fmt.Errorf("%s", translator.Tf("cli.rule.error.negative", "idle-timeout"))
	}
	if patch.provided["bandwidth"] || patch.provided["bandwidth-upload"] || patch.provided["bandwidth-download"] {
		if _, err := ruleedit.ParseBandwidth(ruleedit.BandwidthSpec{
			Rate:     patch.bandwidth,
			Upload:   patch.bandwidthUpload,
			Download: patch.bandwidthDownload,
		}); err != nil {
			return options, ruleInvalidRuleError(err, translator)
		}
	}
	if patch.provided["quota-daily"] || patch.provided["quota-monthly"] {
		if _, err := ruleedit.ParseQuota(ruleedit.QuotaSpec{
			Daily:    patch.quotaDaily,
			Monthly:  patch.quotaMonthly,
			Timezone: patch.quotaTimezone,
		}); err != nil {
			return options, ruleInvalidRuleError(err, translator)
		}
	}
	options.patch = patch
	return options, nil
}

func parseRuleTargetOptions(action string, args []string, output io.Writer, translator *i18n.Translator) (ruleOptions, error) {
	translator = translatorOrEnglish(translator)
	fs := flag.NewFlagSet("rule "+action, flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintln(output, translator.Tf("cli.rule.usage.action_id", action))
		fs.PrintDefaults()
	}
	dryRun := fs.Bool("dry-run", false, translator.T("cli.rule.flag.dry_run"))
	asJSON := fs.Bool("json", false, translator.T("cli.rule.flag.json"))
	connection := registerRuleConnectionFlags(fs, output, translator)
	ruleID, err := parseRulePositionalID(fs, args, action, translator)
	if err != nil {
		return ruleOptions{action: action}, err
	}
	options := ruleOptions{action: action, ruleID: ruleID, dryRun: *dryRun, asJSON: *asJSON}
	connection.apply(&options, fs)
	return options, nil
}

// parseRulePositionalID accepts the rule ID as the only positional argument,
// either before every flag or after all flags. Anything else is a usage error.
func parseRulePositionalID(fs *flag.FlagSet, args []string, action string, translator *i18n.Translator) (string, error) {
	translator = translatorOrEnglish(translator)
	rest := args
	ruleID := ""
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		ruleID = rest[0]
		rest = rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return "", err
	}
	extra := fs.Args()
	switch {
	case ruleID == "" && len(extra) == 0:
		return "", fmt.Errorf("%s", translator.Tf("cli.rule.error.rule_id_required", action))
	case ruleID == "" && len(extra) > 1:
		return "", fmt.Errorf("%s", translator.T("cli.rule.error.rule_id_multiple"))
	case ruleID == "":
		ruleID = extra[0]
	case len(extra) > 0:
		return "", fmt.Errorf("%s", translator.T("cli.rule.error.rule_id_multiple"))
	}
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return "", fmt.Errorf("%s", translator.Tf("cli.rule.error.rule_id_required", action))
	}
	return ruleID, nil
}

// ruleChangeOutput is the -json payload of one change action.
type ruleChangeOutput struct {
	Action      string                      `json:"action"` // created|updated|deleted|enabled|disabled|unchanged
	Applied     bool                        `json:"applied"`
	DryRun      bool                        `json:"dry_run"`
	Revision    string                      `json:"revision,omitempty"`
	Rule        *engine.Rule                `json:"rule,omitempty"`
	Diff        []controlapi.ConfigRuleDiff `json:"diff,omitempty"`
	Precheck    *precheck.Result            `json:"precheck,omitempty"`
	ApplyResult *engine.ApplyResult         `json:"apply_result,omitempty"`
}

func executeRule(ctx context.Context, client *controlapi.Client, options ruleOptions, input io.Reader, stdout, stderr io.Writer, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	if options.action == "list" {
		return executeRuleList(ctx, client, options, stdout, translator)
	}
	return executeRuleChange(ctx, client, options, input, stdout, stderr, translator)
}

func executeRuleList(ctx context.Context, client *controlapi.Client, options ruleOptions, stdout io.Writer, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	snapshot, err := client.ConfigRules(ctx)
	if err != nil {
		return ruleRequestError(options, err, translator)
	}
	if options.asJSON {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(snapshot)
	}
	headers := []string{
		translator.T("cli.rule.col.id"),
		translator.T("cli.rule.col.state"),
		translator.T("cli.rule.col.protocol"),
		translator.T("cli.rule.col.listen"),
		translator.T("cli.rule.col.target"),
		translator.T("cli.rule.col.name"),
		translator.T("cli.rule.col.policy"),
	}
	rows := make([][]string, 0, len(snapshot.Rules))
	for _, rule := range snapshot.Rules {
		state := translator.T("cli.rule.state.enabled")
		if !rule.Enabled {
			state = translator.T("cli.rule.state.disabled")
		}
		rows = append(rows, []string{
			rule.RuleID,
			state,
			string(rule.Protocol),
			ruleEndpoint(rule.ListenAddr, rule.ListenPort),
			ruleEndpoint(rule.TargetAddr, rule.TargetPort),
			rule.Name,
			policySummary(rule),
		})
	}
	writeRuleTable(stdout, headers, rows)
	return nil
}

// ruleEndpoint renders an address and a port as host:port. IPv6 addresses are
// bracketed, so fd00::1 on port 443 does not read as fd00::1:443.
func ruleEndpoint(addr string, port int) string {
	return net.JoinHostPort(strings.Trim(strings.TrimSpace(addr), "[]"), strconv.Itoa(port))
}

// writeRuleTable renders header and rows as columns separated by two spaces.
// Padding follows display width rather than rune count, so CJK headers (each
// character two cells wide) line up with ASCII data. The last column is not
// padded.
func writeRuleTable(w io.Writer, headers []string, rows [][]string) {
	widths := make([]int, len(headers))
	measure := func(cells []string) {
		for index, cell := range cells {
			if index >= len(widths) {
				break
			}
			if width := ansi.StringWidth(cell); width > widths[index] {
				widths[index] = width
			}
		}
	}
	measure(headers)
	for _, row := range rows {
		measure(row)
	}
	writeRow := func(cells []string) {
		var line strings.Builder
		for index, cell := range cells {
			line.WriteString(cell)
			if index == len(cells)-1 || index == len(widths)-1 {
				break
			}
			line.WriteString(strings.Repeat(" ", widths[index]-ansi.StringWidth(cell)+2))
		}
		fmt.Fprintln(w, strings.TrimRight(line.String(), " "))
	}
	writeRow(headers)
	for _, row := range rows {
		writeRow(row)
	}
}

// policySummary renders the fixed policy markers shown in the rule table.
func policySummary(rule engine.Rule) string {
	parts := make([]string, 0, 4)
	if rule.Bandwidth != nil {
		if rule.Bandwidth.Rate > 0 {
			parts = append(parts, "bandwidth "+rule.Bandwidth.Rate.String())
		}
		if rule.Bandwidth.Upload > 0 {
			parts = append(parts, "upload "+rule.Bandwidth.Upload.String())
		}
		if rule.Bandwidth.Download > 0 {
			parts = append(parts, "download "+rule.Bandwidth.Download.String())
		}
	}
	if rule.TrafficQuota != nil {
		if rule.TrafficQuota.Daily > 0 {
			parts = append(parts, "daily "+rule.TrafficQuota.Daily.String())
		}
		if rule.TrafficQuota.Monthly > 0 {
			parts = append(parts, "monthly "+rule.TrafficQuota.Monthly.String())
		}
	}
	switch engine.SourceIPMode(strings.ToLower(strings.TrimSpace(string(rule.SourceIPMode)))) {
	case engine.SourceIPModeAllowlist, engine.SourceIPModeDenylist:
		if len(rule.SourceIPs) > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", strings.ToLower(string(rule.SourceIPMode)), len(rule.SourceIPs)))
		}
	}
	if rule.MaxConn > 0 {
		parts = append(parts, fmt.Sprintf("max_conn %d", rule.MaxConn))
	}
	return strings.Join(parts, ", ")
}

func executeRuleChange(ctx context.Context, client *controlapi.Client, options ruleOptions, input io.Reader, stdout, stderr io.Writer, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	// A confirmation prompt must not corrupt JSON output on stdout.
	prompt := stdout
	if options.asJSON {
		prompt = stderr
	}
	target := engine.Rule{}
	if options.action == "add" {
		// The confirmation only depends on local input, so it runs before the
		// daemon is contacted, mirroring the local-first validation of add.
		if err := ruleConfirmNonLoopback(options, options.spec.ListenAddr, true, input, prompt, translator); err != nil {
			return err
		}
		spec := options.spec
		if !ruleedit.IsLoopbackListenAddr(spec.ListenAddr) {
			spec.AllowNonLoopback = true
		}
		built, err := ruleedit.Build(spec)
		if err != nil {
			return ruleInvalidRuleError(err, translator)
		}
		target = built
	}

	snapshot, err := client.ConfigRules(ctx)
	if err != nil {
		return ruleRequestError(options, err, translator)
	}
	if snapshot == nil {
		return ruleRequestError(options, errors.New("empty response"), translator)
	}
	if !snapshot.Writable {
		return fmt.Errorf("%s", translator.T("cli.rule.error.read_only"))
	}

	var mutationID string
	switch options.action {
	case "add":
		for _, existing := range snapshot.Rules {
			if existing.RuleID == target.RuleID {
				return fmt.Errorf("%s", translator.Tf("cli.rule.error.exists", target.RuleID, target.RuleID))
			}
		}
		mutationID = target.RuleID
	case "edit":
		current, ok := findConfiguredRule(snapshot.Rules, options.ruleID)
		if !ok {
			return fmt.Errorf("%s", translator.Tf("cli.rule.error.not_found", options.ruleID))
		}
		patched, err := applyRulePatch(options.patch, current, translator)
		if err != nil {
			return err
		}
		if err := ruleConfirmNonLoopback(options, patched.ListenAddr, options.patch.provided["listen-address"], input, prompt, translator); err != nil {
			return err
		}
		target = patched
		mutationID = options.ruleID
	default: // rm, enable, disable
		current, ok := findConfiguredRule(snapshot.Rules, options.ruleID)
		if !ok {
			return fmt.Errorf("%s", translator.Tf("cli.rule.error.not_found", options.ruleID))
		}
		target = current
		mutationID = options.ruleID
	}

	// The rule summary is only printed once the change goes through, so a
	// failed precheck leaves nothing on stdout.
	mutate := ruleMutationClosure(options, target, translator)
	preview, err := ruleedit.Mutate(ctx, client, ruleedit.Mutation{RuleID: mutationID, DryRun: true, Mutate: mutate})
	if err != nil {
		return ruleMutationError(options, err, translator)
	}
	if preview.Precheck != nil && preview.Precheck.ErrorCount > 0 {
		printPrecheckItemsWithTranslator(stderr, preview.Precheck.Items, translator)
		return fmt.Errorf("%s", translator.Tf("cli.rule.error.precheck_failed", preview.Precheck.ErrorCount))
	}
	if preview.Precheck != nil {
		if warnings := ruleWarningItems(preview.Precheck.Items); len(warnings) > 0 {
			printPrecheckItemsWithTranslator(stderr, warnings, translator)
		}
	}
	if preview.Unchanged {
		printRuleSummary(stdout, options, target, translator)
		return writeRuleUnchanged(stdout, options, preview.Rule, translator)
	}
	if options.dryRun {
		if !options.asJSON {
			printRuleSummary(stdout, options, target, translator)
			fmt.Fprintln(stdout, translator.T("cli.rule.output.dry_run"))
			return nil
		}
		return writeRuleChangeJSON(stdout, ruleChangeOutput{
			Action:   ruleChangeAction(options.action),
			DryRun:   true,
			Revision: preview.Revision,
			Rule:     preview.Rule,
			Diff:     preview.Diff,
			Precheck: preview.Precheck,
		})
	}

	applied, err := ruleedit.Mutate(ctx, client, ruleedit.Mutation{RuleID: mutationID, DryRun: false, Mutate: mutate})
	if err != nil {
		return ruleMutationError(options, err, translator)
	}
	output := ruleChangeOutput{
		Action:      ruleChangeAction(options.action),
		Applied:     applied.Applied,
		Revision:    applied.Revision,
		Rule:        applied.Rule,
		Diff:        preview.Diff,
		Precheck:    preview.Precheck,
		ApplyResult: applied.ApplyResult,
	}
	if options.action == "rm" && output.Rule == nil {
		removed := target
		output.Rule = &removed
	}
	if options.asJSON {
		return writeRuleChangeJSON(stdout, output)
	}
	printRuleSummary(stdout, options, target, translator)
	fmt.Fprintln(stdout, translator.T("cli.rule.output."+ruleChangeAction(options.action)))
	return nil
}

// printRuleSummary writes the one-line rule description that precedes an action.
func printRuleSummary(stdout io.Writer, options ruleOptions, rule engine.Rule, translator *i18n.Translator) {
	if options.asJSON {
		return
	}
	translator = translatorOrEnglish(translator)
	fmt.Fprintln(stdout, translator.Tf("cli.init.rule_summary", rule.RuleID, rule.Protocol, formatSummaryHost(rule.ListenAddr), rule.ListenPort, formatSummaryHost(rule.TargetAddr), rule.TargetPort))
}

// ruleMutationClosure builds the shared single-rule mutation. The returned
// closure is a pure function of the rules snapshot: both Mutate calls (precheck
// and apply) receive the same closure and it keeps no state between calls.
func ruleMutationClosure(options ruleOptions, target engine.Rule, translator *i18n.Translator) func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
	translator = translatorOrEnglish(translator)
	switch options.action {
	case "add":
		return func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			for index := range rules {
				if rules[index].RuleID == target.RuleID {
					return rules, nil, false, &ruleExistsError{
						message: translator.Tf("cli.rule.error.exists", target.RuleID, target.RuleID),
					}
				}
			}
			next, created := ruleedit.Upsert(rules, target)
			return next, &target, created, nil
		}
	case "edit":
		return func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			current, ok := findConfiguredRule(rules, options.ruleID)
			if !ok {
				return rules, nil, false, &ruleedit.NotFoundError{RuleID: options.ruleID}
			}
			patched, err := applyRulePatch(options.patch, current, translator)
			if err != nil {
				return rules, nil, false, err
			}
			next, _ := ruleedit.Upsert(rules, patched)
			return next, &patched, false, nil
		}
	case "rm":
		return func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			next, _, err := ruleedit.Delete(rules, options.ruleID)
			if err != nil {
				return rules, nil, false, err
			}
			return next, nil, false, nil
		}
	default: // enable, disable
		enabled := options.action == "enable"
		return func(rules []engine.Rule) ([]engine.Rule, *engine.Rule, bool, error) {
			next, updated, err := ruleedit.SetEnabled(rules, options.ruleID, enabled)
			if err != nil {
				return rules, nil, false, err
			}
			return next, &updated, false, nil
		}
	}
}

// applyRulePatch applies an edit patch to the current rule and localizes the
// validation errors of the patch and ruleedit.Finalize.
func applyRulePatch(patch rulePatch, current engine.Rule, translator *i18n.Translator) (engine.Rule, error) {
	translator = translatorOrEnglish(translator)
	patched, err := patch.apply(current)
	if err != nil {
		switch {
		case errors.Is(err, errRuleSourceIPModeRequired):
			return engine.Rule{}, fmt.Errorf("%s", translator.T("cli.rule.error.source_ip_mode_required"))
		case errors.Is(err, errRuleQuotaTimezoneWithoutQuota):
			return engine.Rule{}, fmt.Errorf("%s", translator.T("cli.rule.error.quota_timezone_without_quota"))
		}
		return engine.Rule{}, ruleInvalidRuleError(err, translator)
	}
	return patched, nil
}

// ruleInvalidRuleError localizes a rule validation failure. ruleedit.Finalize
// already prefixes the engine's message with "invalid rule", which the
// localized text repeats, so that prefix is dropped.
func ruleInvalidRuleError(err error, translator *i18n.Translator) error {
	return fmt.Errorf("%s", translator.Tf("cli.init.error.invalid_rule", strings.TrimPrefix(err.Error(), "invalid rule: ")))
}

// apply rewrites only the fields explicitly provided on the command line.
// Provided empty values clear their policy field; everything else, including
// Enabled, SpeedLimit, CreatedTime, Revision, and Domains, is preserved.
func (p rulePatch) apply(rule engine.Rule) (engine.Rule, error) {
	if p.provided["name"] {
		rule.Name = p.name
	}
	if p.provided["protocol"] {
		rule.Protocol = engine.Protocol(p.protocol)
	}
	if p.provided["listen-address"] {
		rule.ListenAddr = p.listenAddr
	}
	if p.provided["listen-port"] {
		rule.ListenPort = p.listenPort
	}
	if p.provided["target-address"] {
		rule.TargetAddr = p.targetAddr
	}
	if p.provided["target-port"] {
		rule.TargetPort = p.targetPort
	}
	if p.provided["max-conn"] {
		rule.MaxConn = p.maxConn
	}
	if p.provided["idle-timeout"] {
		rule.IdleTimeout = p.idleTimeout
	}
	if p.provided["remark"] {
		rule.Remark = p.remark
	}
	if p.provided["bandwidth"] || p.provided["bandwidth-upload"] || p.provided["bandwidth-download"] {
		limit := engine.BandwidthLimit{}
		if rule.Bandwidth != nil {
			limit = *rule.Bandwidth
		}
		if p.provided["bandwidth"] {
			rate, err := ruleedit.ParseRate(p.bandwidth, "bandwidth_limit.rate")
			if err != nil {
				return rule, err
			}
			limit.Rate = rate
		}
		if p.provided["bandwidth-upload"] {
			upload, err := ruleedit.ParseRate(p.bandwidthUpload, "bandwidth_limit.upload")
			if err != nil {
				return rule, err
			}
			limit.Upload = upload
		}
		if p.provided["bandwidth-download"] {
			download, err := ruleedit.ParseRate(p.bandwidthDownload, "bandwidth_limit.download")
			if err != nil {
				return rule, err
			}
			limit.Download = download
		}
		if limit.Rate == 0 && limit.Upload == 0 && limit.Download == 0 {
			rule.Bandwidth = nil
		} else {
			rule.Bandwidth = &limit
		}
	}
	if p.provided["quota-daily"] || p.provided["quota-monthly"] || p.provided["quota-timezone"] {
		quota := engine.TrafficQuota{}
		if rule.TrafficQuota != nil {
			quota = *rule.TrafficQuota
		}
		if p.provided["quota-daily"] {
			daily, err := ruleedit.ParseSize(p.quotaDaily, "traffic_quota.daily")
			if err != nil {
				return rule, err
			}
			quota.Daily = daily
		}
		if p.provided["quota-monthly"] {
			monthly, err := ruleedit.ParseSize(p.quotaMonthly, "traffic_quota.monthly")
			if err != nil {
				return rule, err
			}
			quota.Monthly = monthly
		}
		if p.provided["quota-timezone"] {
			if rule.TrafficQuota == nil && !p.provided["quota-daily"] && !p.provided["quota-monthly"] {
				// A timezone belongs to a quota; without one it would be
				// dropped silently and the edit would claim success.
				return rule, errRuleQuotaTimezoneWithoutQuota
			}
			quota.Timezone = p.quotaTimezone
		}
		if quota.Daily == 0 && quota.Monthly == 0 {
			rule.TrafficQuota = nil
		} else {
			rule.TrafficQuota = &quota
		}
	}
	if p.provided["source-ip"] {
		if len(p.sourceIPs) == 0 {
			// Clearing the entries also turns the source IP policy off.
			rule.SourceIPs = nil
			rule.SourceIPMode = ""
		} else {
			mode := strings.ToLower(strings.TrimSpace(string(rule.SourceIPMode)))
			if p.provided["source-ip-mode"] {
				mode = strings.ToLower(strings.TrimSpace(p.sourceIPMode))
			} else if mode != string(engine.SourceIPModeAllowlist) && mode != string(engine.SourceIPModeDenylist) {
				return rule, errRuleSourceIPModeRequired
			}
			rule.SourceIPs = append([]string(nil), p.sourceIPs...)
			rule.SourceIPMode = engine.SourceIPMode(mode)
		}
	} else if p.provided["source-ip-mode"] {
		rule.SourceIPMode = engine.SourceIPMode(strings.ToLower(strings.TrimSpace(p.sourceIPMode)))
	}
	if err := ruleedit.Finalize(&rule); err != nil {
		return rule, err
	}
	return rule, nil
}

// ruleConfirmNonLoopback enforces the init confirmation rule for a non-loopback
// listen address: interactive sessions prompt, non-interactive ones require
// -yes. required is false for edit when no new listen address was given.
func ruleConfirmNonLoopback(options ruleOptions, listenAddr string, required bool, input io.Reader, stdout io.Writer, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	if !required || options.yes || ruleedit.IsLoopbackListenAddr(listenAddr) {
		return nil
	}
	if !options.interactive {
		return fmt.Errorf("%s", translator.Tf("cli.init.error.remote_traffic", listenAddr))
	}
	confirmed, err := promptConfirmRequired(bufio.NewReader(input), stdout, translator.Tf("cli.init.confirm.remote_traffic", listenAddr), translator)
	if err != nil {
		return err
	}
	if !confirmed {
		return errRuleAborted
	}
	return nil
}

func findConfiguredRule(rules []engine.Rule, ruleID string) (engine.Rule, bool) {
	for _, rule := range rules {
		if rule.RuleID == ruleID {
			return rule, true
		}
	}
	return engine.Rule{}, false
}

func ruleChangeAction(action string) string {
	switch action {
	case "add":
		return "created"
	case "edit":
		return "updated"
	case "rm":
		return "deleted"
	case "enable":
		return "enabled"
	case "disable":
		return "disabled"
	default:
		return action
	}
}

func ruleWarningItems(items []precheck.Item) []precheck.Item {
	warnings := make([]precheck.Item, 0, len(items))
	for _, item := range items {
		if item.Severity == precheck.SeverityWarning {
			warnings = append(warnings, item)
		}
	}
	return warnings
}

func writeRuleChangeJSON(stdout io.Writer, output ruleChangeOutput) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(output)
}

func writeRuleUnchanged(stdout io.Writer, options ruleOptions, rule *engine.Rule, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	if options.asJSON {
		return writeRuleChangeJSON(stdout, ruleChangeOutput{Action: "unchanged", DryRun: options.dryRun, Rule: rule})
	}
	fmt.Fprintln(stdout, translator.Tf("cli.rule.output.unchanged", options.ruleID))
	return nil
}

// ruleMutationError maps errors escaping the precheck or apply request to
// localized messages. The write-specific wording (concurrent modification,
// rejected draft, unconfirmed outcome) applies here only; a plain read never
// gets it. HTTP statuses are unwrapped with errors.As because
// controlapi.APIStatus only asserts the outermost error type.
func ruleMutationError(options ruleOptions, err error, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	var existsErr *ruleExistsError
	if errors.As(err, &existsErr) {
		return errors.New(existsErr.message)
	}
	var notFound *ruleedit.NotFoundError
	if errors.As(err, &notFound) {
		return fmt.Errorf("%s", translator.Tf("cli.rule.error.not_found", notFound.RuleID))
	}
	var apiErr *controlapi.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusPreconditionFailed:
			return fmt.Errorf("%s", translator.T("cli.rule.error.concurrent"))
		case http.StatusForbidden:
			return fmt.Errorf("%s", translator.T("cli.rule.error.read_only"))
		case http.StatusUnprocessableEntity:
			return fmt.Errorf("%s", translator.T("cli.rule.error.rejected"))
		case http.StatusServiceUnavailable:
			return ruleServiceUnavailableError(apiErr.Body, translator)
		}
	}
	return ruleRequestError(options, err, translator)
}

// ruleServiceUnavailableError tells the daemon's opposite 503 outcomes apart.
// The daemon answers 503 when a change is already running but could not be
// confirmed on disk, and also when an apply or commit failed and the rollback
// failed, so the body decides and everything else stays neutral.
func ruleServiceUnavailableError(body []byte, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	var payload struct {
		Committed bool `json:"committed"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Committed {
		return fmt.Errorf("%s", translator.T("cli.rule.error.applied_unconfirmed"))
	}
	return fmt.Errorf("%s", translator.T("cli.rule.error.apply_unconfirmed"))
}

// ruleRequestError maps a failed read to a localized message: an invalid or
// missing token gets its own hint, anything else names the daemon and the
// failure.
func ruleRequestError(options ruleOptions, err error, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	var apiErr *controlapi.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("%s", translator.T("cli.rule.error.unauthorized"))
		}
		return fmt.Errorf("%s", translator.Tf("cli.rule.error.request", options.addr, ruleRequestDetail(err)))
	}
	return ruleTransportError(options, err, translator)
}

// ruleRequestDetail flattens a failed request's error into one short line, so
// an HTML error page from a foreign HTTP server cannot flood the terminal.
func ruleRequestDetail(err error) string {
	detail := strings.Join(strings.Fields(err.Error()), " ")
	if runes := []rune(detail); len(runes) > 200 {
		detail = string(runes[:200]) + "…"
	}
	return detail
}

// ruleTransportError explains a request that never got an HTTP response. A
// daemon that is really down gets the start hint. A port that answers but is
// not a vmflow daemon this client can talk to (wrong address, TLS mismatch)
// gets the request failure itself instead of a misleading "not running".
func ruleTransportError(options ruleOptions, err error, translator *i18n.Translator) error {
	translator = translatorOrEnglish(translator)
	probe := probeDaemon(options.addr, options.token, options.tls, options.headers.HTTPHeader(), ruleProbeTimeout)
	if probe.Status != "not running" {
		return fmt.Errorf("%s", translator.Tf("cli.rule.error.request", options.addr, ruleRequestDetail(err)))
	}
	if localServiceControlEligible(options.addr, options.addressExplicit, os.Getenv) {
		configPath := strings.TrimSpace(options.configPath)
		if configPath == "" {
			configPath, _ = defaultRuntimeConfigPath()
		}
		controller := newTUIServiceController(translator, configPath)
		if summary, inspectErr := controller.Inspect(context.Background()); inspectErr == nil && summary.Installed && !summary.Running {
			return fmt.Errorf("%s\n  %s", translator.T("cli.rule.error.service_start_first"), nativeServiceStartCommand())
		}
	}
	return fmt.Errorf("%s", translator.Tf("cli.rule.error.daemon_stopped", options.addr))
}
