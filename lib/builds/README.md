# Build System

The build system provides source-to-image builds inside ephemeral Cloud Hypervisor microVMs, enabling secure multi-tenant isolation with rootless BuildKit.

## Architecture

```
┌─────────────────────────────────────────────────────────────────┐
│                         Hypeman API                              │
│  POST /builds  →  BuildManager  →  BuildQueue                   │
│                        │                                         │
│              Start() → VsockHandler (port 5001)                 │
└─────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────┐
│                     Builder MicroVM                              │
│  ┌─────────────────────────────────────────────────────────────┐│
│  │  Volumes Mounted:                                            ││
│  │  - /src (source code, read-write)                           ││
│  │  - /config/build.json (build configuration, read-only)      ││
│  ├─────────────────────────────────────────────────────────────┤│
│  │  Builder Agent                                               ││
│  │  ┌─────────────┐  ┌──────────────┐  ┌────────────────────┐  ││
│  │  │ Load Config │→ │ Read User's  │→ │ Run BuildKit       │  ││
│  │  │ /config/    │  │ Dockerfile   │  │ (buildctl)         │  ││
│  │  └─────────────┘  └──────────────┘  └────────────────────┘  ││
│  │                                              │               ││
│  │                                              ▼               ││
│  │                                     Push to Registry         ││
│  │                                     (registry grant)         ││
│  └─────────────────────────────────────────────────────────────┘│
└─────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────┐
│                       OCI Registry                               │
│              {REGISTRY_URL}/builds/{build-id}                    │
│              (default: 10.102.0.1:8083 from VM)                 │
└─────────────────────────────────────────────────────────────────┘
```

## Components

### Core Types (`types.go`)

| Type | Description |
|------|-------------|
| `Build` | Build job status and metadata |
| `CreateBuildRequest` | API request to create a build |
| `BuildConfig` | Configuration passed to builder VM |
| `BuildResult` | Result returned by builder agent |
| `BuildProvenance` | Audit trail for reproducibility |
| `BuildPolicy` | Resource limits and network policy |

### Build Queue (`queue.go`)

In-memory queue with configurable concurrency:

```go
queue := NewBuildQueue(maxConcurrent)
position := queue.Enqueue(buildID, request, startFunc)
queue.Cancel(buildID)
queue.GetPosition(buildID)
```

**Recovery**: On startup, `listPendingBuilds()` scans disk metadata for incomplete builds and re-enqueues them in FIFO order.

### Storage (`storage.go`)

Builds are persisted to `$DATA_DIR/builds/{id}/`:

```
builds/
└── {build-id}/
    ├── metadata.json    # Build status, provenance
    ├── config.json      # Config for builder VM
    ├── source/
    │   └── source.tar.gz
    └── logs/
        └── build.log
```

The source can carry build secrets, so it is readable only by hypeman and is deleted as soon as the build finishes. A background GC also deletes finished builds' sources, and removes the whole build directory once the build has been finished for `build.retention` (default `2h`; collection may lag by up to 10 minutes). Retention uses the completion timestamp, falling back to metadata file modification time for older records without one. Queued and running builds are never collected, so startup recovery can re-run them.

### Build Manager (`manager.go`)

Orchestrates the build lifecycle:

1. Validate request and store source
2. Write build config to disk
3. Enqueue build job
4. Create source volume from archive
5. Create config volume with `build.json`
6. Create builder VM with both volumes attached
7. Wait for build completion
8. Update metadata and cleanup

**Important**: The `Start()` method must be called to start the vsock handler for builder communication.

### Cache System (`cache.go`)

Registry-based caching with tenant isolation:

```
{registry}/cache/{tenant_scope}/{runtime}/{lockfile_hash}
```

```go
gen := NewCacheKeyGenerator("localhost:4973")
key, _ := gen.GenerateCacheKey("my-tenant", "myapp", lockfileHashes)
// key.ImportCacheArg() → "type=registry,ref=localhost:4973/cache/my-tenant/myapp/abc123"
// key.ExportCacheArg() → "type=registry,ref=localhost:4973/cache/my-tenant/myapp/abc123,mode=max"
```

### Registry grants (`lib/registrytoken`)

The build manager and registry handlers share an in-memory grant store. A queued job has no grant. At dispatch the manager puts a random, opaque credential in `registry_token` on the guest config disk, not in the retained job config. The local registry checks the grant on each request. It expires after the build timeout (minimum 30 minutes), and is revoked when the builder exits or the build is cancelled. The base-image mirror gets a separate push grant for the duration of mirroring, capped at 10 minutes.

Restarting the server invalidates all grants. Before re-queueing an interrupted job, recovery removes its previous builder instance and temporary source and config volumes. If cleanup fails or the job needed borrowed upstream credentials, the job fails instead.

### Metrics (`metrics.go`)

OpenTelemetry metrics for monitoring:

| Metric | Type | Description |
|--------|------|-------------|
| `hypeman_build_duration_seconds` | Histogram | Build duration |
| `hypeman_builds_total` | Counter | Total builds by status/runtime |
| `hypeman_build_queue_length` | Gauge | Pending builds in queue |
| `hypeman_builds_active` | Gauge | Currently running builds |

### Builder Agent (`builder_agent/main.go`)

Guest binary that runs inside builder VMs:

1. Reads config from `/config/build.json`
2. Fetches secrets from host via vsock (if any)
3. Uses user-provided Dockerfile (from source or config)
4. Runs `buildctl-daemonless.sh` with cache and insecure registry flags
5. Computes provenance (lockfile hashes, source hash)
6. Reports result back via vsock

**Note**: The agent requires a Dockerfile to be provided. It can be included in the source tarball or passed via the `dockerfile` config parameter.

**Key Details**:
- Config path: `/config/build.json`
- Source path: `/src`
- Uses `registry.insecure=true` for HTTP registries
- Inherits `BUILDKITD_FLAGS` from environment

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `POST` | `/builds` | Submit build (multipart form) |
| `GET` | `/builds` | List all builds |
| `GET` | `/builds/{id}` | Get build details |
| `DELETE` | `/builds/{id}` | Cancel build |
| `GET` | `/builds/{id}/logs` | Stream logs (SSE) |

### Submit Build Example

```bash
# Option 1: Dockerfile in source tarball
curl -X POST http://localhost:8083/builds \
  -H "Authorization: Bearer $TOKEN" \
  -F "source=@source.tar.gz" \
  -F "cache_scope=tenant-123" \
  -F "timeout_seconds=300"

# Option 2: Dockerfile as parameter
curl -X POST http://localhost:8083/builds \
  -H "Authorization: Bearer $TOKEN" \
  -F "source=@source.tar.gz" \
  -F "dockerfile=FROM node:20-alpine
WORKDIR /app
COPY . .
RUN npm ci
CMD [\"node\", \"index.js\"]" \
  -F "cache_scope=tenant-123"
```

### Response

```json
{
  "id": "abc123",
  "status": "queued",
  "created_at": "2025-01-15T10:00:00Z"
}
```

## Configuration

| Environment Variable | Default | Description |
|---------------------|---------|-------------|
| `MAX_CONCURRENT_SOURCE_BUILDS` | `2` | Max parallel builds |
| `BUILDER_IMAGE` | `hypeman/builder:latest` | Builder VM image |
| `REGISTRY_URL` | `localhost:4973` | Registry for built images |
| `BUILD_TIMEOUT` | `600` | Default timeout (seconds) |

### Registry URL Configuration

The `REGISTRY_URL` must be accessible from inside builder VMs. Since `localhost` in the VM refers to the VM itself, you need to use the host's gateway IP:

```bash
# In .env
REGISTRY_URL=10.102.0.1:8083  # Gateway IP accessible from VM network
```

### Registry Authentication

The builder uses Docker Basic or Bearer authentication. Its grant allows pushes to `builds/{build_id}` and the requested tenant cache, and pulls from base-image repositories and the requested global cache. Admin builds can push to the requested global cache instead of the tenant cache. The server handles any final re-tagging.

### Borrowed upstream credentials

`POST /builds` accepts an optional `registry_credentials` multipart string:
a JSON object keyed by exact registry host, with `username`, `password`, and
optional RFC3339 `expires_at`. This supports private `FROM` images without
installing a shared upstream credential on the host.

```json
{"registry.example":{"username":"AWS","password":"<temporary-token>","expires_at":"2030-01-01T12:00:00Z"}}
```

Submit the JSON from a protected file rather than exposing the token in process arguments:

```sh
curl -H "Authorization: Bearer $HYPEMAN_TOKEN" \
  -F "source=@source.tar.gz" \
  -F "registry_credentials=<$REGISTRY_CREDENTIALS_FILE" \
  "$HYPEMAN_URL/builds"
```

- Use pull-only credentials limited to the needed repositories. The registry/IAM
  policy grants permissions; this field does not narrow the token itself.
- The API accepts at most 16 registry hosts and 64 KiB of JSON. Schemes, paths,
  duplicate normalized hosts, local-output-registry overrides, CR/LF in
  credentials, and expired credentials are rejected. Only username/password
  authentication is supported for builds; do not pass `registry_token`.
- Hypeman keeps these credentials in memory, not metadata or the config disk.
  They are sent only to that build's VM over vsock. The guest adds them beside
  local-registry auth in its existing mode-0600 Docker config files, outside
  the source context and persistent BuildKit cache, and deletes them afterward.
- Credentialed builds skip host base-image prefetching and the guest's Docker Hub
  mirror, preventing private bases from entering the shared host mirror.
- Borrowing is bounded to **30 minutes from submission**, including queue time,
  or the earliest caller expiry. Active builds are bounded by the same deadline.
  Completion/cancellation/expiry releases host references. This does not revoke
  the token at the upstream registry.
- There is no refresh or durable replay. After a restart, credentialed builds fail
  and their old builder VM is deleted; resubmit with fresh credentials.
- Rebuild and deploy the generic builder image before enabling callers.
  Older builders are rejected rather than accepting a credentialed build silently.
  CLI/SDK caller wiring is a separate change; no new CLI flags exist yet.

Omitting the field (or sending `{}`) preserves existing behavior.

## Build Status Flow

```
queued → building → pushing → ready
                 ↘         ↗
                   failed
                      ↑
                  cancelled
```

## Security Model

1. **Isolation**: Each build runs in a fresh microVM (Cloud Hypervisor)
2. **Rootless**: BuildKit runs without root privileges
3. **Network Control**: `network_mode: isolated` or `egress` with optional domain allowlist
4. **Secret Handling**: Secrets fetched via vsock, never written to disk in guest
5. **Cache Isolation**: Per-tenant cache scopes prevent cross-tenant cache poisoning
6. **Registry Auth**: Short-lived grants scoped to specific repositories (builds/{id}, cache/{scope})

## Builder Images

The generic builder image is in `images/generic/`:

- `generic/Dockerfile` - Minimal Alpine + BuildKit + agent (runtime-agnostic)

The generic builder does not include any runtime (Node.js, Python, etc.). Users provide their own Dockerfile which specifies the runtime. BuildKit pulls the runtime as part of the build process.

### Required Components

Builder images must include:

| Component | Source | Purpose |
|-----------|--------|---------|
| `buildctl` | `moby/buildkit:rootless` | BuildKit CLI |
| `buildctl-daemonless.sh` | `moby/buildkit:rootless` | Daemonless wrapper |
| `buildkitd` | `moby/buildkit:rootless` | BuildKit daemon |
| `buildkit-runc` | `moby/buildkit:rootless` | Container runtime (as `/usr/bin/runc`) |
| `builder-agent` | Built from `builder_agent/main.go` | Hypeman agent |
| `fuse-overlayfs` | apk/apt | Overlay filesystem support |

### Build and Push

The **Publish builder image** workflow publishes changes to this builder on
`main`, or can be dispatched manually. It uses the existing AWS OIDC asset
publisher identity and pushes `kernel/builder-generic:git-<full commit SHA>` to
ECR. Reruns reuse an existing version; the job summary prints its digest for
the infra image pin. Publishing does not deploy hosts.

The ECR publishing grant must be applied before this workflow runs. After the
first publication, pin the reported digest in infra and use the existing
Hypeman deployment workflow for staging and production.

For local/custom builds, see [`images/README.md`](./images/README.md).

```bash
# Build and push the builder image (must use OCI mediatypes)
docker buildx build \
  --platform linux/amd64 \
  --output type=image,oci-mediatypes=true,push=true \
  --tag yourregistry/builder:latest \
  -f lib/builds/images/generic/Dockerfile \
  .
```

### Environment Variables

The builder image should set:

```dockerfile
# Empty or minimal flags - cgroups are mounted in microVM
ENV BUILDKITD_FLAGS=""
ENV HOME=/home/builder
ENV XDG_RUNTIME_DIR=/home/builder/.local/share
```

## MicroVM Requirements

Builder VMs require specific kernel and init script features:

### Cgroups

The init script mounts cgroups for BuildKit/runc:

```bash
# Cgroup v2 (preferred)
mount -t cgroup2 none /sys/fs/cgroup

# Or cgroup v1 fallback
mount -t tmpfs cgroup /sys/fs/cgroup
for ctrl in cpu cpuacct memory devices freezer blkio pids; do
  mkdir -p /sys/fs/cgroup/$ctrl
  mount -t cgroup -o $ctrl cgroup /sys/fs/cgroup/$ctrl
done
```

### Volume Mounts

Two volumes are attached to builder VMs:

1. **Source volume** (`/src`, read-write): Contains extracted source tarball
2. **Config volume** (`/config`, read-only): Contains `build.json`

The source is mounted read-write so the generated Dockerfile can be written.

## Provenance

Each build records provenance for reproducibility:

```json
{
  "base_image_digest": "sha256:abc123...",
  "source_hash": "sha256:def456...",
  "lockfile_hashes": {
    "package-lock.json": "sha256:..."
  },
  "toolchain_version": "v20.10.0",
  "buildkit_version": "v0.12.0",
  "timestamp": "2025-01-15T10:05:00Z"
}
```

## Testing

### Unit Tests

```bash
# Run unit tests
go test ./lib/builds/... -v

# Test specific components
go test ./lib/builds/queue_test.go ./lib/builds/queue.go ./lib/builds/types.go -v
go test ./lib/builds/cache_test.go ./lib/builds/cache.go ./lib/builds/types.go ./lib/builds/errors.go -v
go test -tags containers_image_openpgp ./lib/builds ./lib/registry ./lib/registrytoken -run Grant -v
```

### E2E Testing

1. **Start the server**:
   ```bash
   make dev
   ```

2. **Ensure builder image is available**:
   ```bash
   TOKEN=$(make gen-jwt | tail -1)
   curl -X POST http://localhost:8083/images \
     -H "Authorization: Bearer $TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"name": "onkernel/builder-generic:latest"}'
   ```

3. **Create test source with Dockerfile**:
   ```bash
   mkdir -p /tmp/test-app
   echo '{"name": "test", "version": "1.0.0", "dependencies": {}}' > /tmp/test-app/package.json
   echo 'console.log("Hello!");' > /tmp/test-app/index.js
   cat > /tmp/test-app/Dockerfile << 'EOF'
   FROM node:20-alpine
   WORKDIR /app
   COPY package.json index.js ./
   CMD ["node", "index.js"]
   EOF
   tar -czf /tmp/source.tar.gz -C /tmp/test-app .
   ```

4. **Submit build**:
   ```bash
   curl -X POST http://localhost:8083/builds \
     -H "Authorization: Bearer $TOKEN" \
     -F "source=@/tmp/source.tar.gz"
   ```

5. **Poll for completion**:
   ```bash
   BUILD_ID="<id-from-response>"
   curl http://localhost:8083/builds/$BUILD_ID \
     -H "Authorization: Bearer $TOKEN"
   ```

6. **Run the built image**:
   ```bash
   curl -X POST http://localhost:8083/instances \
     -H "Authorization: Bearer $TOKEN" \
     -H "Content-Type: application/json" \
     -d '{
       "name": "test-app",
       "image": "builds/'$BUILD_ID':latest",
       "size": "1GB",
       "vcpus": 1
     }'
   ```

## Troubleshooting

### Common Issues

| Error | Cause | Solution |
|-------|-------|----------|
| `image not found` | Builder image not imported | Import image using `POST /images` endpoint |
| `no cgroup mount found` | Cgroups not mounted in VM | Update init script to mount cgroups |
| `http: server gave HTTP response to HTTPS client` | BuildKit using HTTPS for HTTP registry | Add `registry.insecure=true` to output flags |
| `connection refused` to localhost:4973 | Registry URL not accessible from VM | Use gateway IP (10.102.0.1) instead of localhost |
| `401 Unauthorized` | Registry auth issue | Check grant expiry and Basic auth; verify the registry runs in the same process |
| `No space left on device` | Instance memory too small for image | Use at least 1GB RAM for Node.js images |
| `can't enable NoProcessSandbox without Rootless` | Wrong BUILDKITD_FLAGS | Use empty flags or remove the flag |

### Debug Builder VM

Check logs of the builder instance:

```bash
# List instances
curl http://localhost:8083/instances -H "Authorization: Bearer $TOKEN" | jq

# Get builder instance logs
INSTANCE_ID="<builder-instance-id>"
curl http://localhost:8083/instances/$INSTANCE_ID/logs \
  -H "Authorization: Bearer $TOKEN"
```

### Verify Build Config

Check the config volume contents:

```bash
cat $DATA_DIR/builds/$BUILD_ID/config.json
```

Expected format:
```json
{
  "job_id": "abc123",
  "registry_url": "10.102.0.1:8083",
  "cache_scope": "my-tenant",
  "source_path": "/src",
  "dockerfile": "FROM node:20-alpine\nWORKDIR /app\n...",
  "timeout_seconds": 300,
  "network_mode": "egress"
}
```

Only the guest copy includes `registry_token`.
