# Standby Transfer

Moves a Firecracker instance in `Standby` from one Hypeman host to another. The
target pulls the snapshot from the source over a mutually authenticated peering
listener, verifies it, and publishes a standby instance with the same ID. The
source is never changed or deleted; the caller deletes it once the target owns
the guest.

This package defines the archive format. The export and import live in
`lib/instances` (`standby_export.go`, `standby_import*.go`), the peer TLS setup in
`lib/peertls`, and the HTTP handlers in `cmd/api/api/standby_{export,import}.go`.

## Flow

```
caller                         target                              source
  | mint a short-lived token with instance:export on the source        |
  | POST /instances/import --->|                                      |
  |<--- 202 {state: running}   | GET /instances/{id}/export (mTLS) -->|
  |                            |<--- manifest, metadata, files, sums -|
  | GET /instances/{id}/import?wait=30s                                |
  |<--- {state: succeeded, instance}                                   |
  | DELETE /instances/{id} on the source ----------------------------->|
```

## Peering

Both hosts need a `peering` section:

| Key | Meaning |
|---|---|
| `listen_address` | Private or loopback address for the peering listener. Unset means no listener and no exports. |
| `cert_file`, `key_file` | This host's certificate, used as server and as client. |
| `ca_file` | CA that signs every peer's certificate. |
| `peers` | Name patterns (`*.example.com`) a peer certificate must match. A target only pulls from a `source_url` host that matches. |

The export route is served only on the peering listener; the main API answers it
with 404. The listener speaks HTTP/1.1, which moves multi-GiB bodies faster than
HTTP/2. If it cannot bind, or the certificate, key or CA cannot be loaded, startup
logs an error and the main API keeps serving without peering: no exports are
served, and with unloadable credentials every import is refused with 400.

## Export (source)

`GET /instances/{id}/export` needs a token with the explicit `instance:export`
scope, which `*` and legacy tokens do not grant. Each export is written to the
audit log with the peer certificate's subject.

- Only Firecracker instances in `Standby` without volumes, devices or GPUs export.
- A host runs at most 2 exports at once; more get 503.
- Reads of the instance continue during an export. Writes get 409. Wake, delete and
  snapshot restore cancel the export instead of waiting. Background jobs skip the
  instance.
- An export that moves no data for 5 minutes ends: 504 before streaming starts,
  a truncated body after.
- Compressed snapshot memory is decompressed into a file in the guest's directory
  that is unlinked when created, so it is freed when the export ends. The snapshot's
  compression state is left as it was.
- Shutdown closes the peering listener first, which cancels running exports.

## Archive format

A zstd-compressed tar stream, `application/zstd`. Entries are in a fixed order:
`manifest.json` (versions, CPU, platform, resources, and the size, allocated bytes
and hole layout of each file), `metadata.json`, the Firecracker config and state,
`config.ext4`, `overlay.raw`, the memory file, then `checksums.json` with a
SHA-256 per file. Metadata comes first, so the target can refuse an incompatible
instance before disks or memory arrive. Sparse files keep their holes, aligned
to 4 KiB blocks. The source sends the `X-Hypeman-Export-Status: complete` trailer
only after a clean finish; any other ending reads as an interrupted transfer.

## Import (target)

| Request | Result |
|---|---|
| `POST /instances/import` `{id, import_id, source_url, source_bearer_token}` | 202 and a running import. 400 for a bad request or an untrusted source host, 409 if the instance exists or another import of the ID runs. |
| `GET /instances/{id}/import?wait=30s` | The ID's latest import, after waiting up to `wait` (max 50s) for it to finish. 404 if none. |
| `DELETE /instances/{id}/import` | Cancels a running import and returns its final status. |

Repeating the latest `import_id` for an ID returns that import, whatever its
state, without starting another. To retry a failure, post a new `import_id`. The
instance appears only when the import succeeds, already in `Standby`; there is no
importing state.

The status is kept in `<data_dir>/imports/<id>.json` until the instance is
deleted, or for 24 hours after the import finishes; a sweep runs at startup and
hourly. After that, a succeeded import is still reported from the instance,
without times or `transfer_bytes`, until the instance first wakes. A failed import reports `error: {code, message, retryable}`:

| Code | Retryable | Cause |
|---|---|---|
| `canceled` | yes | `DELETE` on the import |
| `interrupted` | yes | Hypeman shut down or restarted during the import, or could not record its result |
| `transfer_stalled` | yes | No data from the source for 5 minutes |
| `source_interrupted` | yes | The export ended early: canceled by a wake, a dropped connection, or an export error |
| `source_unavailable` | yes | The source refused: not in standby, export limit, unreachable |
| `image_pulling` | yes | The target was still pulling the source's image; it keeps pulling in the background |
| `insufficient_storage` | yes | Not enough disk for the archive plus 2 GiB |
| `conflict` | no | The ID or name was taken during the import |
| `invalid_request` | no | The request was refused after it started |
| `dependency_failed` | no | The target lacks the kernel, initrd or digest-pinned image |
| `incompatible_snapshot` | no | Firecracker version, CPU, platform, volumes or an invalid archive |
| `internal_error` | no | Anything else; details are in the target's log |

The import job:

1. Pulls the export with the source token, and refuses anything other than a
   matching peer.
2. Preflights the metadata. The target must support the source's Firecracker
   version and jailer setting, and match its OS and architecture. The CPU model
   must match unless `instances.standby_import_allow_cpu_mismatch` is set. The
   image, kernel and initrd must exist on the target, and the disk must have room.
3. Reserves disk, but no CPU or memory: a standby instance uses neither until it
   wakes.
4. Extracts into `<data_dir>/imports/<id>-*`, checks every checksum and the
   trailer, and rebases the Firecracker paths onto the target's data directory.
5. Takes a new IP and MAC, and renames the stage into `guests/<id>`. Name checks
   and the network reservation happen in the same critical section as forks, so a
   name cannot be taken twice.
6. On the first wake, the guest gets the target's network configuration
   (`pending_network_reconfigure`).

Shutdown cancels running imports; each records `interrupted`. Startup removes
stages left by a crash. It marks imports that were running as `interrupted`, or
as `succeeded` when the instance had already been published.

## Not supported

Volumes, PCI devices and GPUs, egress mediation and credential brokering,
hypervisors other than Firecracker, and moves between CPU architectures.
