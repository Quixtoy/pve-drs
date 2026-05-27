// Package proxmox implements a REST API client for Proxmox VE.
//
// It provides methods to:
//   - List all cluster nodes and their resource usage (CPU, memory)
//   - List all QEMU VMs on a specific node
//   - List all LXC containers on a specific node
//   - Trigger online (live) migration of a VM/CT to another node
//
// Authentication uses PVE API tokens (not username/password), which avoids
// session management and is the recommended approach for automation.
//
// The client talks to the LOCAL node's API (127.0.0.1:8006) since Proxmox's
// API is cluster-aware — any node can return information about the entire cluster.
package proxmox

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/graymond/pve-drs/internal/config"
)

// Client is the Proxmox API client. It holds connection details and an HTTP client.
type Client struct {
	baseURL     string       // e.g. "https://127.0.0.1:8006"
	tokenID     string       // e.g. "root@pam!pve-drs"
	tokenSecret string       // UUID secret for the token
	httpClient  *http.Client // configured with TLS settings and timeout
}

// NodeStatus represents a single cluster node's resource usage as returned
// by the Proxmox /nodes endpoint. CPU is a fraction (0.0 - 1.0), memory is in bytes.
type NodeStatus struct {
	Node     string  `json:"node"`    // Short hostname (e.g. "PS-COE-48-267563-PVE-08")
	Status   string  `json:"status"`  // "online" or "offline"
	CPUUsage float64 `json:"cpu"`     // CPU usage as a fraction (0.0 to 1.0)
	MaxCPU   int     `json:"maxcpu"`  // Number of CPU cores/threads
	MemUsed  int64   `json:"mem"`     // Currently used memory in bytes
	MaxMem   int64   `json:"maxmem"`  // Total available memory in bytes
	Uptime   int64   `json:"uptime"`  // Node uptime in seconds
}

// VM represents a virtual machine or LXC container on a node.
// The same struct is used for both QEMU VMs and LXC containers since
// the relevant fields (VMID, CPU, memory) are the same in both APIs.
type VM struct {
	VMID   int     `json:"vmid"`   // Unique VM/CT ID across the cluster
	Name   string  `json:"name"`   // Human-readable name
	Status string  `json:"status"` // "running", "stopped", etc.
	Node   string  // Which node this guest lives on (populated after query)
	CPUs   int     `json:"cpus"`   // Number of allocated vCPUs
	CPU    float64 `json:"cpu"`    // Current CPU usage (fraction)
	MaxMem int64   `json:"maxmem"` // Allocated memory in bytes
	Mem    int64   `json:"mem"`    // Current memory usage in bytes
	Type   string  // "qemu" or "lxc" (populated after query)
}

// apiResponse is the standard Proxmox API response wrapper.
// All Proxmox API endpoints return JSON with a "data" field containing the actual payload.
type apiResponse struct {
	Data json.RawMessage `json:"data"`
}

// NewClient creates a new Proxmox API client from the given configuration.
// It configures TLS (optionally skipping verification for self-signed certs)
// and sets a 30-second request timeout.
func NewClient(cfg config.APIConfig) *Client {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureSkipTLS,
		},
	}
	return &Client{
		baseURL:     cfg.BaseURL,
		tokenID:     cfg.TokenID,
		tokenSecret: cfg.TokenSecret,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
		},
	}
}

// do performs an HTTP request to the Proxmox API and returns the response body.
// It adds the PVEAPIToken authorization header to every request.
func (c *Client) do(method, path string) ([]byte, error) {
	url := fmt.Sprintf("%s%s", c.baseURL, path)
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}

	// Proxmox API token auth format: "PVEAPIToken=user@realm!token=uuid-secret"
	req.Header.Set("Authorization", fmt.Sprintf("PVEAPIToken=%s=%s", c.tokenID, c.tokenSecret))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API %s %s returned %d: %s", method, path, resp.StatusCode, string(body))
	}

	return body, nil
}

// GetNodes returns the status of all nodes in the cluster.
// This is the primary data source for determining cluster-wide resource distribution.
func (c *Client) GetNodes() ([]NodeStatus, error) {
	body, err := c.do("GET", "/api2/json/nodes")
	if err != nil {
		return nil, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	var nodes []NodeStatus
	if err := json.Unmarshal(resp.Data, &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

// GetNodeVMs returns all QEMU virtual machines on the specified node.
// Only running VMs are candidates for migration, but we return all of them
// and let the balancer filter by status.
func (c *Client) GetNodeVMs(node string) ([]VM, error) {
	body, err := c.do("GET", fmt.Sprintf("/api2/json/nodes/%s/qemu", node))
	if err != nil {
		return nil, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	var vms []VM
	if err := json.Unmarshal(resp.Data, &vms); err != nil {
		return nil, err
	}

	// Tag each VM with its source node and type for use by the balancer.
	for i := range vms {
		vms[i].Node = node
		vms[i].Type = "qemu"
	}
	return vms, nil
}

// GetNodeContainers returns all LXC containers on the specified node.
// LXC containers can also be live-migrated (if using shared storage).
func (c *Client) GetNodeContainers(node string) ([]VM, error) {
	body, err := c.do("GET", fmt.Sprintf("/api2/json/nodes/%s/lxc", node))
	if err != nil {
		return nil, err
	}

	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	var cts []VM
	if err := json.Unmarshal(resp.Data, &cts); err != nil {
		return nil, err
	}

	// Tag each container with its source node and type.
	for i := range cts {
		cts[i].Node = node
		cts[i].Type = "lxc"
	}
	return cts, nil
}

// MigrateVM triggers an online (live) migration of a VM or container
// from its current node to the target node.
//
// For QEMU VMs, this performs a live migration (memory + storage).
// For LXC containers, this performs a live migration (requires shared storage
// or local storage with migration support).
//
// The "online=1" parameter means migrate without stopping the guest.
func (c *Client) MigrateVM(node string, vmid int, target string, vmType string) error {
	// Build the correct API path based on guest type (qemu vs lxc).
	var path string
	if vmType == "lxc" {
		path = fmt.Sprintf("/api2/json/nodes/%s/lxc/%d/migrate", node, vmid)
	} else {
		path = fmt.Sprintf("/api2/json/nodes/%s/qemu/%d/migrate", node, vmid)
	}

	url := fmt.Sprintf("%s%s", c.baseURL, path)
	req, err := http.NewRequest("POST", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", fmt.Sprintf("PVEAPIToken=%s=%s", c.tokenID, c.tokenSecret))

	// Set migration parameters as query string:
	// - target: destination node name
	// - online: "1" means live migration (don't stop the VM)
	q := req.URL.Query()
	q.Set("target", target)
	q.Set("online", "1")
	req.URL.RawQuery = q.Encode()

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("migrate %s/%d to %s failed (%d): %s", node, vmid, target, resp.StatusCode, string(body))
	}
	return nil
}
