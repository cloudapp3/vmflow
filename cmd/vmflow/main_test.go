package main

import (
	"bytes"
	"context"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudapp3/vmflow/config"
	"github.com/cloudapp3/vmflow/controlapi"
	"github.com/cloudapp3/vmflow/engine"
	"github.com/cloudapp3/vmflow/internal/i18n"
	"github.com/cloudapp3/vmflow/internal/statsstore"
	"github.com/cloudapp3/vmflow/internal/updater"
)

func TestRouteCLI(t *testing.T) {
	tests := []struct {
		name        string
		input       []string
		wantCommand string
		wantArgs    []string
	}{
		{name: "empty shows guide", wantCommand: "guide"},
		{name: "runtime flags start foreground", input: []string{"-config", "/tmp/config.yaml"}, wantCommand: "foreground", wantArgs: []string{"-config", "/tmp/config.yaml"}},
		{name: "top-level help", input: []string{"--help"}, wantCommand: "help"},
		{name: "init", input: []string{"init", "-listen-port", "2201"}, wantCommand: "init", wantArgs: []string{"-listen-port", "2201"}},
		{name: "run", input: []string{"run", "-config", "/tmp/config.yaml"}, wantCommand: "run", wantArgs: []string{"-config", "/tmp/config.yaml"}},
		{name: "status", input: []string{"status", "-json"}, wantCommand: "status", wantArgs: []string{"-json"}},
		{name: "ctl", input: []string{"ctl", "rules"}, wantCommand: "ctl", wantArgs: []string{"rules"}},
		{name: "ctl alias", input: []string{"c", "rules"}, wantCommand: "c", wantArgs: []string{"rules"}},
		{name: "tui", input: []string{"tui", "-addr", "http://localhost"}, wantCommand: "tui", wantArgs: []string{"-addr", "http://localhost"}},
		{name: "mcp", input: []string{"mcp", "-addr", "http://127.0.0.1:19090"}, wantCommand: "mcp", wantArgs: []string{"-addr", "http://127.0.0.1:19090"}},
		{name: "rule", input: []string{"rule", "list"}, wantCommand: "rule", wantArgs: []string{"list"}},
		{name: "rule alias", input: []string{"r", "list"}, wantCommand: "r", wantArgs: []string{"list"}},
		{name: "version", input: []string{"version", "-json"}, wantCommand: "version", wantArgs: []string{"-json"}},
		{name: "update", input: []string{"update", "--check"}, wantCommand: "update", wantArgs: []string{"--check"}},
		{name: "service", input: []string{"service", "status"}, wantCommand: "service", wantArgs: []string{"status"}},
		{name: "uninstall", input: []string{"uninstall", "--dry-run"}, wantCommand: "uninstall", wantArgs: []string{"--dry-run"}},
		{name: "removed daemon command", input: []string{"daemon", "-config", "config.yaml"}, wantCommand: "unknown", wantArgs: []string{"daemon", "-config", "config.yaml"}},
		{name: "removed daemon alias", input: []string{"d"}, wantCommand: "unknown", wantArgs: []string{"d"}},
		{name: "unknown command", input: []string{"unknown"}, wantCommand: "unknown", wantArgs: []string{"unknown"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			command, args := routeCLI(tc.input)
			if command != tc.wantCommand || !slices.Equal(args, tc.wantArgs) {
				t.Fatalf("routeCLI(%v) = (%q, %v), want (%q, %v)", tc.input, command, args, tc.wantCommand, tc.wantArgs)
			}
		})
	}
}

func TestWriteUpdateCheckIsLocalized(t *testing.T) {
	result := &updater.CheckResult{CurrentVersion: "v1.0.0", LatestVersion: "v1.1.0", UpdateAvailable: true}
	var english, chinese bytes.Buffer
	writeUpdateCheckWithTranslator(&english, result, false, i18n.New(i18n.English))
	writeUpdateCheckWithTranslator(&chinese, result, false, i18n.New(i18n.SimplifiedChinese))
	if !strings.Contains(english.String(), "update available") || !strings.Contains(chinese.String(), "有可用更新") {
		t.Fatalf("update output was not localized\nEnglish: %s\nChinese: %s", english.String(), chinese.String())
	}
	if !strings.Contains(chinese.String(), "v1.1.0") || strings.Contains(chinese.String(), "cli.update") {
		t.Fatalf("Chinese update output changed the version or leaked a key: %s", chinese.String())
	}
}

func TestParseForegroundOptionsUsesExplicitConfigWithoutResolver(t *testing.T) {
	resolverCalled := false
	opts, err := parseForegroundOptions([]string{"-config", " /custom/config.yaml ", "-control-port", "9999"}, func() (string, error) {
		resolverCalled = true
		return "", os.ErrNotExist
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if resolverCalled {
		t.Fatal("default config resolver was called for an explicit -config")
	}
	if opts.configPath != "/custom/config.yaml" || opts.controlPort != 9999 {
		t.Fatalf("unexpected options: %+v", opts)
	}
}

func TestParseForegroundOptionsRejectsInvalidControlPort(t *testing.T) {
	for _, value := range []string{"-1", "65536"} {
		_, err := parseForegroundOptions([]string{"-config", "/custom/config.yaml", "-control-port", value}, func() (string, error) {
			return "", os.ErrNotExist
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "control-port") {
			t.Fatalf("control-port=%s error = %v, want validation error", value, err)
		}
	}
}

func TestParseForegroundOptionsLocalizesValidationErrors(t *testing.T) {
	_, err := parseForegroundOptionsWithTranslator([]string{"-config", "/custom/config.yaml", "-control-port", "65536"}, func() (string, error) {
		return "", os.ErrNotExist
	}, io.Discard, i18n.New(i18n.SimplifiedChinese))
	if err == nil || !strings.Contains(err.Error(), "必须为 0") {
		t.Fatalf("Chinese control-port validation error = %v", err)
	}

	_, err = parseForegroundOptionsWithTranslator([]string{"unexpected"}, func() (string, error) {
		return "/opt/vmflow/config.yaml", nil
	}, io.Discard, i18n.New(i18n.SimplifiedChinese))
	if err == nil || !strings.Contains(err.Error(), "未预期的参数") {
		t.Fatalf("Chinese positional validation error = %v", err)
	}
}

func TestParseForegroundOptionsUsesDefaultAndRejectsPositionals(t *testing.T) {
	opts, err := parseForegroundOptions(nil, func() (string, error) {
		return "/opt/vmflow/config.yaml", nil
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.configPath != "/opt/vmflow/config.yaml" {
		t.Fatalf("default config = %q", opts.configPath)
	}
	if _, err := parseForegroundOptions([]string{"unexpected"}, func() (string, error) {
		return "/opt/vmflow/config.yaml", nil
	}, io.Discard); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Fatalf("positional argument error = %v", err)
	}
	if _, err := parseForegroundOptions([]string{"-h"}, func() (string, error) {
		return "/opt/vmflow/config.yaml", nil
	}, io.Discard); err != flag.ErrHelp {
		t.Fatalf("help error = %v, want flag.ErrHelp", err)
	}
}

func TestForegroundRejectsLegacyRemoteControlListener(t *testing.T) {
	const helperEnv = "VMFLOW_TEST_FOREGROUND_FAILURE"
	if os.Getenv(helperEnv) == "1" {
		runForeground([]string{"-config", os.Getenv("VMFLOW_TEST_CONFIG")})
		return
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	configData := []byte("version: 1\ncontrol_listen_addr: 0.0.0.0:19090\nauth:\n  enabled: false\nrules: []\n")
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestForegroundRejectsLegacyRemoteControlListener$")
	cmd.Env = append(os.Environ(), helperEnv+"=1", "VMFLOW_TEST_CONFIG="+configPath)
	output, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("foreground exit error = %v, output = %s", err, output)
	}
	for _, want := range []string{"load config failed:", "no longer accepts non-loopback addresses"} {
		if !strings.Contains(string(output), want) {
			t.Fatalf("foreground output missing %q: %s", want, output)
		}
	}
}

func TestDefaultRuntimeConfigPathUsesUserConfigDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	got, err := defaultRuntimeConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "vmflow", "config.yaml")
	if got != want {
		t.Fatalf("config path = %q, want %q", got, want)
	}
}

func TestStatsFilePathUsesServiceStateDirectoryAndExplicitOverride(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	stateDir := filepath.Join(dir, "state")
	t.Setenv("STATE_DIRECTORY", stateDir)
	if got, want := statsFilePath(config.File{}, configPath), filepath.Join(stateDir, statsstore.DefaultFilename); got != want {
		t.Fatalf("service stats path = %q, want %q", got, want)
	}
	cfg := config.File{Stats: config.StatsConfig{Path: "custom/traffic.json"}}
	if got, want := statsFilePath(cfg, configPath), filepath.Join(dir, "custom", "traffic.json"); got != want {
		t.Fatalf("explicit stats path = %q, want %q", got, want)
	}
}

func TestConfiguredStatsDropsUnconfiguredRules(t *testing.T) {
	restored, ignored := configuredStats([]engine.TrafficSnapshot{
		{RuleID: "current", UploadBytes: 10},
		{RuleID: "removed", UploadBytes: 20},
		{RuleID: " ", UploadBytes: 30},
	}, []engine.Rule{{RuleID: "current"}})
	if ignored != 2 || len(restored) != 1 || restored[0].RuleID != "current" {
		t.Fatalf("configured stats = %+v, ignored = %d", restored, ignored)
	}
}

func TestRunForwardingRejectsStatsConfigPathCollision(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.File{
		ControlPort: 0,
		Stats:       config.StatsConfig{Persist: true, Path: configPath},
	}
	ready := make(chan error, 1)
	err := runForwardingWithReady(context.Background(), cfg, cfg, configPath, testLogger(), ready)
	if err == nil || !strings.Contains(err.Error(), "must differ from config path") {
		t.Fatalf("run error = %v, want stats/config collision", err)
	}
	if readyErr := <-ready; readyErr == nil || !strings.Contains(readyErr.Error(), "must differ from config path") {
		t.Fatalf("ready error = %v, want stats/config collision", readyErr)
	}
}

func TestRunForwardingRejectsQuotaPathCollisions(t *testing.T) {
	t.Run("stats", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, "config.yaml")
		cfg := config.File{
			ControlPort: 0,
			Stats:       config.StatsConfig{Persist: true, Path: filepath.Join(dir, statsstore.DefaultQuotaFilename)},
		}
		ready := make(chan error, 1)
		err := runForwardingWithReady(context.Background(), cfg, cfg, configPath, testLogger(), ready)
		if err == nil || !strings.Contains(err.Error(), "quota state path must differ from stats path") {
			t.Fatalf("run error = %v, want quota/stats collision", err)
		}
		if readyErr := <-ready; readyErr == nil || !strings.Contains(readyErr.Error(), "quota state path must differ from stats path") {
			t.Fatalf("ready error = %v, want quota/stats collision", readyErr)
		}
	})

	t.Run("config", func(t *testing.T) {
		dir := t.TempDir()
		configPath := filepath.Join(dir, statsstore.DefaultQuotaFilename)
		cfg := config.File{ControlPort: 0}
		ready := make(chan error, 1)
		err := runForwardingWithReady(context.Background(), cfg, cfg, configPath, testLogger(), ready)
		if err == nil || !strings.Contains(err.Error(), "quota state path must differ from config path") {
			t.Fatalf("run error = %v, want quota/config collision", err)
		}
		if readyErr := <-ready; readyErr == nil || !strings.Contains(readyErr.Error(), "quota state path must differ from config path") {
			t.Fatalf("ready error = %v, want quota/config collision", readyErr)
		}
	})
}

func TestRunForwardingInitializesDurableQuotaState(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	cfg := config.File{
		ControlPort: 0,
		Rules: []engine.Rule{{
			RuleID: "limited", Name: "limited", Protocol: engine.ProtocolTCP,
			ListenAddr: "127.0.0.1", ListenPort: 2201, TargetAddr: "127.0.0.1", TargetPort: 22,
			Enabled: false,
			TrafficQuota: &engine.TrafficQuota{
				Daily: 100, Timezone: "UTC", Action: "block",
			},
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		done <- runForwardingWithReady(ctx, cfg, cfg, configPath, testLogger(), ready)
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("readiness failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readiness")
	}
	quotaPath := filepath.Join(dir, statsstore.DefaultQuotaFilename)
	if _, err := statsstore.NewQuotaStore(quotaPath).LoadQuotaState(); err != nil {
		t.Fatalf("load initialized quota state: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}

func TestRunForwardingFailsBeforeReadyWhenStatsCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "stats-target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	cfg := config.File{
		ControlPort: 0,
		Stats:       config.StatsConfig{Persist: true, Path: target},
	}
	ready := make(chan error, 1)
	err := runForwardingWithReady(context.Background(), cfg, cfg, configPath, testLogger(), ready)
	if err == nil || !strings.Contains(err.Error(), "initialize stats persistence") {
		t.Fatalf("run error = %v, want stats initialization failure", err)
	}
	if readyErr := <-ready; readyErr == nil || !strings.Contains(readyErr.Error(), "initialize stats persistence") {
		t.Fatalf("ready error = %v, want stats initialization failure", readyErr)
	}
}

func TestStatsFlusherStopsBeforeFinalSave(t *testing.T) {
	collector := engine.NewCollector()
	manager := engine.NewManager(collector)
	collector.AddUpload("r1", 10)
	store := statsstore.New(filepath.Join(t.TempDir(), "stats.json"))
	flusher := startStatsFlusher(context.Background(), store, manager, 2*time.Millisecond, testLogger())

	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshots, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshots) == 1 && snapshots[0].UploadBytes == 10 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("periodic stats flush did not complete")
		}
		time.Sleep(time.Millisecond)
	}

	flusher.Stop()
	collector.AddUpload("r1", 5)
	time.Sleep(10 * time.Millisecond)
	snapshots, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 || snapshots[0].UploadBytes != 10 {
		t.Fatalf("flusher wrote after Stop: %+v", snapshots)
	}
}

func TestRunForwardingReportsReadyAfterBindingControlListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan error, 1)
	done := make(chan error, 1)
	cfg := config.File{ControlPort: 0}
	configPath := filepath.Join(t.TempDir(), "config.yaml")

	go func() {
		done <- runForwardingWithReady(ctx, cfg, cfg, configPath, testLogger(), ready)
	}()

	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("readiness failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readiness")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}

func TestRunForwardingReportsListenFailureBeforeReady(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	ready := make(chan error, 1)
	done := make(chan error, 1)
	cfg := config.File{ControlPort: occupied.Addr().(*net.TCPAddr).Port}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	go func() {
		done <- runForwardingWithReady(context.Background(), cfg, cfg, configPath, testLogger(), ready)
	}()

	select {
	case err := <-ready:
		if err == nil || !strings.Contains(err.Error(), "listen on control address") {
			t.Fatalf("readiness error = %v, want listen failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readiness failure")
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "listen on control address") {
			t.Fatalf("run error = %v, want listen failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for forwarding failure")
	}
}

func TestBotControlClientUsesAuthenticatedInProcessTransport(t *testing.T) {
	var calls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.RemoteAddr != "127.0.0.1:0" {
			t.Errorf("RemoteAddr = %q", r.RemoteAddr)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer admin-secret" {
			t.Errorf("Authorization = %q", got)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/reload" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"config_path":"config.yaml","rule_count":0}`))
	})
	client := newBotControlFn(handler, testLogger())("admin-secret")
	if client == nil {
		t.Fatal("control client is nil")
	}
	if client.BaseURL() != "http://vmflow.internal" {
		t.Fatalf("BaseURL = %q", client.BaseURL())
	}
	if _, err := client.Reload(context.Background()); err != nil {
		t.Fatalf("in-process reload: %v", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
}

func TestBotControlClientWithoutTokenIsReadOnly(t *testing.T) {
	client := newBotControlFn(http.NotFoundHandler(), testLogger())(" \t ")
	if client != nil {
		t.Fatal("empty control token should not create a write client")
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestDoRequestEnforcesTimeoutWithoutTLS(t *testing.T) {
	if defaultCtlRequestTimeout != 15*time.Second {
		t.Fatalf("defaultCtlRequestTimeout = %s, want 15s", defaultCtlRequestTimeout)
	}
	prev := ctlRequestTimeout
	ctlRequestTimeout = 60 * time.Millisecond
	t.Cleanup(func() { ctlRequestTimeout = prev })

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	start := time.Now()
	_, _, err := doRequest(srv.URL, "secret", controlapi.ClientTLSOptions{}, controlapi.HeaderFlags{}, http.MethodGet, "/v1/session", "")
	if err == nil {
		t.Fatal("expected timeout error from stalled control server, got nil")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("doRequest took %s, expected fast timeout", elapsed)
	}
}

func TestFormatSummaryHostBracketsIPv6Literals(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: "127.0.0.1", want: "127.0.0.1"},
		{input: "edge.example.com", want: "edge.example.com"},
		{input: "::", want: "[::]"},
		{input: "fd00::1", want: "[fd00::1]"},
		{input: "[2001:db8::10]", want: "[2001:db8::10]"},
	}
	for _, tc := range cases {
		if got := formatSummaryHost(tc.input); got != tc.want {
			t.Fatalf("formatSummaryHost(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	var buf bytes.Buffer
	printRuleSummary(&buf, ruleOptions{}, engine.Rule{
		RuleID:     "v6-web",
		Protocol:   engine.ProtocolTCP,
		ListenAddr: "::",
		ListenPort: 8443,
		TargetAddr: "2001:db8::10",
		TargetPort: 443,
	}, i18n.New("en"))
	if got := strings.TrimSpace(buf.String()); !strings.Contains(got, "[::]:8443 -> [2001:db8::10]:443") {
		t.Fatalf("printRuleSummary output = %q, expected bracketed IPv6 endpoints", got)
	}
}

func TestRunForwardingRejectsDNSFallbacksChangeOnHotReload(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	initialYAML := "version: 1\ncontrol_port: 0\ndns_fallbacks:\n  - 1.1.1.1:53\nrules: []\n"
	if err := os.WriteFile(configPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan error, 1)
	done := make(chan error, 1)
	var controlAddr string
	go func() {
		done <- runForwardingWithReadyAndReporter(ctx, cfg, cfg, configPath, testLogger(), ready, func(info runtimeReadyInfo) {
			controlAddr = info.ControlAddress
		})
	}()

	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("readiness failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for readiness")
	}

	updatedYAML := "version: 1\ncontrol_port: 0\ndns_fallbacks: []\nrules: []\n"
	if err := os.WriteFile(configPath, []byte(updatedYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body, err := doRequest(controlAddr, "", controlapi.ClientTLSOptions{}, controlapi.HeaderFlags{}, http.MethodPost, "/v1/reload", "")
	if err != nil {
		t.Fatalf("reload request failed: %v", err)
	}
	if status != http.StatusConflict || !strings.Contains(string(body), "dns_fallbacks") {
		t.Fatalf("reload status=%d body=%s, want 409 mentioning dns_fallbacks", status, string(body))
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}
