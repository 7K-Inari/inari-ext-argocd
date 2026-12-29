package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/7K-Inari/inari-api/gen/go/inari/agent/v1"
	pluginsdk "github.com/7K-Inari/inari-plugin-sdk"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/7K-Inari/inari-ext-argocd/internal/argocd"
	"github.com/7K-Inari/inari-ext-argocd/internal/extplugin"
	"github.com/7K-Inari/inari-ext-argocd/internal/gateway"
)

type fakeGateway struct {
	last gateway.Request
	ack  *agentv1.CommandAck
	err  error
}

func (f *fakeGateway) InvokeAction(_ context.Context, req gateway.Request) (*agentv1.CommandAck, error) {
	f.last = req
	return f.ack, f.err
}

func buildHandler(t *testing.T, gw gateway.Gateway) http.Handler {
	t.Helper()
	return buildHandlerWithMetrics(t, gw, nil)
}

func buildHandlerWithMetrics(t *testing.T, gw gateway.Gateway, metrics *pluginsdk.Metrics) http.Handler {
	t.Helper()
	p, err := extplugin.Build(extplugin.Config{
		Gateway: gw,
		Scoping: argocd.Scoping{ManagedProjects: []string{"inari"}},
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return newDialMux(p)
}

func syncBody() string {
	return `{"clusterId":"cluster-1","app":{"name":"web-shop","namespace":"argocd","project":"inari"}}`
}

type dialSuccessGateway struct{}

func (dialSuccessGateway) InvokeAction(_ context.Context, req gateway.Request) (*agentv1.CommandAck, error) {
	return &agentv1.CommandAck{CommandId: req.Command.GetCommandId(), Result: agentv1.CommandResult_COMMAND_RESULT_APPLIED}, nil
}

func dialBody(action string) string {
	switch action {
	case argocd.ActionRollback:
		return `{"clusterId":"raw-cluster-canary","app":{"name":"raw-app-canary","namespace":"argocd","project":"inari"},"revisionId":2}`
	case argocd.ActionResourceAction:
		return `{"clusterId":"raw-cluster-canary","app":{"name":"raw-app-canary","namespace":"argocd","project":"inari"},"resource":{"kind":"Deployment","name":"raw-resource-canary"},"action":"restart"}`
	default:
		return `{"clusterId":"raw-cluster-canary","app":{"name":"raw-app-canary","namespace":"argocd","project":"inari"}}`
	}
}

func requestDialAction(client *http.Client, baseURL, action string) error {
	req, err := http.NewRequest(http.MethodPost, baseURL+"/actions/"+action, strings.NewReader(dialBody(action)))
	if err != nil {
		return err
	}
	req.Header.Set("X-Inari-User", "raw-user-canary")
	req.Header.Set("X-Inari-Org", "raw-tenant-canary")
	req.Header.Set("X-Inari-Auth-Method", "oidc-sso-session")
	req.Header.Set("X-Inari-Downstream-Authorization", "Bearer raw-token-canary")
	req.Header.Set("X-Request-Id", "raw-request-canary")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s status = %d", action, resp.StatusCode)
	}
	return nil
}

func scrapeDialMetrics(t *testing.T, metrics *pluginsdk.Metrics) (map[string]*io_prometheus_client.MetricFamily, string) {
	t.Helper()
	addr := metrics.PrometheusAddr()
	if addr == "" {
		t.Fatal("dial metrics listener is not configured")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape status = %d", resp.StatusCode)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("parse scrape: %v", err)
	}
	return families, string(body)
}

func TestDialModeNoOpDefault(t *testing.T) {
	var exports atomic.Int64
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		exports.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	t.Setenv("INARI_EXTENSION_METRICS_ADDR", "")
	t.Setenv("INARI_EXTENSION_METRICS_OTLP_ENDPOINT", "")
	t.Setenv("INARI_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	metrics, err := extplugin.NewMetricsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer extplugin.ShutdownMetrics(metrics)
	app := httptest.NewServer(buildHandlerWithMetrics(t, dialSuccessGateway{}, metrics))
	defer app.Close()
	client := app.Client()
	client.Timeout = time.Second
	if err := requestDialAction(client, app.URL, argocd.ActionSync); err != nil {
		t.Fatal(err)
	}
	if addr := metrics.PrometheusAddr(); addr != "" {
		t.Fatalf("no-op listener = %q", addr)
	}
	if exports.Load() != 0 {
		t.Fatalf("no-op setup made %d export requests", exports.Load())
	}
}

func TestDialModePrivateMetricsScrape(t *testing.T) {
	t.Setenv("INARI_EXTENSION_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("INARI_EXTENSION_INSTANCE_ID", "dial-instance")
	t.Setenv("INARI_DEPLOYMENT_ENVIRONMENT", "e2e")
	metrics, err := extplugin.NewMetricsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer extplugin.ShutdownMetrics(metrics)
	app := httptest.NewServer(buildHandlerWithMetrics(t, dialSuccessGateway{}, metrics))
	defer app.Close()
	client := app.Client()
	client.Timeout = time.Second
	actions := []string{argocd.ActionSync, argocd.ActionRefresh, argocd.ActionRollback, argocd.ActionResourceAction}
	for _, action := range actions {
		if err := requestDialAction(client, app.URL, action); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := client.Get(app.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("application /metrics status = %d, want 404", resp.StatusCode)
	}
	families, body := scrapeDialMetrics(t, metrics)
	if len(families) != 2 {
		t.Fatalf("dial metric families = %v, want exactly two", families)
	}
	count := families["inari_extension_invocations_total"]
	duration := families["inari_extension_invocation_duration_seconds"]
	if count == nil || duration == nil || len(count.Metric) != 4 || len(duration.Metric) != 4 {
		t.Fatalf("dial label sets = count %v / duration %v, want four", count, duration)
	}
	for _, sample := range count.Metric {
		if sample.Counter.GetValue() != 1 {
			t.Errorf("dial counter = %f, want exactly one", sample.Counter.GetValue())
		}
	}
	for _, canary := range []string{"raw-user-canary", "raw-tenant-canary", "raw-token-canary", "raw-cluster-canary", "raw-app-canary", "raw-resource-canary", "raw-request-canary"} {
		if strings.Contains(body, canary) {
			t.Errorf("dial scrape leaked %q", canary)
		}
	}
	t.Logf("dial RED dogfood: label_sets=4 custom_series=56 conservative_bound=560")
}

func TestDialModeConcurrentMetrics(t *testing.T) {
	metrics, err := pluginsdk.NewMetrics(pluginsdk.MetricsConfig{
		ServiceName: "inari-ext-argocd", ServiceVersion: extplugin.Version,
		ServiceInstanceID: "dial-instance", DeploymentEnvironment: "ci", PrometheusAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer extplugin.ShutdownMetrics(metrics)
	app := httptest.NewServer(buildHandlerWithMetrics(t, dialSuccessGateway{}, metrics))
	defer app.Close()
	client := app.Client()
	client.Timeout = 2 * time.Second
	actions := []string{argocd.ActionSync, argocd.ActionRefresh, argocd.ActionRollback, argocd.ActionResourceAction}
	const perAction = 5
	var wg sync.WaitGroup
	errs := make(chan error, len(actions)*perAction)
	for _, action := range actions {
		for i := 0; i < perAction; i++ {
			wg.Add(1)
			go func(action string) {
				defer wg.Done()
				if err := requestDialAction(client, app.URL, action); err != nil {
					errs <- err
				}
			}(action)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	families, _ := scrapeDialMetrics(t, metrics)
	count := families["inari_extension_invocations_total"]
	if count == nil || len(count.Metric) != 4 {
		t.Fatalf("concurrent dial count = %v, want four actions", count)
	}
	for _, sample := range count.Metric {
		if sample.Counter.GetValue() != perAction {
			t.Errorf("concurrent dial counter = %f, want %d", sample.Counter.GetValue(), perAction)
		}
	}
}

func TestDialModeExporterFailureIsolation(t *testing.T) {
	t.Run("HTTP failure", func(t *testing.T) {
		var requests atomic.Int64
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer receiver.Close()
		metrics, err := pluginsdk.NewMetrics(pluginsdk.MetricsConfig{
			ServiceName: "inari-ext-argocd", ServiceVersion: extplugin.Version,
			ServiceInstanceID: "dial-instance", DeploymentEnvironment: "ci",
			OTLPEndpoint: receiver.URL, OTLPExportInterval: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer extplugin.ShutdownMetrics(metrics)
		app := httptest.NewServer(buildHandlerWithMetrics(t, dialSuccessGateway{}, metrics))
		defer app.Close()
		client := app.Client()
		client.Timeout = time.Second
		if err := requestDialAction(client, app.URL, argocd.ActionSync); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for requests.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if requests.Load() == 0 {
			t.Fatal("failing receiver received no export attempt")
		}
	})

	t.Run("invalid configuration", func(t *testing.T) {
		t.Setenv("INARI_EXTENSION_METRICS_OTLP_ENDPOINT", "://invalid-endpoint")
		metrics, setupErr := extplugin.NewMetricsFromEnv()
		if setupErr == nil {
			t.Fatal("expected invalid configuration diagnostic")
		}
		defer extplugin.ShutdownMetrics(metrics)
		app := httptest.NewServer(buildHandlerWithMetrics(t, dialSuccessGateway{}, metrics))
		defer app.Close()
		client := app.Client()
		client.Timeout = time.Second
		if err := requestDialAction(client, app.URL, argocd.ActionSync); err != nil {
			t.Fatal(err)
		}
	})
}

func TestActionsHandlerForwardsHostInjectedCredential(t *testing.T) {
	gw := &fakeGateway{ack: &agentv1.CommandAck{CommandId: "cmd-1", Result: agentv1.CommandResult_COMMAND_RESULT_APPLIED}}
	h := buildHandler(t, gw)
	r := httptest.NewRequest(http.MethodPost, "/actions/argocd.sync", strings.NewReader(syncBody()))
	r.Header.Set("X-Inari-User", "user-1")
	r.Header.Set("X-Inari-Org", "tenant-acme")
	r.Header.Set("X-Inari-Auth-Method", "oidc-sso-session")
	r.Header.Set("X-Inari-Downstream-Authorization", "Bearer sso-token-123")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if gw.last.UserToken != "sso-token-123" {
		t.Fatalf("expected per-user token forwarded to gateway, got %q", gw.last.UserToken)
	}
	if gw.last.TenantID != "tenant-acme" {
		t.Fatalf("tenant binding: %q", gw.last.TenantID)
	}
}

func TestActionsHandlerFailsClosedWithoutSession(t *testing.T) {
	gw := &fakeGateway{ack: &agentv1.CommandAck{CommandId: "cmd-1", Result: agentv1.CommandResult_COMMAND_RESULT_APPLIED}}
	h := buildHandler(t, gw)
	r := httptest.NewRequest(http.MethodPost, "/actions/argocd.sync", strings.NewReader(syncBody()))
	r.Header.Set("X-Inari-User", "user-1")
	r.Header.Set("X-Inari-Org", "tenant-acme")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Inari-Reauth"); got != "argocd" {
		t.Fatalf("expected X-Inari-Reauth: argocd, got %q", got)
	}
	if !strings.Contains(w.Body.String(), `"code":"reauth_required"`) {
		t.Fatalf("expected typed reauth body, got %s", w.Body.String())
	}
	if gw.last.Command != nil {
		t.Fatal("gateway must not be called without a user session")
	}
}

func TestEntrypointsAdoptSharedMetrics(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		wantShutdown bool
	}{
		{name: "exec", path: "../inari-ext-argocd/main.go"},
		{name: "dial", path: "main.go", wantShutdown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatalf("read entrypoint: %v", err)
			}
			text := string(source)
			for _, want := range []string{"NewMetricsFromEnv()", "cfg.Metrics = metrics"} {
				if !strings.Contains(text, want) {
					t.Errorf("entrypoint does not contain %q", want)
				}
			}
			if tc.wantShutdown && !strings.Contains(text, "ShutdownMetrics(metrics)") {
				t.Error("dial entrypoint does not own bounded metrics cleanup")
			}
		})
	}
}

func TestActionsHandlerSignalsReauthOnExpiredDownstreamSession(t *testing.T) {
	gw := &fakeGateway{ack: &agentv1.CommandAck{
		CommandId: "cmd-2",
		Result:    agentv1.CommandResult_COMMAND_RESULT_FAILED,
		Message:   argocd.ReauthSignalPrefix + ": argocd session expired (401)",
	}}
	h := buildHandler(t, gw)
	r := httptest.NewRequest(http.MethodPost, "/actions/argocd.sync", strings.NewReader(syncBody()))
	r.Header.Set("X-Inari-User", "user-1")
	r.Header.Set("X-Inari-Org", "tenant-acme")
	r.Header.Set("X-Inari-Auth-Method", "oidc-sso-session")
	r.Header.Set("X-Inari-Downstream-Authorization", "Bearer expired-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Inari-Reauth"); got != "argocd" {
		t.Fatalf("expected X-Inari-Reauth: argocd, got %q", got)
	}
	if !strings.Contains(w.Body.String(), `"code":"reauth_required"`) {
		t.Fatalf("expected typed reauth body, got %s", w.Body.String())
	}
}
