**English** | [Русский](README.ru.md)

# incident-lab

A browser-based production incident playground for backend engineers: live services under synthetic load inside isolated **Firecracker** microVMs (no network), real Linux diagnostic tools in an embedded terminal, behavioral fix verification under load (false fixes like `svc restart` fail), and a post-mortem debrief once solved. Runs locally with minimal setup.

> **15-minute walkthrough without installing:** [live demo on YouTube](https://youtu.be/GdtaYKHC3ws) *(in Russian)* — full run of `pool-exhausted`, why `svc restart` fails verification, and how the lab works under the hood.
>
> *Note: Scenario briefings, hints, debriefs, and the web UI are currently in Russian; services, code, configs, and CLI tools inside the VMs are in English.*

## Available Scenarios

| ID | Incident | Root Cause |
|---|---|---|
| `pool-exhausted` | Storefront hangs | PostgreSQL connection pool exhaustion caused by a missing transaction rollback on an error branch |
| `slow-orders` | Orders slow down | Order listing degrades as the table grows: missing index, CPU saturation |
| `keeps-restarting` | Waves of errors | Goroutine leak on a slow downstream dependency, cgroup OOM kills, and crash-restart loops |
| `failing-orders` | Partial order failures | PostgreSQL deadlocks caused by inconsistent row lock ordering during checkout |
| `late-emails` | Order emails delayed | Concurrent job queue polling without `SKIP LOCKED`, holding row locks while sending email |
| `heavy-reports` | Storefront crashes at peak | Heavy report generation starves order checkout in a shared worker pool (missing bulkhead) |
| `periodic-spikes` | Catalog drops every 10s | Redis cache stampede: simultaneous category expiry overwhelms the pricing service |
| `slow-stock` | Stock checks get slower | Long-running analytics transaction (`idle in transaction`) holds `xmin`, blocks autovacuum, and bloats PostgreSQL tables |
| `wont-recover` | Service stays down after a brief blip | Retry storm: aggressive retries without backoff/jitter keep the dependency trapped in metastable failure |
| `dependency-down` | Entire store returns 502 | A hanging non-critical loyalty service takes down catalog and checkout due to missing graceful degradation and circuit breaker |
| `double-charge` | Customer charged twice | Race condition checking `Idempotency-Key` before calling the payment gateway: concurrent retries charge and credit multiple times |
| `everything-freezes` | Everything freezes for seconds | Calling `KEYS` on an 800k-key Redis instance blocks the single event loop and times out the session storefront |
| `shared-rate-limit` | Rate limit blocks everyone | Nginx `limit_req` keys on the proxy IP without `X-Forwarded-For` / trusted CIDRs: all legitimate users share one bucket and get `429` |
| `lost-messages` | Messages vanish | Worker acknowledges messages to NATS JetStream before delivering orders to the warehouse: transient `503`s or a worker crash permanently lose paid orders |
| `pgbouncer-errors` | Strange errors after adding PgBouncer | PgBouncer in `transaction` pooling mode with `max_prepared_statements = 0` breaks protocol-level prepared statements under concurrent load while `session` mode exhausts PostgreSQL `max_connections` |
| `five-second-delay` | Every request is 5 seconds slower | A silently dropping primary `nameserver` in `/etc/resolv.conf` adds a 5-second DNS timeout to every backend lookup while static `/etc/hosts` workarounds break on IP rotation |

Full catalog of ideas and statuses: [docs/scenarios.md](docs/scenarios.md) *(in Russian)*.

## System Requirements

- **OS & Architecture:** Linux `x86_64` with hardware virtualization (`/dev/kvm` read/write access).
  - *Note:* Does not run natively on macOS or Windows; requires a Linux host or a VM with nested virtualization (KVM).
- **Go:** `1.26+` (or `1.21+` with `GOTOOLCHAIN=auto` and internet access).
- **Node.js & npm:** Node.js `20+` to build the web UI.
- **Docker:** Running Docker daemon usable without `sudo` (used to build sandbox rootfs disks from `alpine:3.22`).
- **Utilities:** `curl`, `tar`, `sha256sum`, `ss` (`iproute2`).
- **Resources:** At least 10–15 GB of free disk space (`.ext4` images, Docker layers, `node_modules`) and 4+ GB RAM.

## Quick Start

### 1. Clone the repository

```bash
git clone https://github.com/motokazmin/incident-lab.git
cd incident-lab
```

### 2. Check your environment

```bash
./scripts/check-env.sh
```

Verifies `/dev/kvm` presence and permissions, Go and Node.js versions, Docker access, and free disk space.

### 3. Install lab dependencies

```bash
./scripts/install.sh
```

This script:
1. Checks your environment (`scripts/check-env.sh`).
2. Downloads Firecracker `v1.17.0` and guest kernel `vmlinux-6.1.155` into `.data/fc/` with SHA-256 verification (`scripts/setup-firecracker.sh`).
3. Builds the `labagent` guest binary, base rootfs, and `.ext4` disk images for all scenarios into `.data/images/` (`scripts/build-images.sh`).
4. Builds the web UI in `web/dist/` (`npm ci && npm run build`) and verifies the server build.

The first run takes a few minutes (kernel, `alpine:3.22`, Go modules, and npm packages). Subsequent runs skip up-to-date steps; use `./scripts/install.sh --rebuild` to force a full rebuild.

### 4. Start the playground

```bash
./scripts/run.sh
```

Open **http://127.0.0.1:8090** in your browser.

> **Tip:** You can also run `./scripts/run.sh` directly without `install.sh` — it automatically fetches Firecracker if missing, rebuilds stale images/frontend, and starts the server. Running `check-env.sh` and `install.sh` first is recommended so you see all environment requirements up front.

Press `Ctrl+C` in the terminal to stop — all running microVMs shut down together with the server.

## How a Session Works

1. Pick a scenario on the home page and start it — the server boots a disposable, network-isolated Firecracker microVM running the service and database.
2. Wait 1–1.5 minutes for the **alert** to fire on the live load charts.
3. Use the embedded **terminal** (`svc logs`, `svc status`, `svc deploy`, `psql`, `top`, `ss`, `strace`, `curl`, etc.) and **code editor** (`/srv/app`) to diagnose the incident.
4. Fix the root cause, deploy your changes (`svc deploy` or via UI), and run **Fix Verification**. The harness tests the system under load and checks real behavior — superficial workarounds and restarts do not pass.
5. After passing verification (or revealing all hints), the **Post-Mortem** tab unlocks with a root-cause breakdown and analysis of common false fixes.

## Useful Commands

| Command | Description |
|---|---|
| `./scripts/run.sh --build` | Rebuild images, web UI, and restart the server |
| `./scripts/build-images.sh <id>` | Rebuild the disk image for a single scenario (e.g., `pool-exhausted`) |
| `./scripts/install.sh --rebuild` | Force reinstall and rebuild all components |
| `go test ./...` | Run fast unit and contract tests (no VMs required) |
| `./scripts/e2e.sh changed` | Run real-VM e2e tests for scenarios changed vs `main` |
| `./scripts/e2e.sh smoke` | Run real-VM smoke checks across all scenarios |
| `./scripts/e2e.sh scenario <id>` | Run all e2e cases (valid and false fixes) for one scenario |
| `./scripts/e2e.sh case <id> "<case>"` | Re-run a single specific e2e case |
| `go run ./platform/cmd/server -addr 127.0.0.1:8091` | Start the server on another local port (loopback addresses only) |

## Troubleshooting

### Missing `/dev/kvm` or `Permission denied`
- Ensure hardware virtualization (`Intel VT-x` or `AMD-V`) is enabled in BIOS/UEFI. Inside a VM, enable *nested virtualization*.
- Add your user to the `kvm` group and re-login (or run `newgrp kvm`):
  ```bash
  sudo usermod -aG kvm "$USER"
  ```

### Docker daemon permission error
Ensure Docker is running and your user belongs to the `docker` group:
```bash
sudo systemctl start docker
sudo usermod -aG docker "$USER"
```
Re-login to apply the group change.

### Port `8090` already in use
`scripts/run.sh` automatically stops a previous `server` instance from this repo, but does not touch unrelated processes. Free port `8090` or pass another loopback address:
```bash
go run ./platform/cmd/server -addr 127.0.0.1:8091
```

### Download errors behind a corporate proxy
Initial setup (`setup-firecracker.sh`, `build-images.sh`, `npm ci`) needs internet access to download Firecracker, the guest kernel, `alpine:3.22`, Go modules, and npm packages. Configure Docker daemon proxy settings separately in systemd (`HTTP_PROXY`/`HTTPS_PROXY` for `docker.service`). Once images are built, sandboxes have no network access and run completely offline.

## Architecture & Documentation

*(Internal design docs are currently written in Russian.)*

- [docs/architecture.md](docs/architecture.md) — platform harness, Firecracker sandboxes, data flow, and scenario structure
- [docs/scenarios.md](docs/scenarios.md) — full incident catalog
- [docs/plan.md](docs/plan.md) — project roadmap
- [docs/debrief-guide.md](docs/debrief-guide.md) — post-mortem writing guidelines
- [docs/adr/](docs/adr/) — Architecture Decision Records (ADRs)

## Follow the Project

- Author's YouTube channel: [Roman pro Backend](https://www.youtube.com/@roman_pro_backend) *(in Russian)* — live incident walkthroughs, Firecracker architecture, and building with AI reviewers:
  - [Episode 1: playground demo & `pool-exhausted` walkthrough](https://youtu.be/GdtaYKHC3ws)
  - [Episode 2: isolating untrusted root sandboxes with Firecracker & vsock](https://youtu.be/Ew2FNyaOVzo)
- Telegram channel: [@roman_pro_backend](https://t.me/roman_pro_backend) *(in Russian)* — build logs, backend engineering notes, and polls for upcoming scenarios.
- Deep-dive articles on Habr *(in Russian)*:
  - [Restarting Is Not Fixing: Building an On-Call Playground with Real Incidents](https://habr.com/ru/articles/1115518/)
  - [How I Jail Untrusted Code: Firecracker, jailer, and a Secret-Free Server](https://habr.com/ru/articles/1120914/)
- New scenarios and architecture breakdowns are released publicly; scenario ideas and discussions are welcome in GitHub Issues.

## Licensing

See [LICENSING.md](LICENSING.md) for full details:
- Platform harness (`platform/`, `web/`, `scripts/`, `docs/`) is licensed under **Apache-2.0** ([LICENSE](LICENSE)).
- Scenarios (`scenarios/<id>/`) are licensed under **PolyForm Noncommercial 1.0.0** ([scenarios/LICENSE.md](scenarios/LICENSE.md)).
