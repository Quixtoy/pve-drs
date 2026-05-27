// Package config handles loading and parsing the pve-drs YAML configuration file.
//
// The configuration controls all tuneable behavior: how often to check balance,
// what thresholds trigger migrations, cooldown periods, exclusion lists, and
// whether to run in dry-run mode (log only) or live mode (actually migrate).
//
// Sensible defaults are provided so the daemon works out of the box with minimal
// configuration - only the API token needs to be set.
package config

import (
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the top-level configuration structure loaded from YAML.
type Config struct {
	// Interval is how often the leader runs a balance check (e.g. "60s", "2m").
	Interval time.Duration `yaml:"interval"`

	// LeaderLockPath is the file path used for flock-based leader election.
	// This MUST be on the shared Proxmox cluster filesystem (/etc/pve/...)
	// so all nodes compete for the same lock.
	LeaderLockPath string `yaml:"leader_lock_path"`

	// API holds Proxmox REST API connection settings.
	API APIConfig `yaml:"api"`

	// Balance holds the tuning parameters for the balance algorithm.
	Balance BalanceConfig `yaml:"balance"`
}

// APIConfig configures how we connect to the local Proxmox API.
// Each node talks to its own local API (127.0.0.1:8006) since the
// Proxmox API is cluster-aware and returns data for all nodes.
type APIConfig struct {
	// BaseURL is the Proxmox API endpoint (e.g. "https://127.0.0.1:8006").
	BaseURL string `yaml:"base_url"`

	// TokenID is the API token identifier in the format "user@realm!tokenname"
	// (e.g. "root@pam!pve-drs").
	TokenID string `yaml:"token_id"`

	// TokenSecret is the UUID secret associated with the API token.
	TokenSecret string `yaml:"token_secret"`

	// InsecureSkipTLS disables TLS certificate verification.
	// Typically true since Proxmox uses self-signed certs by default.
	InsecureSkipTLS bool `yaml:"insecure_skip_tls"`
}

// BalanceConfig holds all tuning parameters for the load balancing algorithm.
type BalanceConfig struct {
	// CPUStdDevThreshold: if the standard deviation of CPU usage (%) across nodes
	// exceeds this value, the cluster is considered imbalanced. Default: 15%.
	CPUStdDevThreshold float64 `yaml:"cpu_stddev_threshold"`

	// MemStdDevThreshold: same as above but for memory usage. Default: 15%.
	MemStdDevThreshold float64 `yaml:"mem_stddev_threshold"`

	// MigrationCooldown is the minimum time to wait after a migration before
	// triggering another one. This prevents "flapping" (back-and-forth migrations).
	MigrationCooldown time.Duration `yaml:"migration_cooldown"`

	// MaxMigrationsPerRun caps how many VMs/CTs can be migrated in a single
	// balance cycle. Keeps things conservative to avoid overloading the network.
	MaxMigrationsPerRun int `yaml:"max_migrations_per_run"`

	// ExcludeNodes is a list of node names to completely ignore during balancing.
	// Useful for maintenance windows or dedicated-purpose nodes.
	ExcludeNodes []string `yaml:"exclude_nodes"`

	// ExcludeVMIDs is a list of VM/CT IDs that should never be migrated.
	// Use this for VMs with local storage, GPU passthrough, or other pinning needs.
	ExcludeVMIDs []int `yaml:"exclude_vmids"`

	// DryRun when true logs what migrations WOULD happen without actually doing them.
	// Always start with dry_run: true to validate behavior before going live.
	DryRun bool `yaml:"dry_run"`
}

// Load reads the YAML config file at the given path and returns a parsed Config.
// Default values are applied first, then overridden by whatever is in the file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Pre-populate with sensible defaults so the config file only needs
	// to specify values that differ from defaults.
	cfg := &Config{
		Interval:       60 * time.Second,
		LeaderLockPath: "/etc/pve/priv/pve-drs.lock",
		Balance: BalanceConfig{
			CPUStdDevThreshold:  15.0,
			MemStdDevThreshold:  15.0,
			MigrationCooldown:   5 * time.Minute,
			MaxMigrationsPerRun: 2,
			DryRun:              true,
		},
	}

	// Unmarshal YAML on top of the defaults - only set fields get overwritten.
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}
