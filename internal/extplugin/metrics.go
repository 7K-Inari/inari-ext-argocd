package extplugin

import (
	"context"
	"os"
	"time"

	pluginsdk "github.com/7K-Inari/inari-plugin-sdk"
)

const metricsShutdownTimeout = 5 * time.Second

// NewMetricsFromEnv builds optional extension-owned telemetry. Empty extension
// endpoint settings remain a no-op even when the host has its own telemetry.
func NewMetricsFromEnv() (*pluginsdk.Metrics, error) {
	return pluginsdk.NewMetrics(pluginsdk.MetricsConfig{
		ServiceName:           Info.Name,
		ServiceVersion:        Info.Version,
		ServiceInstanceID:     os.Getenv("INARI_EXTENSION_INSTANCE_ID"),
		DeploymentEnvironment: os.Getenv("INARI_DEPLOYMENT_ENVIRONMENT"),
		PrometheusAddr:        os.Getenv("INARI_EXTENSION_METRICS_ADDR"),
		OTLPEndpoint:          os.Getenv("INARI_EXTENSION_METRICS_OTLP_ENDPOINT"),
	})
}

// ShutdownMetrics releases optional telemetry within the extension lifecycle bound.
func ShutdownMetrics(m *pluginsdk.Metrics) {
	ctx, cancel := context.WithTimeout(context.Background(), metricsShutdownTimeout)
	defer cancel()
	_ = m.Shutdown(ctx)
}
