package capture

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/benkelly/corectx/internal/analyse"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Logging sets up the log outputs from the environment and returns the logger for crash
// events, or nil if no output needs them.
//
//   - CORECTX_LOG_FORMAT=json writes every log line as JSON to stdout.
//   - OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_LOGS_ENDPOINT also sends them as
//     OTLP log records over HTTP. The other standard OTEL_* variables apply too.
//
// In text mode, only crash events go to OTLP, and the readable log stays as it is.
// JSON lines go to out: stdout normally, stderr when stdout carries MCP messages.
func Logging(ctx context.Context, service string, out io.Writer) (events *slog.Logger, jsonLogs bool, shutdown func(context.Context) error, err error) {
	shutdown = func(context.Context) error { return nil }
	var handlers []slog.Handler
	jsonLogs = os.Getenv("CORECTX_LOG_FORMAT") == "json"
	if jsonLogs {
		handlers = append(handlers, slog.NewJSONHandler(out, nil))
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "" {
		exp, err := otlploghttp.New(ctx)
		if err != nil {
			return nil, false, shutdown, err
		}
		res, err := resource.Merge(resource.Default(), resource.NewSchemaless(serviceName(service)))
		if err != nil {
			return nil, false, shutdown, err
		}
		provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)), sdklog.WithResource(res))
		handlers = append(handlers, otelslog.NewHandler("github.com/benkelly/corectx", otelslog.WithLoggerProvider(provider)))
		shutdown = provider.Shutdown
	}
	if len(handlers) == 0 {
		return nil, false, shutdown, nil
	}
	events = slog.New(slog.NewMultiHandler(handlers...))
	if jsonLogs {
		slog.SetDefault(events)
	}
	return events, jsonLogs, shutdown, nil
}

// serviceName keeps OTEL_SERVICE_NAME if it is set.
func serviceName(def string) attribute.KeyValue {
	if v := os.Getenv("OTEL_SERVICE_NAME"); v != "" {
		def = v
	}
	return attribute.String("service.name", def)
}

// crashAttrs describes one uploaded crash. Kubernetes fields use the OpenTelemetry
// semantic convention names, so log backends can join them with other pod logs.
func crashAttrs(bucket, dir string, m *Meta, card string) []any {
	attrs := []any{
		"corectx.crash.id", m.ID,
		"corectx.crash.s3", "s3://" + bucket + "/" + m.ID + "/",
		"corectx.crash.time", m.Time,
		"k8s.node.name", m.Node,
		"k8s.namespace.name", m.Namespace,
		"k8s.pod.name", m.Pod,
		"k8s.container.name", m.Container,
		"container.image.name", m.Image,
		"container.image.id", m.ImageID,
	}
	var c analyse.Crash
	if b, err := os.ReadFile(filepath.Join(dir, "crash.json")); err == nil && json.Unmarshal(b, &c) == nil {
		attrs = append(attrs,
			"corectx.crash.signal", c.Signal,
			"corectx.crash.process", c.Process,
			"corectx.crash.runtime", c.Runtime,
			"corectx.crash.where", c.Where(),
		)
	}
	return append(attrs, "corectx.crash.card", card)
}
