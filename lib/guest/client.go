package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/kernel/hypeman/lib/hypervisor"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	// vsockGuestPort is the port the guest-agent listens on inside the guest
	vsockGuestPort = 2222

	guestExecFastRetryInterval = 25 * time.Millisecond
	guestExecSlowRetryInterval = 250 * time.Millisecond
	guestExecFastRetryWindow   = 2 * time.Second
)

// AgentVSockDialError indicates the vsock dial to the guest agent failed.
// This typically means the VM is still booting or the agent hasn't started yet.
type AgentVSockDialError struct {
	Err error
}

func (e *AgentVSockDialError) Error() string {
	return fmt.Sprintf("vsock dial failed (VM may still be booting): %v", e.Err)
}

func (e *AgentVSockDialError) Unwrap() error {
	return e.Err
}

// connPool manages reusable gRPC connections per vsock dialer key
// This avoids the overhead and potential issues of rapidly creating/closing connections
var connPool = struct {
	sync.RWMutex
	conns map[string]*grpc.ClientConn
}{
	conns: make(map[string]*grpc.ClientConn),
}

// GetOrCreateConn returns an existing connection or creates a new one using a VsockDialer.
// This supports multiple hypervisor types (Cloud Hypervisor, QEMU, etc.).
func GetOrCreateConn(ctx context.Context, dialer hypervisor.VsockDialer) (*grpc.ClientConn, error) {
	key := dialer.Key()

	// Try read lock first for existing connection
	connPool.RLock()
	if conn, ok := connPool.conns[key]; ok {
		connPool.RUnlock()
		return conn, nil
	}
	connPool.RUnlock()

	// Need to create new connection - acquire write lock
	connPool.Lock()
	defer connPool.Unlock()

	// Double-check after acquiring write lock
	if conn, ok := connPool.conns[key]; ok {
		return conn, nil
	}

	conn, err := dialGuestConn(ctx, dialer)
	if err != nil {
		return nil, err
	}
	connPool.conns[key] = conn
	slog.Debug("created new gRPC connection", "key", key)
	return conn, nil
}

// dialGuestConn creates a gRPC client connection to the guest agent. The connection is
// not registered in the pool, so the caller owns it.
func dialGuestConn(ctx context.Context, dialer hypervisor.VsockDialer) (*grpc.ClientConn, error) {
	traceCtx := ctx
	conn, err := grpc.Dial("passthrough:///vsock",
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			if span := trace.SpanFromContext(traceCtx); span.SpanContext().IsValid() {
				ctx = trace.ContextWithSpan(ctx, span)
			}
			netConn, err := dialer.DialVsock(ctx, vsockGuestPort)
			if err != nil {
				return nil, &AgentVSockDialError{Err: err}
			}
			return netConn, nil
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("create grpc connection: %w", err)
	}
	return conn, nil
}

// CloseConn removes and closes a connection from the pool by key.
func CloseConn(dialerKey string) {
	connPool.Lock()
	conn, ok := connPool.conns[dialerKey]
	if ok {
		delete(connPool.conns, dialerKey)
	}
	connPool.Unlock()

	if !ok {
		return
	}
	go func() {
		if err := conn.Close(); err != nil {
			slog.Debug("failed to close gRPC connection", "key", dialerKey, "error", err)
			return
		}
		slog.Debug("closed and removed gRPC connection from pool", "key", dialerKey)
	}()
}

// ExitStatus represents command exit information
type ExitStatus struct {
	Code int
}

// Note: WindowSize is defined in guest.pb.go (proto-generated)
// Use guest.WindowSize{Rows: N, Cols: M} for resize events

// ExecOptions configures command execution
type ExecOptions struct {
	Command      []string
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	TTY          bool
	Env          map[string]string  // Environment variables
	Cwd          string             // Working directory (optional)
	Timeout      int32              // Execution timeout in seconds (0 = no timeout)
	WaitForAgent time.Duration      // Max time to wait for agent to be ready (0 = no wait, fail immediately)
	Rows         uint32             // Initial terminal rows (0 = default 24)
	Cols         uint32             // Initial terminal cols (0 = default 80)
	ResizeChan   <-chan *WindowSize // Optional: channel to receive resize events (pointer to avoid copying mutex)
}

type ReconfigureNetworkOptions struct {
	InterfaceName string
	MAC           string
	IPv4          string
	Prefix        uint32
	Gateway       string
	WaitForAgent  time.Duration
}

func ReconfigureNetworkInInstance(ctx context.Context, dialer hypervisor.VsockDialer, opts ReconfigureNetworkOptions) error {
	if opts.WaitForAgent == 0 {
		err := reconfigureNetworkOnce(ctx, dialer, opts)
		if err != nil && isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return err
	}

	ctx, span := otel.Tracer("hypeman/guest").Start(ctx, "guest.reconfigure_network", trace.WithAttributes(
		attribute.Bool("wait_for_agent", true),
		attribute.Int64("wait_for_agent_ms", opts.WaitForAgent.Milliseconds()),
	))
	defer span.End()

	deadline := time.Now().Add(opts.WaitForAgent)
	start := time.Now()
	attempts := 0
	retryableAttempts := 0
	firstRetryableErrorType := ""
	lastRetryableErrorType := ""
	lastRetryInterval := time.Duration(0)

	for {
		attempts++
		err := reconfigureNetworkOnce(ctx, dialer, opts)
		if err == nil {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			span.SetStatus(otelcodes.Ok, "")
			return nil
		}
		if !isRetryableConnectionError(err) {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			span.RecordError(err)
			span.SetStatus(otelcodes.Error, err.Error())
			return err
		}

		retryableAttempts++
		errType := retryableConnectionErrorType(err)
		if firstRetryableErrorType == "" {
			firstRetryableErrorType = errType
		}
		lastRetryableErrorType = errType
		CloseConn(dialer.Key())

		if time.Now().After(deadline) {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			span.RecordError(err)
			span.SetStatus(otelcodes.Error, err.Error())
			return err
		}

		retryInterval := guestExecRetryInterval(time.Since(start))
		lastRetryInterval = retryInterval
		select {
		case <-ctx.Done():
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			span.RecordError(ctx.Err())
			span.SetStatus(otelcodes.Error, ctx.Err().Error())
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

func reconfigureNetworkOnce(ctx context.Context, dialer hypervisor.VsockDialer, opts ReconfigureNetworkOptions) error {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		return fmt.Errorf("get grpc connection: %w", err)
	}
	client := NewGuestServiceClient(grpcConn)

	_, span := otel.Tracer("hypeman/guest").Start(ctx, "guest.reconfigure_network.rpc")
	_, err = client.ReconfigureNetwork(ctx, &ReconfigureNetworkRequest{
		InterfaceName: opts.InterfaceName,
		Mac:           opts.MAC,
		Ipv4:          opts.IPv4,
		Prefix:        opts.Prefix,
		Gateway:       opts.Gateway,
	})
	finishGuestNetworkStepSpan(span, err)
	if err != nil {
		return fmt.Errorf("reconfigure network rpc: %w", err)
	}
	return nil
}

func finishGuestNetworkStepSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	} else {
		span.SetStatus(otelcodes.Ok, "")
	}
	span.End()
}

// ExecIntoInstance executes command in instance via vsock using gRPC.
// The dialer is a hypervisor-specific VsockDialer that knows how to connect to the guest.
// If WaitForAgent is set, it will retry on connection errors until the timeout.
func ExecIntoInstance(ctx context.Context, dialer hypervisor.VsockDialer, opts ExecOptions) (exit *ExitStatus, err error) {
	// If no wait requested, execute immediately. API-level exec calls already have
	// their own exec.session span; the detailed retry spans are only useful when
	// we are waiting for the guest-agent to become reachable.
	if opts.WaitForAgent == 0 {
		exit, err := execIntoInstanceOnce(ctx, dialer, opts)
		if err != nil && isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return exit, err
	}

	ctx, span := startGuestExecSpan(ctx, opts)
	defer func() {
		finishGuestExecSpan(span, exit, err)
	}()

	deadline := time.Now().Add(opts.WaitForAgent)
	start := time.Now()
	attempts := 0
	retryableAttempts := 0
	firstRetryableErrorType := ""
	lastRetryableErrorType := ""
	lastRetryInterval := time.Duration(0)

	for {
		attempts++
		exit, err := execIntoInstanceOnce(ctx, dialer, opts)

		// Success - return immediately
		if err == nil {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			return exit, err
		}

		// Check if this is a retryable connection error
		if !isRetryableConnectionError(err) {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			return exit, err
		}
		retryableAttempts++
		errType := retryableConnectionErrorType(err)
		if firstRetryableErrorType == "" {
			firstRetryableErrorType = errType
		}
		lastRetryableErrorType = errType
		CloseConn(dialer.Key())

		// Connection error - check if we should retry
		if time.Now().After(deadline) {
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			return nil, err
		}

		retryInterval := guestExecRetryInterval(time.Since(start))
		lastRetryInterval = retryInterval

		// Wait before retrying, but respect context cancellation
		select {
		case <-ctx.Done():
			recordGuestExecWait(span, start, attempts, retryableAttempts, firstRetryableErrorType, lastRetryableErrorType, lastRetryInterval)
			return nil, ctx.Err()
		case <-time.After(retryInterval):
			// Continue to retry
		}
	}
}

// ProbeExec runs a readiness probe. Probes run concurrently with other callers on the
// same guest, so each attempt dials its own connection and closes it. A failed probe
// therefore cannot evict or cancel the pooled connection other callers use. Retryable
// failures are retried until WaitForAgent passes, as in ExecIntoInstance.
func ProbeExec(ctx context.Context, dialer hypervisor.VsockDialer, opts ExecOptions) (*ExitStatus, error) {
	start := time.Now()
	deadline := start.Add(opts.WaitForAgent)
	for {
		exit, err := probeAttempt(ctx, dialer, opts)
		if err == nil || !isRetryableConnectionError(err) || !time.Now().Before(deadline) {
			return exit, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(guestExecRetryInterval(time.Since(start))):
		}
	}
}

func probeAttempt(ctx context.Context, dialer hypervisor.VsockDialer, opts ExecOptions) (*ExitStatus, error) {
	conn, err := dialGuestConn(ctx, dialer)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return execOnConn(ctx, conn, opts)
}

func guestExecRetryInterval(elapsed time.Duration) time.Duration {
	if elapsed < guestExecFastRetryWindow {
		return guestExecFastRetryInterval
	}
	return guestExecSlowRetryInterval
}

func recordGuestExecWait(span trace.Span, start time.Time, attempts, retryableAttempts int, firstRetryableErrorType, lastRetryableErrorType string, lastRetryInterval time.Duration) {
	attrs := []attribute.KeyValue{
		attribute.Int("attempts", attempts),
		attribute.Int("retryable_attempts", retryableAttempts),
		attribute.Int64("wait_elapsed_ms", time.Since(start).Milliseconds()),
	}
	if firstRetryableErrorType != "" {
		attrs = append(attrs, attribute.String("first_retryable_error_type", firstRetryableErrorType))
	}
	if lastRetryableErrorType != "" {
		attrs = append(attrs, attribute.String("last_retryable_error_type", lastRetryableErrorType))
	}
	if lastRetryInterval > 0 {
		attrs = append(attrs, attribute.Int64("last_retry_interval_ms", lastRetryInterval.Milliseconds()))
	}
	span.SetAttributes(attrs...)
}

func startGuestExecSpan(ctx context.Context, opts ExecOptions) (context.Context, trace.Span) {
	return guestTracer().Start(ctx, "guest.exec", trace.WithAttributes(
		attribute.String("command_name", execCommandName(opts.Command)),
		attribute.Bool("tty", opts.TTY),
		attribute.Bool("wait_for_agent", opts.WaitForAgent > 0),
		attribute.Int64("wait_for_agent_ms", opts.WaitForAgent.Milliseconds()),
		attribute.Int("timeout_seconds", int(opts.Timeout)),
		attribute.Int64("retry_fast_interval_ms", guestExecFastRetryInterval.Milliseconds()),
		attribute.Int64("retry_slow_interval_ms", guestExecSlowRetryInterval.Milliseconds()),
		attribute.Int64("retry_fast_window_ms", guestExecFastRetryWindow.Milliseconds()),
	))
}

func guestTracer() trace.Tracer {
	return otel.Tracer("hypeman/guest")
}

func startGuestExecStep(ctx context.Context, opts ExecOptions, name string, attrs ...attribute.KeyValue) (trace.Span, func(error)) {
	if opts.WaitForAgent == 0 {
		return nil, func(error) {}
	}
	_, span := guestTracer().Start(ctx, name, trace.WithAttributes(attrs...))
	return span, func(err error) {
		finishGuestExecStepSpan(span, err)
	}
}

func finishGuestExecStepSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	} else {
		span.SetStatus(otelcodes.Ok, "")
	}
	span.End()
}

func finishGuestExecSpan(span trace.Span, exit *ExitStatus, err error) {
	if exit != nil {
		span.SetAttributes(attribute.Int("exit_code", exit.Code))
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(otelcodes.Error, err.Error())
	} else {
		span.SetStatus(otelcodes.Ok, "")
	}
	span.End()
}

func execCommandName(command []string) string {
	if len(command) == 0 || command[0] == "" {
		return "/bin/sh"
	}
	return filepath.Base(command[0])
}

// isRetryableConnectionError returns true if the error indicates the guest agent
// is not yet ready and we should retry connecting.
func isRetryableConnectionError(err error) bool {
	// Check for vsock dial errors
	var dialErr *AgentVSockDialError
	if errors.As(err, &dialErr) {
		return true
	}

	// Check for gRPC Unavailable errors (agent not yet listening)
	if s, ok := status.FromError(err); ok {
		if s.Code() == codes.Unavailable {
			return true
		}
	}

	return false
}

func retryableConnectionErrorType(err error) string {
	var dialErr *AgentVSockDialError
	if errors.As(err, &dialErr) {
		return "vsock_dial"
	}
	if s, ok := status.FromError(err); ok && s.Code() == codes.Unavailable {
		return "grpc_unavailable"
	}
	return fmt.Sprintf("%T", err)
}

// execIntoInstanceOnce executes command in instance via vsock using gRPC (single attempt).
func execIntoInstanceOnce(ctx context.Context, dialer hypervisor.VsockDialer, opts ExecOptions) (*ExitStatus, error) {
	// Get or create a reusable gRPC connection for this vsock dialer
	_, finishGetConn := startGuestExecStep(ctx, opts, "guest.exec.get_conn")
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	finishGetConn(err)
	if err != nil {
		return nil, fmt.Errorf("get grpc connection: %w", err)
	}
	// Note: Don't close the connection - it's pooled and reused
	return execOnConn(ctx, grpcConn, opts)
}

// execOnConn runs one command over grpcConn and returns its exit status.
func execOnConn(ctx context.Context, grpcConn *grpc.ClientConn, opts ExecOptions) (*ExitStatus, error) {
	start := time.Now()
	var bytesSent int64

	// Create guest client
	client := NewGuestServiceClient(grpcConn)
	_, finishOpenStream := startGuestExecStep(ctx, opts, "guest.exec.open_stream")
	stream, err := client.Exec(ctx)
	finishOpenStream(err)
	if err != nil {
		return nil, fmt.Errorf("start exec stream: %w", err)
	}
	// Ensure stream is properly closed when we're done
	defer stream.CloseSend()

	// Send start request with initial window size
	_, finishSendStart := startGuestExecStep(ctx, opts, "guest.exec.send_start")
	if err := stream.Send(&ExecRequest{
		Request: &ExecRequest_Start{
			Start: &ExecStart{
				Command:        opts.Command,
				Tty:            opts.TTY,
				Env:            opts.Env,
				Cwd:            opts.Cwd,
				TimeoutSeconds: opts.Timeout,
				Rows:           opts.Rows,
				Cols:           opts.Cols,
			},
		},
	}); err != nil {
		finishSendStart(err)
		return nil, fmt.Errorf("send start request: %w", err)
	}
	finishSendStart(nil)

	// Mutex to protect concurrent stream.Send/CloseSend calls (gRPC streams are not thread-safe)
	var streamMu sync.Mutex

	// Handle stdin in background
	if opts.Stdin != nil {
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := opts.Stdin.Read(buf)
				if n > 0 {
					streamMu.Lock()
					stream.Send(&ExecRequest{
						Request: &ExecRequest_Stdin{Stdin: buf[:n]},
					})
					streamMu.Unlock()
					atomic.AddInt64(&bytesSent, int64(n))
				}
				if err != nil {
					streamMu.Lock()
					stream.CloseSend()
					streamMu.Unlock()
					return
				}
			}
		}()
	}

	// Handle resize events in background (if channel provided)
	if opts.ResizeChan != nil {
		go func() {
			for resize := range opts.ResizeChan {
				streamMu.Lock()
				stream.Send(&ExecRequest{
					Request: &ExecRequest_Resize{
						Resize: resize,
					},
				})
				streamMu.Unlock()
			}
		}()
	}

	// Receive responses
	var totalStdout, totalStderr int
	recvSpan, finishRecv := startGuestExecStep(ctx, opts, "guest.exec.recv_until_exit")
	finishReceive := func(err error, exitCode *int) {
		if recvSpan != nil {
			attrs := []attribute.KeyValue{
				attribute.Int("stdout_bytes", totalStdout),
				attribute.Int("stderr_bytes", totalStderr),
				attribute.Int64("bytes_sent", atomic.LoadInt64(&bytesSent)),
			}
			if exitCode != nil {
				attrs = append(attrs, attribute.Int("exit_code", *exitCode))
			}
			recvSpan.SetAttributes(attrs...)
		}
		finishRecv(err)
	}
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			err := fmt.Errorf("stream closed without exit code (stdout=%d, stderr=%d)", totalStdout, totalStderr)
			finishReceive(err, nil)
			return nil, err
		}
		if err != nil {
			err := fmt.Errorf("receive response (stdout=%d, stderr=%d): %w", totalStdout, totalStderr, err)
			finishReceive(err, nil)
			return nil, err
		}

		switch r := resp.Response.(type) {
		case *ExecResponse_Stdout:
			totalStdout += len(r.Stdout)
			if opts.Stdout != nil {
				opts.Stdout.Write(r.Stdout)
			}
		case *ExecResponse_Stderr:
			totalStderr += len(r.Stderr)
			if opts.Stderr != nil {
				opts.Stderr.Write(r.Stderr)
			}
		case *ExecResponse_ExitCode:
			exitCode := int(r.ExitCode)
			// Record metrics
			if GuestMetrics != nil {
				bytesReceived := int64(totalStdout + totalStderr)
				GuestMetrics.RecordExecSession(ctx, start, exitCode, atomic.LoadInt64(&bytesSent), bytesReceived)
			}
			finishReceive(nil, &exitCode)
			return &ExitStatus{Code: exitCode}, nil
		}
	}
}

// CopyToInstanceOptions configures a copy-to-instance operation
type CopyToInstanceOptions struct {
	SrcPath string      // Local source path
	DstPath string      // Destination path in guest
	Mode    fs.FileMode // Optional: override file mode (0 = preserve source)
}

// CopyToInstance copies a file or directory to an instance via vsock.
// The dialer is a hypervisor-specific VsockDialer that knows how to connect to the guest.
func CopyToInstance(ctx context.Context, dialer hypervisor.VsockDialer, opts CopyToInstanceOptions) error {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		return fmt.Errorf("get grpc connection: %w", err)
	}

	client := NewGuestServiceClient(grpcConn)

	// Stat the source
	srcInfo, err := os.Stat(opts.SrcPath)
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}

	if srcInfo.IsDir() {
		return copyDirToInstance(ctx, client, opts.SrcPath, opts.DstPath)
	}
	return copyFileToInstance(ctx, client, opts.SrcPath, opts.DstPath, opts.Mode)
}

// copyFileToInstance copies a single file to the instance
func copyFileToInstance(ctx context.Context, client GuestServiceClient, srcPath, dstPath string, mode fs.FileMode) error {
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}

	if mode == 0 {
		mode = srcInfo.Mode().Perm()
	}

	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer f.Close()

	stream, err := client.CopyToGuest(ctx)
	if err != nil {
		return fmt.Errorf("start copy stream: %w", err)
	}

	// Send start request
	if err := stream.Send(&CopyToGuestRequest{
		Request: &CopyToGuestRequest_Start{
			Start: &CopyToGuestStart{
				Path:  dstPath,
				Mode:  uint32(mode),
				IsDir: false,
				Size:  srcInfo.Size(),
				Mtime: srcInfo.ModTime().Unix(),
			},
		},
	}); err != nil {
		return fmt.Errorf("send start: %w", err)
	}

	// Stream file content
	buf := make([]byte, 32*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if sendErr := stream.Send(&CopyToGuestRequest{
				Request: &CopyToGuestRequest_Data{Data: buf[:n]},
			}); sendErr != nil {
				return fmt.Errorf("send data: %w", sendErr)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read source: %w", err)
		}
	}

	// Send end marker
	if err := stream.Send(&CopyToGuestRequest{
		Request: &CopyToGuestRequest_End{End: &CopyToGuestEnd{}},
	}); err != nil {
		return fmt.Errorf("send end: %w", err)
	}

	// Receive response
	resp, err := stream.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("receive response: %w", err)
	}

	if !resp.Success {
		return fmt.Errorf("copy failed: %s", resp.Error)
	}

	return nil
}

// copyDirToInstance copies a directory recursively to the instance
func copyDirToInstance(ctx context.Context, client GuestServiceClient, srcPath, dstPath string) error {
	srcPath = filepath.Clean(srcPath)

	// First create the destination directory
	stream, err := client.CopyToGuest(ctx)
	if err != nil {
		return fmt.Errorf("start copy stream for dir: %w", err)
	}

	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return fmt.Errorf("stat source dir: %w", err)
	}

	if err := stream.Send(&CopyToGuestRequest{
		Request: &CopyToGuestRequest_Start{
			Start: &CopyToGuestStart{
				Path:  dstPath,
				Mode:  uint32(srcInfo.Mode().Perm()),
				IsDir: true,
				Mtime: srcInfo.ModTime().Unix(),
			},
		},
	}); err != nil {
		return fmt.Errorf("send dir start: %w", err)
	}

	if err := stream.Send(&CopyToGuestRequest{
		Request: &CopyToGuestRequest_End{End: &CopyToGuestEnd{}},
	}); err != nil {
		return fmt.Errorf("send dir end: %w", err)
	}

	resp, err := stream.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("receive dir response: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("create dir failed: %s", resp.Error)
	}

	// Walk and copy contents
	return filepath.WalkDir(srcPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == srcPath {
			return nil // Skip root, already created
		}

		relPath, err := filepath.Rel(srcPath, path)
		if err != nil {
			return fmt.Errorf("get relative path: %w", err)
		}
		targetPath := filepath.Join(dstPath, relPath)

		if d.IsDir() {
			// Create subdirectory
			stream, err := client.CopyToGuest(ctx)
			if err != nil {
				return fmt.Errorf("start copy stream for subdir: %w", err)
			}

			info, err := d.Info()
			if err != nil {
				return fmt.Errorf("get dir info: %w", err)
			}

			if err := stream.Send(&CopyToGuestRequest{
				Request: &CopyToGuestRequest_Start{
					Start: &CopyToGuestStart{
						Path:  targetPath,
						Mode:  uint32(info.Mode().Perm()),
						IsDir: true,
						Mtime: info.ModTime().Unix(),
					},
				},
			}); err != nil {
				return fmt.Errorf("send subdir start: %w", err)
			}

			if err := stream.Send(&CopyToGuestRequest{
				Request: &CopyToGuestRequest_End{End: &CopyToGuestEnd{}},
			}); err != nil {
				return fmt.Errorf("send subdir end: %w", err)
			}

			resp, err := stream.CloseAndRecv()
			if err != nil {
				return fmt.Errorf("receive subdir response: %w", err)
			}
			if !resp.Success {
				return fmt.Errorf("create subdir failed: %s", resp.Error)
			}
			return nil
		}

		// Copy file
		return copyFileToInstance(ctx, client, path, targetPath, 0)
	})
}

// CopyFromInstanceOptions configures a copy-from-instance operation
type CopyFromInstanceOptions struct {
	SrcPath     string // Source path in guest
	DstPath     string // Local destination path
	FollowLinks bool   // Follow symbolic links
}

// FileHandler is called for each file received from the instance
type FileHandler func(header *CopyFromGuestHeader, data io.Reader) error

// CopyFromInstance copies a file or directory from an instance via vsock.
// The dialer is a hypervisor-specific VsockDialer that knows how to connect to the guest.
func CopyFromInstance(ctx context.Context, dialer hypervisor.VsockDialer, opts CopyFromInstanceOptions) error {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		return fmt.Errorf("get grpc connection: %w", err)
	}

	client := NewGuestServiceClient(grpcConn)

	stream, err := client.CopyFromGuest(ctx, &CopyFromGuestRequest{
		Path:        opts.SrcPath,
		FollowLinks: opts.FollowLinks,
	})
	if err != nil {
		return fmt.Errorf("start copy stream: %w", err)
	}

	var currentFile *os.File
	var currentHeader *CopyFromGuestHeader
	var receivedFinal bool

	// Ensure file is closed on error paths
	defer func() {
		if currentFile != nil {
			currentFile.Close()
		}
	}()

	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("receive: %w", err)
		}

		switch r := resp.Response.(type) {
		case *CopyFromGuestResponse_Header:
			// Close previous file if any
			if currentFile != nil {
				currentFile.Close()
				currentFile = nil
			}

			currentHeader = r.Header
			// Use securejoin to prevent path traversal attacks
			targetPath, err := securejoin.SecureJoin(opts.DstPath, r.Header.Path)
			if err != nil {
				return fmt.Errorf("invalid path %s: %w", r.Header.Path, err)
			}

			if r.Header.IsDir {
				if err := os.MkdirAll(targetPath, fs.FileMode(r.Header.Mode)); err != nil {
					return fmt.Errorf("create directory %s: %w", targetPath, err)
				}
			} else if r.Header.IsSymlink {
				// Validate symlink target to prevent path traversal attacks
				// Reject absolute paths
				if filepath.IsAbs(r.Header.LinkTarget) {
					return fmt.Errorf("invalid symlink target (absolute path not allowed): %s", r.Header.LinkTarget)
				}
				// Reject targets that escape the destination directory
				// Resolve the link target relative to the symlink's parent directory
				linkDir := filepath.Dir(targetPath)
				resolvedTarget := filepath.Clean(filepath.Join(linkDir, r.Header.LinkTarget))
				cleanDst := filepath.Clean(opts.DstPath)
				// Check path containment - handle root destination specially
				var contained bool
				if cleanDst == "/" {
					// For root destination, any absolute path that doesn't contain ".." after cleaning is valid
					contained = !strings.Contains(resolvedTarget, "..")
				} else {
					contained = strings.HasPrefix(resolvedTarget, cleanDst+string(filepath.Separator)) || resolvedTarget == cleanDst
				}
				if !contained {
					return fmt.Errorf("invalid symlink target (escapes destination): %s", r.Header.LinkTarget)
				}

				// Create parent directory if needed
				if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
					return fmt.Errorf("create parent dir for symlink: %w", err)
				}
				// Create symlink
				os.Remove(targetPath) // Remove existing if any
				if err := os.Symlink(r.Header.LinkTarget, targetPath); err != nil {
					return fmt.Errorf("create symlink %s: %w", targetPath, err)
				}
			} else {
				// Create parent directory
				if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
					return fmt.Errorf("create parent dir: %w", err)
				}
				// Create file
				f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fs.FileMode(r.Header.Mode))
				if err != nil {
					return fmt.Errorf("create file %s: %w", targetPath, err)
				}
				currentFile = f
			}

		case *CopyFromGuestResponse_Data:
			if currentFile != nil {
				if _, err := currentFile.Write(r.Data); err != nil {
					return fmt.Errorf("write: %w", err)
				}
			}

		case *CopyFromGuestResponse_End:
			if currentFile != nil {
				currentFile.Close()
				currentFile = nil
			}
			// Set modification time for files and directories
			if currentHeader != nil && currentHeader.Mtime > 0 {
				targetPath, err := securejoin.SecureJoin(opts.DstPath, currentHeader.Path)
				if err == nil {
					mtime := time.Unix(currentHeader.Mtime, 0)
					os.Chtimes(targetPath, mtime, mtime)
				}
			}
			currentHeader = nil
			if r.End.Final {
				receivedFinal = true
				return nil
			}

		case *CopyFromGuestResponse_Error:
			return fmt.Errorf("copy error at %s: %s", r.Error.Path, r.Error.Message)
		}
	}

	if !receivedFinal {
		return fmt.Errorf("copy stream ended without completion marker")
	}
	return nil
}

// GetGPUInitStatus reports the guest GPU driver init state observed by the
// guest agent, plus the NVRM failure line when the init failed. The serial
// console is shared with workload output, so this is the host's only trusted
// signal for GPU init health.
func GetGPUInitStatus(ctx context.Context, dialer hypervisor.VsockDialer) (GPUInitState, string, error) {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		if isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return GPUInitState_GPU_INIT_STATE_UNKNOWN, "", fmt.Errorf("get grpc connection: %w", err)
	}

	client := NewGuestServiceClient(grpcConn)
	resp, err := client.GetGPUInitStatus(ctx, &GetGPUInitStatusRequest{})
	if err != nil {
		if isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return GPUInitState_GPU_INIT_STATE_UNKNOWN, "", fmt.Errorf("gpu init status RPC: %w", err)
	}
	return resp.State, resp.FailureMessage, nil
}

// GetAgentInfo asks the agent for its protocol version and capabilities. It dials its
// own connection, as readiness probes do. An agent that predates the RPC is reported
// as protocol 0 with no optional capabilities.
func GetAgentInfo(ctx context.Context, dialer hypervisor.VsockDialer) (*GetAgentInfoResponse, error) {
	conn, err := dialGuestConn(ctx, dialer)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	info, err := NewGuestServiceClient(conn).GetAgentInfo(ctx, &GetAgentInfoRequest{})
	if status.Code(err) == codes.Unimplemented {
		return &GetAgentInfoResponse{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("agent info RPC: %w", err)
	}
	return info, nil
}

// GetStandbyHold reports whether a program in the guest is holding the VM out
// of auto-standby. An agent that predates the hold answers Unimplemented, which
// is returned unchanged in the error chain for the caller to treat as no hold.
func GetStandbyHold(ctx context.Context, dialer hypervisor.VsockDialer) (bool, error) {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		if isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return false, fmt.Errorf("get grpc connection: %w", err)
	}

	resp, err := NewGuestServiceClient(grpcConn).GetStandbyHold(ctx, &GetStandbyHoldRequest{})
	if err != nil {
		if isRetryableConnectionError(err) {
			CloseConn(dialer.Key())
		}
		return false, fmt.Errorf("standby hold RPC: %w", err)
	}
	return resp.Holding, nil
}

// ShutdownInstance sends a shutdown signal to the guest VM's init process (PID 1).
// The guest-agent forwards the signal to init, which forwards it to the entrypoint.
// sig is the signal number to send (0 = SIGTERM default).
func ShutdownInstance(ctx context.Context, dialer hypervisor.VsockDialer, sig int32) error {
	grpcConn, err := GetOrCreateConn(ctx, dialer)
	if err != nil {
		return fmt.Errorf("get grpc connection: %w", err)
	}

	client := NewGuestServiceClient(grpcConn)
	_, err = client.Shutdown(ctx, &ShutdownRequest{
		Signal: sig,
	})
	if err != nil {
		return fmt.Errorf("shutdown RPC: %w", err)
	}

	return nil
}
