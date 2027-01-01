<p align="center">

```
 ██╗  ██╗  ██╗   ██╗  ██████╗   ███████╗  ███╗   ███╗   █████╗   ███╗   ██╗
 ██║  ██║  ╚██╗ ██╔╝  ██╔══██╗  ██╔════╝  ████╗ ████║  ██╔══██╗  ████╗  ██║
 ███████║   ╚████╔╝   ██████╔╝  █████╗    ██╔████╔██║  ███████║  ██╔██╗ ██║
 ██╔══██║    ╚██╔╝    ██╔═══╝   ██╔══╝    ██║╚██╔╝██║  ██╔══██║  ██║╚██╗██║
 ██║  ██║     ██║     ██║       ███████╗  ██║ ╚═╝ ██║  ██║  ██║  ██║ ╚████║
 ╚═╝  ╚═╝     ╚═╝     ╚═╝       ╚══════╝  ╚═╝     ╚═╝  ╚═╝  ╚═╝  ╚═╝  ╚═══╝
```

</p>

<p align="center">
  <strong>Run containerized workloads in VMs, powered by Cloud Hypervisor, Firecracker, QEMU, and Apple Virtualization.framework.</strong>
 <img alt="GitHub License" src="https://img.shields.io/github/license/kernel/hypeman">
  <a href="https://discord.gg/FBrveQRcud"><img src="https://img.shields.io/discord/1342243238748225556?logo=discord&logoColor=white&color=7289DA" alt="Discord"></a>
</p>

---

## Features

- **Docker-compatible CLI** — `run`, `exec`, `stop`, `ps`, `logs`, `pull` work like you'd expect
- **Multiple hypervisors** — Cloud Hypervisor, Firecracker, QEMU on Linux; Virtualization.framework and [experimental Firecracker](lib/hypervisor/firecracker/README.md#apple-silicon-experimental) on macOS
- **Standby & restore** — snapshot a VM to disk and resume it in milliseconds
- **Built-in ingress** — reverse proxy with TLS termination and subdomain routing
- **GPU passthrough** — vGPU and VFIO device support
- **OCI image support** — pull and run standard container images, or [push them to a registry](docs/registry-push.md)
- **Remote API** — JWT-authenticated server with a separate CLI client

## Quick Start

Install Hypeman (Linux and macOS supported):

```bash
curl -fsSL https://get.hypeman.sh | bash
```

This installs the Hypeman server, CLI, and token tool. The installer:
- Generates a YAML config file with a random JWT secret
- Starts the server as a system service (launchd on macOS, systemd on Linux)
- Creates a CLI config file (`~/.config/hypeman/cli.yaml`) with a pre-authenticated token

No environment variables needed -- just run `hypeman` commands immediately after install.

On Apple Silicon, the macOS release includes [firecracker-macos](lib/hypervisor/firecracker/README.md#apple-silicon-experimental) for trusted Linux/arm64 development. No separate VMM install or configuration is needed:

```bash
hypeman run --hypervisor fc nginx:alpine
```

## Usage

```bash
# Pull an image
hypeman pull nginx:alpine

# Boot a new VM (auto-pulls image if needed)
hypeman run --name my-app nginx:alpine

# List running VMs
hypeman ps

# Show all VMs
hypeman ps -a

# View logs (supports VM name, ID, or partial ID)
hypeman logs my-app
hypeman logs -f my-app

# Execute a command in a running VM
hypeman exec my-app whoami

# Shell into the VM
hypeman exec -it my-app /bin/sh
```

### VM Lifecycle

```bash
# Stop the VM
hypeman stop my-app

# Start a stopped VM
hypeman start my-app

# Put the VM in standby (snapshot to disk, stop hypervisor)
hypeman standby my-app

# Restore the VM from standby
hypeman restore my-app

# Delete all VMs
hypeman rm --force --all
```

### Ingress (Reverse Proxy)

Create a reverse proxy from the host to your VM:

```bash
# Create an ingress
hypeman ingress create --name my-ingress my-app --hostname my-nginx-app --port 80 --host-port 8081

# List ingresses
hypeman ingress list

# Test it
curl --header "Host: my-nginx-app" http://127.0.0.1:8081

# Delete an ingress
hypeman ingress delete my-ingress
```

### TLS & Subdomain Routing

```bash
# TLS-terminating ingress (requires DNS credentials in server config)
hypeman ingress create --name my-tls-ingress my-app \
  --hostname hello.example.com -p 80 --host-port 7443 --tls

# Test TLS
curl --resolve hello.example.com:7443:127.0.0.1 https://hello.example.com:7443

# Subdomain-based routing
hypeman ingress create --name subdomain-ingress '{instance}' \
  --hostname '{instance}.example.com' -p 80 --host-port 8443 --tls

# Delete all ingresses
hypeman ingress delete --all
```

### Advanced Logging

```bash
# View Cloud Hypervisor logs
hypeman logs --source vmm my-app

# View Hypeman operational logs
hypeman logs --source hypeman my-app
```

For all available commands, run `hypeman --help`.

## Requirements

### Linux
- **KVM** virtualization support. Supported hypervisors: Cloud Hypervisor, Firecracker, and QEMU.
- **erofs-utils** provides `mkfs.erofs` for converting OCI images into VM disks.

### macOS
Apple Silicon with the Xcode Command Line Tools, Docker CLI, Caddy and e2fsprogs.
The installer defaults to `vz`. The optional embedded Firecracker backend requires macOS 15+ and does not support Rosetta.
Install Rosetta to run `linux/amd64` images with `vz`:

```bash
softwareupdate --install-rosetta --agree-to-license
```

## Remote CLI Access

To use the Hypeman CLI from a **different machine** than the server:

**Homebrew (macOS):**
```bash
brew install kernel/tap/hypeman
```

**Install script (Linux & macOS):**
```bash
curl -fsSL https://get.hypeman.sh/cli | bash
```

**Go:**
```bash
go install 'github.com/kernel/hypeman-cli/cmd/hypeman@latest'
```

Then create a CLI config file at `~/.config/hypeman/cli.yaml`:

```yaml
base_url: http://<server-host>:4973
api_key: "<token>"
```

To generate a token, run `hypeman-token` on the server:

```bash
hypeman-token -user-id "my-user" -duration 8760h
```

Environment variables (`HYPEMAN_BASE_URL`, `HYPEMAN_API_KEY`) and CLI flags (`--base-url`) also work and take precedence over the config file.

## Configuration

Hypeman is configured via YAML config files.

| Component | Config File |
|-----------|-------------|
| Server | `/etc/hypeman/config.yaml` (Linux) or `~/.config/hypeman/config.yaml`, then `/etc/hypeman/config.yaml` (macOS) |
| CLI | `~/.config/hypeman/cli.yaml` |


See [`config.example.yaml`](config.example.yaml) (Linux) and [`config.example.darwin.yaml`](config.example.darwin.yaml) (macOS) for all available server options.

For staged signing-key rotation, see [JWT secret rotation](docs/jwt-rotation.md).

## Development

See [DEVELOPMENT.md](DEVELOPMENT.md) for build instructions, configuration options, and contributing guidelines.

## License

See [LICENSE](LICENSE).
