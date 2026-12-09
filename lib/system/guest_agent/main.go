package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	pb "github.com/kernel/hypeman/lib/guest"
	"google.golang.org/grpc"
)

const (
	readySentinelPrefix = "HYPEMAN-AGENT-READY"
	readyFDEnv          = "HYPEMAN_AGENT_READY_FD"
)

// guestServer implements the gRPC GuestService
type guestServer struct {
	pb.UnimplementedGuestServiceServer
	gpuReporter *gpuInitReporter
	// execLifecycle selects the macOS exec path: client disconnect cancels the command,
	// cancellation kills its process group, and output drains are bounded.
	execLifecycle bool
	// drainGrace bounds how long a cancelled exec may take to finish; zero means defaultDrainGrace.
	drainGrace time.Duration
	// standbyHold reads the guest's standby hold file; nil reports no hold.
	standbyHold *standbyHold
}

func main() {
	go deliverInstanceEnv()

	// Listen on vsock port 2222 with retries
	var l net.Listener
	var err error

	for i := 0; i < 10; i++ {
		l, err = listenVsock(2222)
		if err == nil {
			break
		}
		log.Printf("[guest-agent] vsock listen attempt %d/10 failed: %v (retrying in 1s)", i+1, err)
		time.Sleep(1 * time.Second)
	}

	if err != nil {
		log.Fatalf("[guest-agent] failed to listen on vsock port 2222 after retries: %v", err)
	}
	defer l.Close()

	log.Println("[guest-agent] listening on vsock port 2222")
	log.Printf("[guest-agent] %s ts=%s", readySentinelPrefix, time.Now().UTC().Format(time.RFC3339Nano))
	if err := signalReadyFD(); err != nil {
		log.Printf("[guest-agent] warning: failed to signal readiness fd: %v", err)
	}
	if err := writeReadyFile(); err != nil {
		log.Printf("[guest-agent] warning: failed to write readiness file: %v", err)
	}

	startClockKeeper()

	var reporter *gpuInitReporter
	if hasNVIDIADevice() {
		reporter = &gpuInitReporter{}
		go watchGPUInitFailure(reporter)
		go probeGPUInit(reporter)
	}

	// Create gRPC server
	grpcServer := grpc.NewServer()
	pb.RegisterGuestServiceServer(grpcServer, &guestServer{
		gpuReporter:   reporter,
		execLifecycle: runtime.GOOS == "darwin",
		standbyHold:   newStandbyHold(standbyHoldPath),
	})

	// Serve gRPC over vsock
	if err := grpcServer.Serve(l); err != nil {
		log.Fatalf("[guest-agent] gRPC server failed: %v", err)
	}
}

func writeReadyFile() error {
	path := os.Getenv("HYPEMAN_AGENT_READY_FILE")
	if path == "" {
		path = defaultReadyFilePath
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0644)
}

func signalReadyFD() error {
	rawFD := os.Getenv(readyFDEnv)
	if rawFD == "" {
		return nil
	}

	fd, err := strconv.Atoi(rawFD)
	if err != nil {
		return fmt.Errorf("parse %s: %w", readyFDEnv, err)
	}
	if fd < 0 {
		return fmt.Errorf("invalid %s=%d", readyFDEnv, fd)
	}

	f := os.NewFile(uintptr(fd), "guest-agent-ready-fd")
	if f == nil {
		return fmt.Errorf("open readiness fd %d", fd)
	}
	defer f.Close()

	if _, err := f.Write([]byte{1}); err != nil {
		return fmt.Errorf("write readiness byte: %w", err)
	}
	return nil
}
