# pve-drs

A VMware DRS-like distributed resource scheduler for Proxmox VE clusters.

`pve-drs` automatically live-migrates virtual machines and containers across cluster nodes to maintain balanced CPU and memory utilization — similar to how VMware's DRS works, but for Proxmox.

## How It Works

```
┌──────────┐  ┌──────────┐  ┌──────────┐  ┌──────────┐
│  PVE-01  │  │  PVE-02  │  │  PVE-03  │  │  PVE-04  │
│ pve-drs  │  │ pve-drs  │  │ pve-drs  │  │ pve-drs  │
│(follower)│  │(follower)│  │ (LEADER) │  │(follower)│
└──────────┘  └──────────┘  └────┬─────┘  └──────────┘
                                  │
                          Queries Proxmox API
                          Detects imbalance
                          Triggers migrations
```

1. **Runs on every node** — the daemon is installed on all cluster nodes.
2. **Leader election** — only ONE node performs balance checks at a time, elected via `flock()` on the shared `/etc/pve` filesystem (no external coordination needed).
3. **Automatic failover** — if the leader goes down, another node picks up the lock within one interval (default 60s).
4. **Stddev-based detection** — imbalance is detected when the standard deviation of CPU or memory usage across nodes exceeds a configurable threshold (default 15%).
5. **Conservative migrations** — migrates the smallest VMs first, with cooldown periods and per-cycle caps to avoid thrashing.

## Architecture

```
pve-drs/
├── main.go                        # Entry point, signal handling, main loop
├── internal/
│   ├── config/config.go           # YAML config parsing with defaults
│   ├── leader/leader.go           # flock-based leader election on pmxcfs
│   ├── balancer/balancer.go       # Core balance algorithm (stddev + migration selection)
│   └── proxmox/client.go          # Proxmox REST API client
├── config.yaml                    # Example configuration
├── pve-drs.service                # systemd unit file
└── go.mod                         # Go module definition
```

## Quick Start

### Prerequisites

- Proxmox VE cluster (tested on PVE 8.x / 9.x)
- Go 1.21+ (for building from source)
- An API token with full privileges

### 1. Create an API Token

On any cluster node:

```bash
pveum user token add root@pam pve-drs --privsep=0
```

Save the token secret — you'll need it for the config.

### 2. Build

```bash
# Cross-compile for Linux (if building on macOS/Windows)
GOOS=linux GOARCH=amd64 go build -o pve-drs .
```

### 3. Deploy to All Nodes

On each cluster node:

```bash
# Copy binary
cp pve-drs /usr/local/bin/pve-drs
chmod +x /usr/local/bin/pve-drs

# Create config directory and copy config
mkdir -p /etc/pve-drs
cp config.yaml /etc/pve-drs/config.yaml
# Edit config.yaml and set your token_secret

# Install and enable systemd service
cp pve-drs.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now pve-drs
```

### 4. Verify

```bash
# Check service status
systemctl status pve-drs

# View logs
journalctl -u pve-drs -f

# See who is the current leader
cat /etc/pve/priv/pve-drs.lock
```

## Configuration

See [`config.yaml`](config.yaml) for all options. Key settings:

| Setting | Default | Description |
|---------|---------|-------------|
| `interval` | `60s` | How often to check cluster balance |
| `balance.cpu_stddev_threshold` | `15.0` | CPU stddev (%) that triggers rebalancing |
| `balance.mem_stddev_threshold` | `15.0` | Memory stddev (%) that triggers rebalancing |
| `balance.migration_cooldown` | `5m` | Minimum wait between migrations |
| `balance.max_migrations_per_run` | `2` | Max VMs to migrate per cycle |
| `balance.dry_run` | `true` | Log only (no actual migrations) |
| `balance.exclude_nodes` | `[]` | Nodes to skip during balancing |
| `balance.exclude_vmids` | `[]` | VM/CT IDs to never migrate |

### Tuning Tips

- **Start with `dry_run: true`** — watch the logs for a day to validate decisions.
- **Lower thresholds** (e.g. 10%) for tighter balance, raise them (e.g. 25%) for less migration activity.
- **Increase cooldown** if you see "flapping" (VMs bouncing between nodes).
- **Exclude VMs** that use local storage, GPU passthrough, or have strict affinity requirements.

## Balance Algorithm

The algorithm uses a weighted combined score for each node:

```
score = CPU% × 0.6 + Memory% × 0.4
```

When imbalance is detected:
1. Nodes are sorted by score (highest = most loaded).
2. The most-loaded node's running VMs are sorted by memory usage (ascending).
3. The smallest VMs are selected as migration candidates (avoiding excluded IDs).
4. They are migrated to the least-loaded node.

This prefers migrating small VMs because they:
- Transfer faster during live migration
- Cause less disruption if something goes wrong
- Allow more precise load adjustment

## Logs

Example balanced cluster:
```
pve-drs starting on PVE-08
balance loop interval: 1m0s, cpu threshold stddev: 15.00, mem threshold stddev: 15.00
leader: acquired leadership (PVE-08)
running balance check (I am leader)
cluster stats: cpu_stddev=1.32% mem_stddev=2.71% (thresholds: cpu=15.00% mem=15.00%)
  PVE-03: cpu=0.7% mem=5.1% guests=0
  PVE-08: cpu=4.7% mem=11.5% guests=9
  PVE-02: cpu=1.1% mem=8.9% guests=2
cluster is balanced, no action needed
```

Example migration:
```
imbalance detected, computing migrations
migrating qemu 105 (web-server) from PVE-08 -> PVE-03
```

## License

MIT
