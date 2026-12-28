package extplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/7K-Inari/inari-api/gen/go/inari/agent/v1"
	pluginsdk "github.com/7K-Inari/inari-plugin-sdk"
	"github.com/7K-Inari/inari-plugin-sdk/testkit"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/7K-Inari/inari-ext-argocd/internal/argocd"
	"github.com/7K-Inari/inari-ext-argocd/internal/gateway"
)

func newDogfoodMetrics(t *testing.T) *pluginsdk.Metrics {
	t.Helper()
	m, err := pluginsdk.NewMetrics(pluginsdk.MetricsConfig{
		ServiceName:           "inari-ext-argocd",
		ServiceVersion:        Version,
		ServiceInstanceID:     "dogfood-instance",
		DeploymentEnvironment: "ci",
		PrometheusAddr:        "127.0.0.1:0",
	})
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = m.Shutdown(ctx)
	})
	return m
}

func scrapeDogfood(t *testing.T, m *pluginsdk.Metrics) (map[string]*io_prometheus_client.MetricFamily, string) {
	t.Helper()
	addr := m.PrometheusAddr()
	if addr == "" {
		t.Fatal("dogfood Prometheus listener is not configured")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read scrape: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scrape status = %d, body %s", resp.StatusCode, body)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("parse scrape: %v", err)
	}
	return families, string(body)
}

func dogfoodPayload(action string) map[string]any {
	app := map[string]any{"name": "raw-app-canary", "namespace": "argocd", "project": "inari"}
	base := map[string]any{"clusterId": "raw-cluster-canary", "app": app}
	switch action {
	case argocd.ActionRollback:
		base["revisionId"] = 2
	case argocd.ActionResourceAction:
		base["resource"] = map[string]any{"kind": "Deployment", "name": "raw-resource-canary"}
		base["action"] = "restart"
	}
	return base
}

func TestCanonicalMetricContract(t *testing.T) {
	m := newDogfoodMetrics(t)
	gw := &fakeGateway{ack: &agentv1.CommandAck{Result: agentv1.CommandResult_COMMAND_RESULT_APPLIED}}
	p, err := Build(Config{Gateway: gw, Scoping: scoping, Metrics: m})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	client := testkit.Run(t, p)
	actions := []string{argocd.ActionSync, argocd.ActionRefresh, argocd.ActionRollback, argocd.ActionResourceAction}
	for _, action := range actions {
		if _, err := invoke(t, client, action, dogfoodPayload(action)); err != nil {
			t.Fatalf("%s success: %v", action, err)
		}
	}
	if _, err := invoke(t, client, argocd.ActionSync, map[string]any{"clusterId": "raw-cluster-canary"}); err == nil {
		t.Fatal("expected invalid-argument response")
	}
	gw.err = errors.New("raw-gateway-error-canary")
	if _, err := invoke(t, client, argocd.ActionRefresh, dogfoodPayload(argocd.ActionRefresh)); err == nil {
		t.Fatal("expected unavailable response")
	}
	gw.err = nil
	if _, err := invokeWithSession(t, client, argocd.ActionRollback, dogfoodPayload(argocd.ActionRollback), ""); err == nil {
		t.Fatal("expected unauthenticated response")
	}
	gw.ack = &agentv1.CommandAck{Result: agentv1.CommandResult_COMMAND_RESULT_FAILED, Message: "raw-agent-error-canary"}
	if _, err := invoke(t, client, argocd.ActionResourceAction, dogfoodPayload(argocd.ActionResourceAction)); err == nil {
		t.Fatal("expected internal response")
	}
	if _, err := invoke(t, client, "argocd.delete", map[string]any{}); err == nil {
		t.Fatal("expected unknown-action response")
	}

	families, body := scrapeDogfood(t, m)
	if len(families) != 2 {
		t.Fatalf("metric families = %v, want exactly two", families)
	}
	duration := families["inari_extension_invocation_duration_seconds"]
	count := families["inari_extension_invocations_total"]
	if duration == nil || duration.GetType() != io_prometheus_client.MetricType_HISTOGRAM {
		t.Fatalf("duration = %v, want histogram", duration)
	}
	if count == nil || count.GetType() != io_prometheus_client.MetricType_COUNTER {
		t.Fatalf("count = %v, want counter", count)
	}
	if len(duration.Metric) != 9 || len(count.Metric) != 9 {
		t.Fatalf("label sets = duration %d / count %d, want 9 each", len(duration.Metric), len(count.Metric))
	}
	for _, sample := range duration.Metric {
		if sample.Histogram.GetSampleCount() != 1 || sample.Histogram.GetSampleSum() <= 0 {
			t.Errorf("duration sample = %v, want one positive observation", sample)
		}
		if len(sample.Histogram.Bucket) != 11 {
			t.Errorf("duration buckets = %d, want ten finite plus +Inf", len(sample.Histogram.Bucket))
		}
	}
	for _, sample := range count.Metric {
		if sample.Counter.GetValue() != 1 {
			t.Errorf("counter sample = %v, want exactly one invocation", sample)
		}
	}
	wantOutcomes := map[string]bool{
		"argocd.sync/success/success":            true,
		"argocd.sync/error/invalid_argument":     true,
		"argocd.refresh/success/success":         true,
		"argocd.refresh/error/unavailable":       true,
		"argocd.rollback/success/success":        true,
		"argocd.rollback/error/unauthenticated":  true,
		"argocd.resource-action/success/success": true,
		"argocd.resource-action/error/internal":  true,
		"other/error/not_found":                  true,
	}
	for _, sample := range count.Metric {
		labels := dogfoodLabels(sample)
		key := labels["action"] + "/" + labels["result"] + "/" + labels["code"]
		if !wantOutcomes[key] {
			t.Errorf("unexpected outcome %q with labels %v", key, labels)
		}
		delete(wantOutcomes, key)
		if labels["extension"] != "inari-ext-argocd" && labels["action"] != "other" {
			t.Errorf("extension = %q, want canonical identity", labels["extension"])
		}
	}
	for key := range wantOutcomes {
		t.Errorf("missing outcome %q", key)
	}
	assertDogfoodPrivacy(t, families, body)
	actualSeries := len(duration.Metric)*13 + len(count.Metric)
	if actualSeries != 126 {
		t.Errorf("actual dogfood custom series = %d, want 126", actualSeries)
	}
	if actualSeries > 560 {
		t.Fatalf("actual dogfood custom series = %d, exceeds fixed-ArgoCD bound 560", actualSeries)
	}
	t.Logf("ArgoCD RED dogfood: label_sets=9 custom_series=%d planning_estimate=224 conservative_bound=560", actualSeries)
}

func dogfoodLabels(sample *io_prometheus_client.Metric) map[string]string {
	labels := map[string]string{}
	for _, label := range sample.Label {
		labels[label.GetName()] = label.GetValue()
	}
	return labels
}

func assertDogfoodPrivacy(t *testing.T, families map[string]*io_prometheus_client.MetricFamily, body string) {
	t.Helper()
	for _, canary := range []string{
		"user-1", "tenant-acme", "raw-app-canary", "raw-cluster-canary", "raw-resource-canary",
		"raw-token", "raw-gateway-error", "raw-agent-error", "argocd.delete", "https://",
	} {
		if strings.Contains(body, canary) {
			t.Errorf("scrape contains sensitive/unknown canary %q", canary)
		}
	}
	for _, family := range families {
		for _, sample := range family.Metric {
			labels := dogfoodLabels(sample)
			if len(labels) != 8 {
				t.Errorf("%s labels = %v, want four data and four resource labels", family.GetName(), labels)
			}
			for key := range labels {
				switch key {
				case "extension", "action", "result", "code", "service_name", "service_version", "service_instance_id", "deployment_environment_name":
				default:
					t.Errorf("%s has forbidden label %q", family.GetName(), key)
				}
			}
			if labels["service_name"] != "inari-ext-argocd" || labels["service_version"] != Version ||
				labels["service_instance_id"] != "dogfood-instance" || labels["deployment_environment_name"] != "ci" {
				t.Errorf("%s resource identity = %v", family.GetName(), labels)
			}
		}
	}
}

func TestMetricsFromEnv(t *testing.T) {
	t.Run("no-op ignores inherited host settings", func(t *testing.T) {
		t.Setenv("INARI_EXTENSION_METRICS_ADDR", "")
		t.Setenv("INARI_EXTENSION_METRICS_OTLP_ENDPOINT", "")
		t.Setenv("INARI_METRICS_ADDR", "127.0.0.1:0")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		m, err := NewMetricsFromEnv()
		if err != nil {
			t.Fatalf("NewMetricsFromEnv: %v", err)
		}
		defer ShutdownMetrics(m)
		if addr := m.PrometheusAddr(); addr != "" {
			t.Fatalf("inherited host address opened %q", addr)
		}
	})

	t.Run("extension listener and identity", func(t *testing.T) {
		t.Setenv("INARI_EXTENSION_METRICS_ADDR", "127.0.0.1:0")
		t.Setenv("INARI_EXTENSION_INSTANCE_ID", "env-instance")
		t.Setenv("INARI_DEPLOYMENT_ENVIRONMENT", "e2e")
		m, err := NewMetricsFromEnv()
		if err != nil {
			t.Fatalf("NewMetricsFromEnv: %v", err)
		}
		defer ShutdownMetrics(m)
		if addr := m.PrometheusAddr(); addr == "" {
			t.Fatal("extension-specific listener was not opened")
		}
	})

	t.Run("invalid environment fails open", func(t *testing.T) {
		t.Setenv("INARI_EXTENSION_METRICS_ADDR", "127.0.0.1:0")
		t.Setenv("INARI_DEPLOYMENT_ENVIRONMENT", "qa")
		m, err := NewMetricsFromEnv()
		if err == nil {
			t.Fatal("expected invalid environment diagnostic")
		}
		defer ShutdownMetrics(m)
		if addr := m.PrometheusAddr(); addr != "" {
			t.Fatalf("invalid environment opened listener %q", addr)
		}
	})
}

type concurrentDogfoodGateway struct{}

func (concurrentDogfoodGateway) InvokeAction(_ context.Context, req gateway.Request) (*agentv1.CommandAck, error) {
	return &agentv1.CommandAck{
		CommandId: req.Command.GetCommandId(),
		Result:    agentv1.CommandResult_COMMAND_RESULT_APPLIED,
	}, nil
}

func TestMetricsConcurrentAllActions(t *testing.T) {
	m := newDogfoodMetrics(t)
	p, err := Build(Config{Gateway: concurrentDogfoodGateway{}, Scoping: scoping, Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	client := testkit.Run(t, p)
	actions := []string{argocd.ActionSync, argocd.ActionRefresh, argocd.ActionRollback, argocd.ActionResourceAction}
	const perAction = 10
	var wg sync.WaitGroup
	errs := make(chan error, len(actions)*perAction)
	for _, action := range actions {
		payload, err := json.Marshal(dogfoodPayload(action))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < perAction; i++ {
			wg.Add(1)
			go func(action string, payload []byte) {
				defer wg.Done()
				ctx := withUserSession(context.Background(), "raw-token-canary")
				if _, err := client.Invoke(ctx, action, testAuth, payload); err != nil {
					errs <- fmt.Errorf("%s: %w", action, err)
				}
			}(action, payload)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	families, body := scrapeDogfood(t, m)
	count := families["inari_extension_invocations_total"]
	if count == nil || len(count.Metric) != len(actions) {
		t.Fatalf("concurrent count family = %v, want four action label sets", count)
	}
	for _, sample := range count.Metric {
		if sample.Counter.GetValue() != perAction {
			t.Errorf("concurrent counter = %f, want %d; labels %v", sample.Counter.GetValue(), perAction, dogfoodLabels(sample))
		}
	}
	assertDogfoodPrivacy(t, families, body)
}
