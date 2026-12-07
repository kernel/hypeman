# Cross-Server Snapshot Transfer (v1)

This feature lets one Hypeman server push a snapshot to another Hypeman server.
It is async, resumable, and preserves sparse guest files.

## What v1 does

- Push-only transfer model (source-initiated).
- Destination import is metadata+payload only (no auto-restore, no fork side effects).
- Supports `Stopped` snapshots and `Standby` snapshots from Linux Firecracker and Cloud Hypervisor guests.
- Enforces strict standby compatibility checks before transfer starts.
- Supports cancel/resume across process restarts on both source and destination.

## End-to-end flow

1. Source receives `POST /snapshots/{snapshotId}/transfers`.
1. Source performs destination preflight (`/snapshot-import-sessions/preflight`).
1. If preflight fails (conflict/incompatible), request fails immediately and no async job is created.
1. If preflight passes, source creates an async transfer job.
1. Source creates or resumes a destination import session.
1. Source uploads ordered chunks with per-chunk checksum verification.
1. Destination durably records committed chunk indexes.
1. Source can resume by reading destination committed progress and skipping already committed chunks.
1. Source calls destination complete endpoint to finalize import into snapshot storage.

## Moving a standby instance

Start at the source with `POST /instances/{id}/standby-moves`, `{"destination_url":"https://destination.example"}`, and the destination bearer token in `X-Hypeman-Destination-Token`. Poll `GET /instances/{id}/standby-moves/{moveId}` on the source, including after the source instance is gone.

The source pushes an immutable copy of its standby snapshot. The destination publishes that snapshot under the original instance ID in standby without starting a VMM, clears the instance's expiry, and allocates fresh network identity when the instance next wakes. The source removes its instance and temporary move snapshot only after confirmation, and only if the source still has the same standby generation. If the source changed concurrently, the move fails and leaves the source intact; inspect both hosts before retrying. This operation does not coordinate placement or fence guest operations on either host.

The destination must have the same immutable base image, kernel, and a compatible hypervisor. For non-jailed Firecracker, use the same data-root path on both hosts, or equal-length roots for in-place path rewriting. Attached devices and volumes are not supported. Imported standby snapshots do not expire.

## Resumability and idempotency

- Source transfer jobs are persisted on disk and resumed on startup.
- Destination import sessions are persisted on disk and survive restart.
- Chunk uploads are idempotent by chunk index + checksum.
- Out-of-order chunk writes are rejected to keep deterministic assembly.
- Resume works even if either side restarts mid-transfer.

## Sparse-file preservation

- Source builds a deterministic manifest of guest tree entries and sparse extents.
- Payload contains only data extents; holes are represented implicitly by offsets.
- Destination reconstructs files by truncating to final size and writing only data extents.
- Result preserves sparse holes instead of inflating to dense files.

## Compatibility and conflict policy

- Preflight is required before job acceptance.
- Destination rejects incompatible `Standby` snapshots when standby-critical metadata does not match.
- Destination rejects conflicting snapshot/session state.
- Source snapshot identity is preserved for transfer intent; conflicts fail fast instead of auto-overwrite.

## Base image identity and dedupe

- The transferred snapshot payload contains memory/device/overlay state, but the destination still needs the same immutable base image digest and kernel assets referenced by standby restore metadata.
- v1 contract: prewarm destination with the same image digest(s) and kernel version(s) before cross-server standby restore.
- This is intentionally deduplicated: image storage is content-addressed by digest under `images/<repository>/<digest>/...`, so many snapshots can reuse one extracted base image without duplicate storage.
- Operationally, pull/import each required digest once on destination, then transfer any number of snapshots that reference it.

## Cancellation behavior

- Source cancel marks the transfer cancelled and stops worker progress.
- Source best-effort calls destination cancel endpoint.
- Destination cancel removes partial data and marks session cancelled.

## Security and auth contract

- The destination must be a trusted HTTPS endpoint with a certificate the source trusts. Plain HTTP and redirects are rejected.
- Caller provides a destination token per start request. A move requires snapshot read/write and instance write permissions on the destination, plus instance delete permission on the source.
- Source uses this token as `Authorization: Bearer ...` for destination session calls.
- Tokens are not returned in API responses and should not be logged.
- For auto-resume, source persists the destination token with restrictive file permissions.

## Concurrency

- Source transfer workers are bounded by `snapshot_transfer.max_concurrent` (default `2`).
- Jobs beyond that limit queue until workers are available.

## Integration test

On a Linux KVM test host with networking and `clsact` support, run `make build-linux`, then run as root in an isolated test environment:

```sh
HYPEMAN_MOVE_TEST_BINARY="$PWD/bin/hypeman" go test -tags containers_image_openpgp ./integration -run '^TestCrossHostStandbyMove$' -v -count=1 -timeout 8m
```

The test uses two server processes, separate data directories and guest networks, and HTTPS for the transfer. To run without registry or kernel download access, set `HYPEMAN_MOVE_TEST_FIXTURES` to a scratch data root containing `docker.io/library/alpine:latest` and the matching system kernels and initrd.
