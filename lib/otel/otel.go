// Package otel provides OpenTelemetry initialization and configuration.
package otel

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	goruntime "runtime"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	otelruntime "go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
)

// Config holds OpenTelemetry configuration.
type Config struct {
	Enabled                  bool
	Endpoint                 string
	ServiceName              string
	ServiceInstanceID        string
	Insecure                 bool
	MetricExportInterval     string
	SuccessfulGetSampleRatio float64
	Version                  string
	Env                      string
	// ResourceAttributes are added to the resource every signal carries.
	ResourceAttributes []attribute.KeyValue
}

// Provider holds initialized OTel providers.
type Provider struct {
	TracerProvider *sdktrace.TracerProvider
	MeterProvider  *sdkmetric.MeterProvider
	LoggerProvider *sdklog.LoggerProvider
	Tracer         trace.Tracer
	Meter          metric.Meter
	LogHandler     slog.Handler
	MetricsHandler http.Handler
	startTime      time.Time
}

var runtimeMetricsState struct {
	mu      sync.Mutex
	started bool
}

func startRuntimeMetricsOnce(meterProvider metric.MeterProvider) (bool, error) {
	runtimeMetricsState.mu.Lock()
	defer runtimeMetricsState.mu.Unlock()

	if runtimeMetricsState.started {
		return false, nil
	}
	if err := otelruntime.Start(otelruntime.WithMeterProvider(meterProvider)); err != nil {
		return false, err
	}
	runtimeMetricsState.started = true
	return true, nil
}

// Init initializes OpenTelemetry with the given configuration.
// Returns a shutdown function that should be called on application exit.
func Init(ctx context.Context, cfg Config) (*Provider, func(context.Context) error, error) {
	// Create resource with service information.
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			append([]attribute.KeyValue{
				semconv.ServiceName(cfg.ServiceName),
				semconv.ServiceVersion(cfg.Version),
				semconv.ServiceInstanceID(cfg.ServiceInstanceID),
				semconv.DeploymentEnvironmentName(cfg.Env),
			}, cfg.ResourceAttributes...)...,
		),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("create resource: %w", err)
	}

	// Create Prometheus pull exporter and registry (required for always-on /metrics).
	promRegistry := prometheus.NewRegistry()
	promExporter, err := otelprometheus.New(otelprometheus.WithRegisterer(promRegistry))
	if err != nil {
		return nil, nil, fmt.Errorf("create prometheus exporter: %w", err)
	}

	meterProviderOpts := []sdkmetric.Option{
		sdkmetric.WithReader(promExporter),
		sdkmetric.WithResource(res),
	}

	// Add OTLP metric push reader when enabled. Failures are non-fatal.
	if cfg.Enabled {
		metricOpts := []otlpmetricgrpc.Option{
			otlpmetricgrpc.WithEndpoint(cfg.Endpoint),
		}
		if cfg.Insecure {
			metricOpts = append(metricOpts, otlpmetricgrpc.WithInsecure())
		}
		metricExporter, metricErr := otlpmetricgrpc.New(ctx, metricOpts...)
		if metricErr != nil {
			slog.Warn("failed to initialize OTLP metric push exporter; continuing with pull metrics only", "error", metricErr)
		} else {
			periodicOpts := []sdkmetric.PeriodicReaderOption{}
			if cfg.MetricExportInterval != "" {
				if interval, parseErr := time.ParseDuration(cfg.MetricExportInterval); parseErr != nil {
					slog.Warn("invalid OTLP metric export interval; using default", "value", cfg.MetricExportInterval, "error", parseErr)
				} else {
					periodicOpts = append(periodicOpts, sdkmetric.WithInterval(interval))
				}
			}
			meterProviderOpts = append(meterProviderOpts, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter, periodicOpts...)))
		}
	}

	// Create meter provider with at least the Prometheus pull reader.
	meterProvider := sdkmetric.NewMeterProvider(meterProviderOpts...)

	var tracerProvider *sdktrace.TracerProvider
	var loggerProvider *sdklog.LoggerProvider
	var logHandler slog.Handler

	if cfg.Enabled {
		// Create trace provider (exporting when OTLP trace exporter initializes successfully).
		traceOpts := []otlptracegrpc.Option{
			otlptracegrpc.WithEndpoint(cfg.Endpoint),
		}
		if cfg.Insecure {
			traceOpts = append(traceOpts, otlptracegrpc.WithInsecure())
		}
		traceExporter, traceErr := otlptracegrpc.New(ctx, traceOpts...)
		if traceErr != nil {
			slog.Warn("failed to initialize OTLP trace exporter; continuing without trace export", "error", traceErr)
			tracerProvider = sdktrace.NewTracerProvider(
				sdktrace.WithSampler(newSuccessfulGETSampler(cfg.SuccessfulGetSampleRatio)),
				sdktrace.WithResource(res),
			)
		} else {
			tracerProvider = sdktrace.NewTracerProvider(
				sdktrace.WithBatcher(traceExporter),
				sdktrace.WithSampler(newSuccessfulGETSampler(cfg.SuccessfulGetSampleRatio)),
				sdktrace.WithResource(res),
			)
		}

		// Create log exporter/provider. Failures are non-fatal.
		logOpts := []otlploggrpc.Option{
			otlploggrpc.WithEndpoint(cfg.Endpoint),
		}
		if cfg.Insecure {
			logOpts = append(logOpts, otlploggrpc.WithInsecure())
		}
		logExporter, logErr := otlploggrpc.New(ctx, logOpts...)
		if logErr != nil {
			slog.Warn("failed to initialize OTLP log exporter; continuing without OTLP log export", "error", logErr)
		} else {
			loggerProvider = sdklog.NewLoggerProvider(
				sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
				sdklog.WithResource(res),
			)
			logHandler = otelslog.NewHandler(cfg.ServiceName, otelslog.WithLoggerProvider(loggerProvider))
		}
	}

	// Set global providers.
	if tracerProvider != nil {
		otel.SetTracerProvider(tracerProvider)
	}
	otel.SetMeterProvider(meterProvider)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	// Start runtime metrics collection.
	startedRuntimeMetrics, err := startRuntimeMetricsOnce(meterProvider)
	if err != nil {
		if tracerProvider != nil {
			tracerProvider.Shutdown(ctx)
		}
		meterProvider.Shutdown(ctx)
		if loggerProvider != nil {
			loggerProvider.Shutdown(ctx)
		}
		return nil, nil, fmt.Errorf("start runtime metrics: %w", err)
	}
	if !startedRuntimeMetrics {
		// Tests may initialize telemetry more than once in the same process.
		// Runtime instrumentation is process-scoped, so skip duplicate starts.
		slog.Warn("runtime metrics instrumentation already initialized; skipping duplicate start")
	}

	tracer := otel.Tracer(cfg.ServiceName)
	if tracerProvider != nil {
		tracer = tracerProvider.Tracer(cfg.ServiceName)
	}

	provider := &Provider{
		TracerProvider: tracerProvider,
		MeterProvider:  meterProvider,
		LoggerProvider: loggerProvider,
		Tracer:         tracer,
		Meter:          meterProvider.Meter(cfg.ServiceName),
		LogHandler:     logHandler,
		MetricsHandler: promhttp.HandlerFor(promRegistry, promhttp.HandlerOpts{}),
		startTime:      time.Now(),
	}

	// Register system metrics (uptime, info).
	if err := provider.registerSystemMetrics(cfg); err != nil {
		if tracerProvider != nil {
			tracerProvider.Shutdown(ctx)
		}
		meterProvider.Shutdown(ctx)
		if loggerProvider != nil {
			loggerProvider.Shutdown(ctx)
		}
		return nil, nil, fmt.Errorf("register system metrics: %w", err)
	}

	shutdown := func(ctx context.Context) error {
		var errs []error
		if tracerProvider != nil {
			if err := tracerProvider.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("shutdown tracer: %w", err))
			}
		}
		if err := meterProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown meter: %w", err))
		}
		if loggerProvider != nil {
			if err := loggerProvider.Shutdown(ctx); err != nil {
				errs = append(errs, fmt.Errorf("shutdown logger: %w", err))
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("shutdown errors: %v", errs)
		}
		return nil
	}

	return provider, shutdown, nil
}

// registerSystemMetrics registers uptime and info metrics.
func (p *Provider) registerSystemMetrics(cfg Config) error {
	// Uptime gauge
	uptime, err := p.Meter.Float64ObservableGauge(
		"hypeman_uptime_seconds",
		metric.WithDescription("Process uptime in seconds"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return fmt.Errorf("create uptime gauge: %w", err)
	}

	// Info gauge (always 1, with version labels)
	info, err := p.Meter.Int64ObservableGauge(
		"hypeman_info",
		metric.WithDescription("Hypeman build information"),
	)
	if err != nil {
		return fmt.Errorf("create info gauge: %w", err)
	}

	_, err = p.Meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			o.ObserveFloat64(uptime, time.Since(p.startTime).Seconds())
			o.ObserveInt64(info, 1,
				metric.WithAttributes(
					semconv.ServiceVersion(cfg.Version),
					semconv.TelemetrySDKLanguageGo,
				),
			)
			return nil
		},
		uptime,
		info,
	)
	if err != nil {
		return fmt.Errorf("register callback: %w", err)
	}

	return nil
}

// Tracer returns a tracer for the given subsystem.
func (p *Provider) TracerFor(subsystem string) trace.Tracer {
	if p.TracerProvider != nil {
		return p.TracerProvider.Tracer(subsystem)
	}
	return otel.Tracer(subsystem)
}

// Meter returns a meter for the given subsystem.
func (p *Provider) MeterFor(subsystem string) metric.Meter {
	if p.MeterProvider != nil {
		return p.MeterProvider.Meter(subsystem)
	}
	return otel.Meter(subsystem)
}

// GoVersion returns the Go version used to build the binary.
func GoVersion() string {
	return goruntime.Version()
}

// globalLogHandler holds the OTel log handler for use by the logger package.
var globalLogHandler slog.Handler

// SetGlobalLogHandler sets the global OTel log handler.
func SetGlobalLogHandler(h slog.Handler) {
	globalLogHandler = h
}

// GetGlobalLogHandler returns the global OTel log handler.
func GetGlobalLogHandler() slog.Handler {
	return globalLogHandler
}
