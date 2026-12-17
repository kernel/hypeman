package jwtauth

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/kernel/hypeman/lib/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
)

type logCollector struct {
	collogspb.UnimplementedLogsServiceServer
	mu       sync.Mutex
	requests []*collogspb.ExportLogsServiceRequest
}

func (c *logCollector) Export(_ context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return &collogspb.ExportLogsServiceResponse{}, nil
}

// TestCallersLogExportsOverOTLP sends caller log lines for subjects that are
// not valid UTF-8 or whose cut would split a character through the OTLP gRPC
// exporter in one batch with an unrelated record. Protobuf refuses to marshal
// a request with an invalid string, which would lose the whole batch.
func TestCallersLogExportsOverOTLP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	collector := &logCollector{}
	server := grpc.NewServer()
	collogspb.RegisterLogsServiceServer(server, collector)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	ctx := context.Background()
	exporter, err := otlploggrpc.New(ctx, otlploggrpc.WithEndpoint(listener.Addr().String()), otlploggrpc.WithInsecure())
	require.NoError(t, err)
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)))
	t.Cleanup(func() { _ = provider.Shutdown(ctx) })
	log := slog.New(otelslog.NewHandler("test", otelslog.WithLoggerProvider(provider)))

	c, _, _, _ := newTestCallers(t, true)
	subjects := []string{
		strings.Repeat("x", 124) + "\u00e9" + "tail",
		"bad\xff\xfebytes",
	}
	log.Info("unrelated record")
	for _, subject := range subjects {
		r := requestFrom("198.51.100.1:5000")
		c.record(r.WithContext(logger.AddToContext(r.Context(), log)), KindAPI, subject, false)
	}
	require.NoError(t, provider.ForceFlush(ctx))

	collector.mu.Lock()
	defer collector.mu.Unlock()
	var bodies, logged []string
	for _, req := range collector.requests {
		for _, resource := range req.GetResourceLogs() {
			for _, scope := range resource.GetScopeLogs() {
				for _, record := range scope.GetLogRecords() {
					bodies = append(bodies, record.GetBody().GetStringValue())
					for _, attr := range record.GetAttributes() {
						if attr.GetKey() == "subject" {
							logged = append(logged, attr.GetValue().GetStringValue())
						}
					}
				}
			}
		}
	}
	assert.Equal(t, []string{"unrelated record", "secret-signed token accepted", "secret-signed token accepted"}, bodies)
	require.Len(t, logged, 2)
	assert.Equal(t, strings.Repeat("x", 124)+"...", logged[0])
	assert.Equal(t, "bad\uFFFDbytes", logged[1])
	for _, subject := range logged {
		assert.True(t, utf8.ValidString(subject))
	}
}
