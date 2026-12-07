package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/kernel/hypeman/lib/oapi"
)

func TestStartSnapshotTransferBodyRequired(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.StartSnapshotTransfer(context.Background(), oapi.StartSnapshotTransferRequestObject{
		SnapshotId: "snap-1",
		Params: oapi.StartSnapshotTransferParams{
			XHypemanDestinationToken: "token",
		},
	})
	if err != nil {
		t.Fatalf("StartSnapshotTransfer returned error: %v", err)
	}
	if _, ok := resp.(oapi.StartSnapshotTransfer400JSONResponse); !ok {
		t.Fatalf("expected 400 response, got %T", resp)
	}
}

func TestStartSnapshotTransferRejectsHTTP(t *testing.T) {
	svc := newTestService(t)
	resp, err := svc.StartSnapshotTransfer(context.Background(), oapi.StartSnapshotTransferRequestObject{
		SnapshotId: "snap-1",
		Params: oapi.StartSnapshotTransferParams{
			XHypemanDestinationToken: "token",
		},
		Body: &oapi.StartSnapshotTransferRequest{
			DestinationUrl: "http://127.0.0.1:1234",
		},
	})
	if err != nil {
		t.Fatalf("StartSnapshotTransfer returned error: %v", err)
	}
	if _, ok := resp.(oapi.StartSnapshotTransfer400JSONResponse); !ok {
		t.Fatalf("expected 400 response, got %T", resp)
	}
}

func TestSnapshotImportSessionEndpoints(t *testing.T) {
	svc := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := svc.SnapshotTransfer.Start(ctx); err != nil {
		t.Fatal(err)
	}

	chunk0 := []byte("aaaa")
	chunk1 := []byte("bbbb")
	createReq := oapi.CreateSnapshotImportSessionRequestObject{
		Body: &oapi.SnapshotImportSessionCreateRequest{
			Snapshot: oapi.SnapshotDescriptor{
				SourceSnapshotId:   "src-api",
				SourceInstanceId:   "inst-api",
				SourceInstanceName: "inst-api",
				Kind:               oapi.SnapshotKindStopped,
				SourceHypervisor:   oapi.SnapshotDescriptorSourceHypervisorCloudHypervisor,
				CreatedAt:          time.Now(),
				SizeBytes:          int64(len(chunk0) + len(chunk1)),
				Compat: oapi.SourceSnapshotCompat{
					Hypervisor:   oapi.SourceSnapshotCompatHypervisorCloudHypervisor,
					PlatformOs:   "linux",
					PlatformArch: "amd64",
				},
			},
			Manifest: oapi.SnapshotImportManifest{
				Version:   1,
				ChunkSize: 4,
				DataSize:  int64(len(chunk0) + len(chunk1)),
				Chunks: []oapi.SnapshotChunkDescriptor{
					{Index: 0, Offset: 0, Size: int64(len(chunk0)), Sha256: sha256Hex(chunk0)},
					{Index: 1, Offset: int64(len(chunk0)), Size: int64(len(chunk1)), Sha256: sha256Hex(chunk1)},
				},
				Entries: []oapi.SnapshotImportManifestEntry{},
			},
			StoredMetadata: map[string]interface{}{
				"KernelVersion": "k1",
			},
		},
	}

	createResp, err := svc.CreateSnapshotImportSession(context.Background(), createReq)
	if err != nil {
		t.Fatalf("CreateSnapshotImportSession returned error: %v", err)
	}
	created, ok := createResp.(oapi.CreateSnapshotImportSession201JSONResponse)
	if !ok {
		t.Fatalf("expected 201 create response, got %T", createResp)
	}

	uploadResp, err := svc.UploadSnapshotImportChunk(context.Background(), oapi.UploadSnapshotImportChunkRequestObject{
		SessionId:  created.Id,
		ChunkIndex: 1,
		Body:       strings.NewReader(string(chunk1)),
	})
	if err != nil {
		t.Fatalf("UploadSnapshotImportChunk returned error: %v", err)
	}
	if _, ok := uploadResp.(oapi.UploadSnapshotImportChunk409JSONResponse); !ok {
		t.Fatalf("expected 409 for out-of-order chunk upload, got %T", uploadResp)
	}

	for i, chunk := range [][]byte{chunk0, chunk1} {
		uploadResp, err := svc.UploadSnapshotImportChunk(context.Background(), oapi.UploadSnapshotImportChunkRequestObject{
			SessionId:  created.Id,
			ChunkIndex: i,
			Body:       strings.NewReader(string(chunk)),
		})
		if err != nil {
			t.Fatalf("UploadSnapshotImportChunk(%d) returned error: %v", i, err)
		}
		if _, ok := uploadResp.(oapi.UploadSnapshotImportChunk204Response); !ok {
			t.Fatalf("expected 204 for chunk %d, got %T", i, uploadResp)
		}
	}

	completeResp, err := svc.CompleteSnapshotImportSession(context.Background(), oapi.CompleteSnapshotImportSessionRequestObject{
		SessionId: created.Id,
	})
	if err != nil {
		t.Fatalf("CompleteSnapshotImportSession returned error: %v", err)
	}
	if _, ok := completeResp.(oapi.CompleteSnapshotImportSession202JSONResponse); !ok {
		t.Fatalf("expected 202 complete response, got %T", completeResp)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
