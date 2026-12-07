# Cross-host snapshot transfer

The caller selects both hosts and directs each step. Hypeman transfers bytes and operates on local snapshots and instances; it does not change placement or delete a source on transfer success.

## Standby copy protocol

1. On the source, `POST /instances/{id}/standby-copy`. This exports a standby snapshot without waking the guest. Keep the returned `{instance_id, generation, host, ip}`. The source `generation` also identifies the export snapshot. It identifies a local copy, not a control-plane placement generation.
2. On the source, `POST /snapshots/{generation}/transfers` with `{"destination_url":"https://destination.example"}` and `X-Hypeman-Destination-Token`. Poll `GET /snapshot-transfers/{id}`. The transfer performs preflight, opens or resumes a destination import session, and pushes sparse, checksummed chunks. `completed` means all chunks arrived, not that the snapshot was materialized or loaded.
3. On the destination, `POST /snapshot-import-sessions/{destination_session_id}/prepare-paused`. It returns `202` without waiting for disk assembly or VMM load. Poll `GET /snapshot-import-sessions/{id}` for `prepared` or `failed`. `prepared_copy` identifies the destination copy and its reserved IP. The VM has passed hypervisor load, is paused under its original ID, and has no expiry. No guest execution is resumed by the import. An archive-only import uses `POST /snapshot-import-sessions/{id}/complete` instead and polls for `completed`.
4. Verify the destination instance is still `Paused` at the returned IP before committing placement. The caller must serialize the move with wakes and other lifecycle operations, prepare any required external egress policy, and explicitly resume on the destination with `POST /instances/{id}/restore`. Restore reconfigures the guest network for the destination IP.
5. After committing placement, explicitly send `DELETE /instances/{id}/standby-copy?generation=…&host=…&ip=…` to the source with its original guard. A mismatch leaves the local instance intact. The same endpoint can discard a prepared destination before it is resumed, using the destination guard. Export and import snapshots stay in their local stores; delete them separately when no longer needed.

## Retry and security

- HTTPS with a trusted certificate is required for the direct push. Plain HTTP and redirects are rejected. Use short-lived, host-scoped credentials issued by the caller. The push only needs destination snapshot read/write permissions; keep destination instance write (prepare/restore) and source instance delete credentials out of the transport.
- The source persists the temporary destination token in a restricted file for restart recovery and clears it when the transfer ends. If it expires, start a new transfer with fresh credentials. The destination session reuses its committed chunks. Neither API returns the token.
- Import jobs and committed chunks survive a daemon restart. While a request is queued or running, repeat the same request or poll the session ID. A failed preparation after materialization can be retried without resending bytes. Session completion is a record of the job outcome, not a liveness check on the prepared guest.
- Linux CPU Firecracker and Cloud Hypervisor standby snapshots require a compatible destination hypervisor, kernel and base image. Preflight checks version metadata; the paused load is the actual compatibility check. Firecracker path rewriting requires compatible data-root paths. Attached devices and volumes are not supported. Networked guests require the guest agent to adopt the destination address after resume.

## Integration test

On an isolated Linux KVM test host with networking and `clsact` support, run `make build-linux`, then run as root:

```sh
HYPEMAN_MOVE_TEST_BINARY="$PWD/bin/hypeman" go test -tags containers_image_openpgp ./integration -run '^TestCrossHostStandbyMove$' -v -count=1 -timeout 8m
```

The test uses two server processes with separate data directories and guest networks, plus HTTPS for transfer. To run without registry or kernel download access, set `HYPEMAN_MOVE_TEST_FIXTURES` to a scratch data root containing `docker.io/library/alpine:latest`, matching kernels, and an initrd.
