// Package balancer implements the core load-balancing algorithm for pve-drs.
//
// This is analogous to VMware's Distributed Resource Scheduler (DRS). It:
//  1. Collects CPU and memory usage from all online cluster nodes via the Proxmox API.
//  2. Calculates the standard deviation of resource usage across nodes.
//  3. If the stddev exceeds configured thresholds (default 15%), the cluster is "imbalanced".
//  4. Identifies the most-loaded and least-loaded nodes using a weighted score (60% CPU, 40% memory).
//  5. Selects the smallest running VMs/CTs on the overloaded node as migration candidates.
//  6. Migrates them to the underloaded node (or logs what it would do in dry-run mode).
//
// Safety features:
//   - Cooldown period between migrations to let the cluster stabilize
//   - Maximum migrations per cycle to avoid overwhelming the network
//   - Exclusion lists for nodes and VM IDs (e.g. pinned VMs with GPU passthrough)
//   - Dry-run mode to validate decisions before enabling live migrations
//   - Only considers running guests (stopped VMs can't be live-migrated)
package balancer

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"time"

	"github.com/graymond/pve-drs/internal/config"
	"github.com/graymond/pve-drs/internal/proxmox"
)

// Balancer holds the configuration and state needed to make balance decisions.
type Balancer struct {
	cfg           config.BalanceConfig // Thresholds, cooldowns, exclusions
	client        *proxmox.Client     // Proxmox API client for data collection and migration
	lastMigration time.Time           // Timestamp of last successful migration (for cooldown)
}

// nodeLoad is an internal representation of a node's current resource usage
// along with all the running guests on that node.
type nodeLoad struct {
	Name       string       // Node hostname
	CPUPercent float64      // CPU usage as a percentage (0-100)
	MemPercent float64      // Memory usage as a percentage (0-100)
	VMs        []proxmox.VM // All running VMs/CTs on this node
}

// New creates a new Balancer with the given configuration and API client.
func New(cfg config.BalanceConfig, client *proxmox.Client) *Balancer {
	return &Balancer{
		cfg:    cfg,
		client: client,
	}
}

// Run performs a single balance check cycle. This is called by the leader node
// on every tick interval. It collects cluster state, evaluates imbalance, and
// triggers migrations if needed.
func (b *Balancer) Run(ctx context.Context) error {
	// Respect the cooldown period — don't migrate again too soon after the last one.
	// This prevents "flapping" where a VM gets moved back and forth repeatedly.
	if time.Since(b.lastMigration) < b.cfg.MigrationCooldown {
		log.Printf("cooldown active, skipping (last migration %s ago)", time.Since(b.lastMigration).Round(time.Second))
		return nil
	}

	// Step 1: Get the list of all cluster nodes and their resource usage.
	nodes, err := b.client.GetNodes()
	if err != nil {
		return fmt.Errorf("get nodes: %w", err)
	}

	// Step 2: For each online, non-excluded node, fetch its running guests
	// and calculate resource usage percentages.
	var loads []nodeLoad
	for _, n := range nodes {
		// Skip offline nodes — they can't participate in balancing.
		if n.Status != "online" {
			continue
		}
		// Skip nodes in the exclusion list (maintenance, dedicated purpose, etc.)
		if b.isExcludedNode(n.Node) {
			continue
		}

		// Fetch all QEMU VMs on this node.
		vms, err := b.client.GetNodeVMs(n.Node)
		if err != nil {
			log.Printf("warning: failed to get VMs for %s: %v", n.Node, err)
			continue
		}
		// Fetch all LXC containers on this node.
		cts, err := b.client.GetNodeContainers(n.Node)
		if err != nil {
			log.Printf("warning: failed to get containers for %s: %v", n.Node, err)
			continue
		}

		// Combine VMs and containers, then filter to only running guests
		// (stopped guests can't be live-migrated and don't consume resources).
		allGuests := append(vms, cts...)
		var running []proxmox.VM
		for _, g := range allGuests {
			if g.Status == "running" {
				running = append(running, g)
			}
		}

		loads = append(loads, nodeLoad{
			Name:       n.Node,
			CPUPercent: n.CPUUsage * 100, // Convert 0.0-1.0 fraction to percentage
			MemPercent: float64(n.MemUsed) / float64(n.MaxMem) * 100,
			VMs:        running,
		})
	}

	// Need at least 2 nodes to balance between.
	if len(loads) < 2 {
		log.Println("not enough online nodes to balance")
		return nil
	}

	// Step 3: Calculate standard deviation of CPU and memory usage across nodes.
	// Standard deviation measures how "spread out" the values are.
	// A low stddev means nodes are similarly loaded (balanced).
	// A high stddev means some nodes are much more loaded than others (imbalanced).
	cpuStdDev := stddev(loads, func(n nodeLoad) float64 { return n.CPUPercent })
	memStdDev := stddev(loads, func(n nodeLoad) float64 { return n.MemPercent })

	// Log current cluster state for observability.
	log.Printf("cluster stats: cpu_stddev=%.2f%% mem_stddev=%.2f%% (thresholds: cpu=%.2f%% mem=%.2f%%)",
		cpuStdDev, memStdDev, b.cfg.CPUStdDevThreshold, b.cfg.MemStdDevThreshold)

	for _, l := range loads {
		log.Printf("  %s: cpu=%.1f%% mem=%.1f%% guests=%d", l.Name, l.CPUPercent, l.MemPercent, len(l.VMs))
	}

	// Step 4: Check if imbalance exceeds thresholds.
	// We trigger if EITHER CPU or memory stddev is too high.
	needsBalance := cpuStdDev > b.cfg.CPUStdDevThreshold || memStdDev > b.cfg.MemStdDevThreshold
	if !needsBalance {
		log.Println("cluster is balanced, no action needed")
		return nil
	}

	// Step 5: Cluster is imbalanced — compute which VMs to migrate and where.
	log.Println("imbalance detected, computing migrations")
	migrations := b.computeMigrations(loads)

	// Step 6: Execute (or log) the migrations.
	migrated := 0
	for _, m := range migrations {
		if migrated >= b.cfg.MaxMigrationsPerRun {
			break
		}

		if b.cfg.DryRun {
			// Dry-run mode: just log what we would do.
			log.Printf("[DRY-RUN] would migrate %s %d (%s) from %s -> %s",
				m.vm.Type, m.vm.VMID, m.vm.Name, m.from, m.to)
		} else {
			// Live mode: actually trigger the migration via the API.
			log.Printf("migrating %s %d (%s) from %s -> %s",
				m.vm.Type, m.vm.VMID, m.vm.Name, m.from, m.to)
			if err := b.client.MigrateVM(m.from, m.vm.VMID, m.to, m.vm.Type); err != nil {
				log.Printf("migration failed: %v", err)
				continue
			}
			b.lastMigration = time.Now()
		}
		migrated++
	}

	return nil
}

// migration represents a planned VM/CT move from one node to another.
type migration struct {
	vm   proxmox.VM // The guest to migrate
	from string     // Source node name
	to   string     // Destination node name
}

// computeMigrations decides which VMs to move and where, given current node loads.
//
// Algorithm:
//  1. Sort nodes by combined load score (60% CPU weight + 40% memory weight).
//  2. The highest-scored node is "overloaded", the lowest is "underloaded".
//  3. From the overloaded node, pick the smallest running VMs (by memory) that
//     aren't in the exclusion list.
//  4. Plan to migrate them to the underloaded node.
//
// We prefer migrating smaller VMs because:
//   - They transfer faster (less memory to copy during live migration)
//   - They cause less disruption if something goes wrong
//   - Multiple small moves are more precise than one big move
func (b *Balancer) computeMigrations(loads []nodeLoad) []migration {
	// Sort nodes by combined load score, highest first.
	// The weight split (0.6 CPU + 0.4 memory) means we care slightly more about
	// CPU imbalance, which tends to affect performance more immediately.
	sort.Slice(loads, func(i, j int) bool {
		li := loads[i].CPUPercent*0.6 + loads[i].MemPercent*0.4
		lj := loads[j].CPUPercent*0.6 + loads[j].MemPercent*0.4
		return li > lj // Descending order: most loaded first
	})

	overloaded := loads[0]             // Most loaded node
	underloaded := loads[len(loads)-1] // Least loaded node

	// If the overloaded node has no running guests, there's nothing to migrate.
	if len(overloaded.VMs) == 0 {
		return nil
	}

	// Copy the VM list so we can sort without modifying the original.
	candidates := make([]proxmox.VM, len(overloaded.VMs))
	copy(candidates, overloaded.VMs)

	// Sort candidates by memory usage ascending — migrate the smallest ones first.
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Mem < candidates[j].Mem
	})

	// Build the migration plan, respecting exclusions and the per-run cap.
	var migrations []migration
	for _, vm := range candidates {
		if b.isExcludedVMID(vm.VMID) {
			continue
		}
		migrations = append(migrations, migration{
			vm:   vm,
			from: overloaded.Name,
			to:   underloaded.Name,
		})
		if len(migrations) >= b.cfg.MaxMigrationsPerRun {
			break
		}
	}

	return migrations
}

// isExcludedNode checks if a node name is in the exclusion list.
func (b *Balancer) isExcludedNode(node string) bool {
	for _, n := range b.cfg.ExcludeNodes {
		if n == node {
			return true
		}
	}
	return false
}

// isExcludedVMID checks if a VM/CT ID is in the exclusion list.
func (b *Balancer) isExcludedVMID(vmid int) bool {
	for _, id := range b.cfg.ExcludeVMIDs {
		if id == vmid {
			return true
		}
	}
	return false
}

// stddev calculates the population standard deviation of a set of values
// extracted from node loads using the provided getter function.
//
// Standard deviation formula:
//   σ = sqrt( Σ(xi - μ)² / N )
//
// Where μ is the mean, xi are individual values, and N is the count.
// We use population stddev (divide by N) rather than sample stddev (N-1)
// because we're looking at ALL nodes, not a sample.
func stddev(loads []nodeLoad, getter func(nodeLoad) float64) float64 {
	if len(loads) == 0 {
		return 0
	}

	// Calculate the mean (average).
	var sum float64
	for _, l := range loads {
		sum += getter(l)
	}
	mean := sum / float64(len(loads))

	// Calculate variance (average of squared differences from mean).
	var variance float64
	for _, l := range loads {
		diff := getter(l) - mean
		variance += diff * diff
	}
	variance /= float64(len(loads))

	// Standard deviation is the square root of variance.
	return math.Sqrt(variance)
}
