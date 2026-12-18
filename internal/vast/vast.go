// Package vast talks to Vast.ai's REST API (https://cloud.vast.ai/api/v0) to
// discover nearby GPU virtual machines, verify credentials/balance, manage SSH
// keys, and control instance lifecycle (create, start, stop, destroy, logs).
package vast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// API is Vast.ai's v0 REST base URL.
const API = "https://cloud.vast.ai/api/v0"

// DefaultVMImage is Vast.ai's official Ubuntu KVM virtual machine image.
// Full VMs (unlike Docker containers) provide systemd, /dev/uinput for
// gamepads, and clean Tailscale + headless Xorg support.
const DefaultVMImage = "docker.io/vastai/kvm:ubuntu_terminal"

// Default gaming-safe search thresholds.
const (
	DefaultMinUpMbps      = 100.0
	DefaultMinDownMbps    = 100.0
	DefaultMaxBWCostPerTB = 5.0
	DefaultMinReliability = 0.97
	DefaultMinDirectPorts = 2
	DefaultDiskGB         = 120
)

// ErrUnauthorized is returned when Vast rejects the API key (HTTP 401/403).
var ErrUnauthorized = errors.New("vast.ai API key rejected")

// Client calls Vast.ai's REST API. Base and HTTP are replaced in tests.
type Client struct {
	Base   string
	HTTP   *http.Client
	APIKey string
}

func (c Client) base() string {
	if c.Base != "" {
		return strings.TrimRight(c.Base, "/")
	}
	return API
}

func (c Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 25 * time.Second}
}

func (c Client) do(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, out, nil
}

func apiErr(code int, body []byte) error {
	var m struct {
		Msg   string `json:"msg"`
		Error string `json:"error"`
	}
	detail := ""
	if json.Unmarshal(body, &m) == nil {
		if m.Msg != "" {
			detail = m.Msg
		} else if m.Error != "" {
			detail = m.Error
		}
	}
	if detail == "" {
		detail = strings.Join(strings.Fields(string(body)), " ")
	}
	if len(detail) > 240 {
		detail = detail[:240]
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden ||
		(code == http.StatusNotFound && strings.Contains(strings.ToLower(detail), "invalid user key")) {
		return fmt.Errorf("%w (HTTP %d)", ErrUnauthorized, code)
	}
	if detail == "" {
		return fmt.Errorf("vast.ai returned HTTP %d", code)
	}
	return fmt.Errorf("vast.ai HTTP %d: %s", code, detail)
}

// Account is what GET /users/current/ reports.
type Account struct {
	ID         int     `json:"id"`
	Email      string  `json:"email"`
	BalanceUSD float64 `json:"balance_usd"`
	Valid      bool    `json:"valid"`
}

// Verify checks the API key and returns the Vast.ai account summary & balance.
func (c Client) Verify(ctx context.Context) (Account, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return Account{}, errors.New("no Vast.ai API key configured")
	}
	code, body, err := c.do(ctx, http.MethodGet, "/users/current/", nil)
	if err != nil {
		return Account{}, err
	}
	if code/100 != 2 {
		return Account{}, apiErr(code, body)
	}
	var raw struct {
		ID      int      `json:"id"`
		Email   string   `json:"email"`
		Balance *float64 `json:"balance"`
		Credit  *float64 `json:"credit"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Account{}, fmt.Errorf("could not parse Vast.ai account response: %w", err)
	}
	bal := 0.0
	if raw.Credit != nil {
		bal = *raw.Credit
	} else if raw.Balance != nil {
		bal = *raw.Balance
	}
	return Account{ID: raw.ID, Email: raw.Email, BalanceUSD: bal, Valid: true}, nil
}

// SSHKey is an SSH public key registered on the Vast.ai account.
type SSHKey struct {
	ID     int    `json:"id"`
	SSHKey string `json:"ssh_key"`
}

// ListSSHKeys returns the account's registered SSH keys.
func (c Client) ListSSHKeys(ctx context.Context) ([]SSHKey, error) {
	code, body, err := c.do(ctx, http.MethodGet, "/ssh/", nil)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, apiErr(code, body)
	}
	var arr []SSHKey
	if err := json.Unmarshal(body, &arr); err == nil {
		return arr, nil
	}
	var wrapped struct {
		Keys []SSHKey `json:"ssh_keys"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("could not parse Vast.ai SSH keys: %w", err)
	}
	return wrapped.Keys, nil
}

// EnsureSSHKey registers pub on the Vast.ai account if not already present.
func (c Client) EnsureSSHKey(ctx context.Context, pub string) error {
	pub = strings.TrimSpace(pub)
	if pub == "" {
		return errors.New("empty SSH public key")
	}
	wantBody := keyCore(pub)
	if keys, err := c.ListSSHKeys(ctx); err == nil {
		for _, k := range keys {
			if keyCore(k.SSHKey) == wantBody {
				return nil
			}
		}
	}
	code, body, err := c.do(ctx, http.MethodPost, "/ssh/", map[string]string{"ssh_key": pub})
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return apiErr(code, body)
	}
	return nil
}

// keyCore extracts "<type> <base64>" ignoring trailing comments so keys match reliably.
func keyCore(pub string) string {
	f := strings.Fields(pub)
	if len(f) >= 2 {
		return f[0] + " " + f[1]
	}
	return strings.TrimSpace(pub)
}

// Filter controls which marketplace offers Search returns.
type Filter struct {
	GPU               string   // optional exact or substring GPU name (e.g. "RTX 4090")
	Countries         []string // optional country codes or geolocation substrings (e.g. "IN", "SG")
	MaxPriceUSD       float64  // 0 means no cap
	MaxBWCostPerTB    float64  // 0 uses DefaultMaxBWCostPerTB; negative disables cap
	MinUpMbps         float64  // 0 uses DefaultMinUpMbps
	MinDownMbps       float64  // 0 uses DefaultMinDownMbps
	MinDiskGB         int      // 0 uses DefaultDiskGB
	MinDirectPorts    int      // 0 uses DefaultMinDirectPorts
	IncludeUnverified bool
	AllowDocker       bool // false = require vms_enabled=true
	Limit             int  // 0 uses 25
}

// Offer is one rentable Vast.ai host offer returned by /bundles/.
type Offer struct {
	ID           int     `json:"id"`
	MachineID    int     `json:"machine_id"`
	GPUName      string  `json:"gpu_name"`
	NumGPUs      int     `json:"num_gpus"`
	VRAMGB       float64 `json:"vram_gb"`
	VCPUs        float64 `json:"vcpus"`
	RAMGB        float64 `json:"ram_gb"`
	DiskGB       float64 `json:"disk_gb"`
	DPH          float64 `json:"dph_total"`
	StorageCost  float64 `json:"storage_cost"`
	InetUpMbps   float64 `json:"inet_up"`
	InetDownMbps float64 `json:"inet_down"`
	BWUpCostTB   float64 `json:"internet_up_cost_per_tb"`
	BWDownCostTB float64 `json:"internet_down_cost_per_tb"`
	DirectPorts  int     `json:"direct_port_count"`
	Reliability  float64 `json:"reliability"`
	Geolocation  string  `json:"geolocation"`
	CountryCode  string  `json:"country_code,omitempty"`
	PublicIP     string  `json:"public_ipaddr,omitempty"`
	VMsEnabled   bool    `json:"vms_enabled"`
	Verified     bool    `json:"verified"`
	PingMS       *int    `json:"ping_ms,omitempty"`
}

// Search queries Vast.ai's marketplace for gaming-capable GPU VM offers.
func (c Client) Search(ctx context.Context, f Filter) ([]Offer, error) {
	q := map[string]any{
		"rentable":     map[string]any{"eq": true},
		"rented":       map[string]any{"eq": false},
		"external":     map[string]any{"eq": false},
		"num_gpus":     map[string]any{"eq": 1},
		"gpu_arch":     map[string]any{"eq": "nvidia"},
		"cpu_arch":     map[string]any{"eq": "amd64"},
		"type":         "on-demand",
		"reliability2": map[string]any{"gte": DefaultMinReliability},
		"order":        [][]string{{"dph_total", "asc"}},
		"limit":        200,
	}
	if !f.AllowDocker {
		q["vms_enabled"] = map[string]any{"eq": true}
	}
	if !f.IncludeUnverified {
		q["verified"] = map[string]any{"eq": true}
	}
	minUp := f.MinUpMbps
	if minUp <= 0 {
		minUp = DefaultMinUpMbps
	}
	minDown := f.MinDownMbps
	if minDown <= 0 {
		minDown = DefaultMinDownMbps
	}
	minDisk := f.MinDiskGB
	if minDisk <= 0 {
		minDisk = DefaultDiskGB
	}
	minPorts := f.MinDirectPorts
	if minPorts <= 0 {
		minPorts = DefaultMinDirectPorts
	}
	q["inet_up"] = map[string]any{"gte": minUp}
	q["inet_down"] = map[string]any{"gte": minDown}
	q["disk_space"] = map[string]any{"gte": minDisk}
	q["direct_port_count"] = map[string]any{"gte": minPorts}
	if f.MaxPriceUSD > 0 {
		q["dph_total"] = map[string]any{"lte": f.MaxPriceUSD}
	}

	rawQ, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	code, body, err := c.do(ctx, http.MethodGet, "/bundles/?q="+url.QueryEscape(string(rawQ)), nil)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, apiErr(code, body)
	}
	var resp struct {
		Offers []struct {
			ID             int     `json:"id"`
			MachineID      int     `json:"machine_id"`
			GPUName        string  `json:"gpu_name"`
			GPUArch        string  `json:"gpu_arch"`
			CPUArch        string  `json:"cpu_arch"`
			NumGPUs        int     `json:"num_gpus"`
			GPURam         float64 `json:"gpu_ram"`
			CPUCoresEff    float64 `json:"cpu_cores_effective"`
			CPURam         float64 `json:"cpu_ram"`
			DiskSpace      float64 `json:"disk_space"`
			DPHTotal       float64 `json:"dph_total"`
			StorageCost    float64 `json:"storage_cost"`
			InetUp         float64 `json:"inet_up"`
			InetDown       float64 `json:"inet_down"`
			InetUpCost     float64 `json:"inet_up_cost"`
			InetDownCost   float64 `json:"inet_down_cost"`
			BWUpCostTB     float64 `json:"internet_up_cost_per_tb"`
			BWDownCostTB   float64 `json:"internet_down_cost_per_tb"`
			DirectPorts    int     `json:"direct_port_count"`
			Reliability2   float64 `json:"reliability2"`
			Reliability    float64 `json:"reliability"`
			Geolocation    string  `json:"geolocation"`
			CountryCode    string  `json:"country_code"`
			PublicIPAddr   string  `json:"public_ipaddr"`
			VMsEnabled     bool    `json:"vms_enabled"`
			IsVMDeverified bool    `json:"is_vm_deverified"`
			Verified       bool    `json:"verified"`
			Verification   string  `json:"verification"`
		} `json:"offers"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("could not parse Vast.ai offers: %w", err)
	}

	maxBW := f.MaxBWCostPerTB
	if maxBW == 0 {
		maxBW = DefaultMaxBWCostPerTB
	}
	gpuNeedle := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(f.GPU, "_", " ")))

	var out []Offer
	for _, r := range resp.Offers {
		if !f.AllowDocker && (!r.VMsEnabled || r.IsVMDeverified) {
			continue
		}
		if r.GPUArch != "" && !strings.EqualFold(r.GPUArch, "nvidia") {
			continue
		}
		if r.CPUArch != "" && !strings.EqualFold(r.CPUArch, "amd64") {
			continue
		}
		bwUp := r.BWUpCostTB
		if bwUp == 0 && r.InetUpCost > 0 {
			bwUp = r.InetUpCost * 1024
		}
		bwDown := r.BWDownCostTB
		if bwDown == 0 && r.InetDownCost > 0 {
			bwDown = r.InetDownCost * 1024
		}
		if maxBW > 0 && (bwUp > maxBW || bwDown > maxBW) {
			continue
		}
		if gpuNeedle != "" {
			norm := strings.ToLower(strings.ReplaceAll(r.GPUName, "_", " "))
			if !strings.Contains(norm, gpuNeedle) {
				continue
			}
		}
		if len(f.Countries) > 0 && !matchesCountry(r.Geolocation, r.CountryCode, f.Countries) {
			continue
		}
		rel := r.Reliability2
		if rel == 0 {
			rel = r.Reliability
		}
		verified := r.Verified || strings.EqualFold(r.Verification, "verified")
		out = append(out, Offer{
			ID:           r.ID,
			MachineID:    r.MachineID,
			GPUName:      r.GPUName,
			NumGPUs:      r.NumGPUs,
			VRAMGB:       round1(r.GPURam / 1024),
			VCPUs:        round1(r.CPUCoresEff),
			RAMGB:        round1(r.CPURam / 1024),
			DiskGB:       round1(r.DiskSpace),
			DPH:          r.DPHTotal,
			StorageCost:  r.StorageCost,
			InetUpMbps:   r.InetUp,
			InetDownMbps: r.InetDown,
			BWUpCostTB:   bwUp,
			BWDownCostTB: bwDown,
			DirectPorts:  r.DirectPorts,
			Reliability:  rel,
			Geolocation:  r.Geolocation,
			CountryCode:  r.CountryCode,
			PublicIP:     r.PublicIPAddr,
			VMsEnabled:   r.VMsEnabled,
			Verified:     verified,
		})
	}
	SortOffers(out)
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// SortOffers orders offers with measured latency first (lowest ms), then lowest $/hr.
func SortOffers(offers []Offer) {
	sort.SliceStable(offers, func(i, j int) bool {
		a, b := offers[i], offers[j]
		if a.PingMS != nil && b.PingMS != nil && *a.PingMS != *b.PingMS {
			return *a.PingMS < *b.PingMS
		}
		if (a.PingMS != nil) != (b.PingMS != nil) {
			return a.PingMS != nil
		}
		if a.DPH != b.DPH {
			return a.DPH < b.DPH
		}
		return a.ID < b.ID
	})
}

func matchesCountry(geo, code string, want []string) bool {
	gl := strings.ToLower(geo)
	cl := strings.ToLower(strings.TrimSpace(code))
	// Vast geolocation is typically "City, CC" (e.g. "Singapore, SG").
	geoCC := ""
	if idx := strings.LastIndex(geo, ","); idx >= 0 {
		geoCC = strings.ToLower(strings.TrimSpace(geo[idx+1:]))
	}
	for _, w := range want {
		wl := strings.ToLower(strings.TrimSpace(w))
		if wl == "" {
			continue
		}
		if cl == wl || geoCC == wl {
			return true
		}
		// Only substring-match full country/city names (>2 chars); 2-letter
		// codes like "in" or "ae" otherwise false-match "China", "Spain", "Israel".
		if len(wl) > 2 && strings.Contains(gl, wl) {
			return true
		}
	}
	return false
}

// CreateRequest configures a new Vast.ai VM rental.
type CreateRequest struct {
	Image       string
	DiskGB      int
	Label       string
	OnStart     string
	ExposePorts []string // e.g. []string{"-p 22:22", "-p 41641:41641/udp"}
}

// Create rents an offer and returns the new Vast.ai instance ID.
func (c Client) Create(ctx context.Context, offerID int, req CreateRequest) (int, error) {
	if offerID <= 0 {
		return 0, errors.New("offer ID must be positive")
	}
	img := req.Image
	if img == "" {
		img = DefaultVMImage
	}
	disk := req.DiskGB
	if disk <= 0 {
		disk = DefaultDiskGB
	}
	env := map[string]string{
		"-p 22:22":           "1",
		"-p 41641:41641/udp": "1",
	}
	for _, p := range req.ExposePorts {
		env[p] = "1"
	}
	body := map[string]any{
		"image":        img,
		"disk":         disk,
		"runtype":      "ssh",
		"target_state": "running",
		"env":          env,
	}
	if req.Label != "" {
		body["label"] = req.Label
	}
	if req.OnStart != "" {
		body["onstart"] = req.OnStart
	}
	code, out, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/asks/%d/", offerID), body)
	if err != nil {
		return 0, err
	}
	if code/100 != 2 {
		return 0, apiErr(code, out)
	}
	var resp struct {
		Success     bool `json:"success"`
		NewContract int  `json:"new_contract"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return 0, fmt.Errorf("could not parse Vast.ai create response: %w", err)
	}
	if resp.NewContract <= 0 {
		return 0, fmt.Errorf("vast.ai did not return a contract ID: %s", strings.TrimSpace(string(out)))
	}
	return resp.NewContract, nil
}

// PortMapping is one published port entry in Vast's instance ports map.
type PortMapping struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Instance is one rented Vast.ai instance.
type Instance struct {
	ID             int                      `json:"id"`
	MachineID      int                      `json:"machine_id"`
	Label          string                   `json:"label"`
	ActualStatus   string                   `json:"actual_status"`
	CurState       string                   `json:"cur_state"`
	IntendedStatus string                   `json:"intended_status"`
	StatusMsg      string                   `json:"status_msg"`
	GPUName        string                   `json:"gpu_name"`
	NumGPUs        int                      `json:"num_gpus"`
	GPURam         float64                  `json:"gpu_ram"`
	DiskSpace      float64                  `json:"disk_space"`
	DPHTotal       float64                  `json:"dph_total"`
	Geolocation    string                   `json:"geolocation"`
	PublicIP       string                   `json:"public_ipaddr"`
	SSHHost        string                   `json:"ssh_host"`
	SSHPort        int                      `json:"ssh_port"`
	Ports          map[string][]PortMapping `json:"ports,omitempty"`
}

// State returns a normalized lifecycle state ("running", "stopped", "loading", etc.).
func (in Instance) State() string {
	for _, s := range []string{in.ActualStatus, in.CurState, in.IntendedStatus} {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			return t
		}
	}
	return "unknown"
}

// SSHTarget returns the best SSH destination (direct public IP + mapped 22/tcp
// when available, otherwise Vast's ssh_host:ssh_port proxy) as "user@host:port".
func (in Instance) SSHTarget(user string) string {
	if user == "" {
		user = "root"
	}
	if in.PublicIP != "" && in.Ports != nil {
		if maps := in.Ports["22/tcp"]; len(maps) > 0 && maps[0].HostPort != "" {
			if p, err := strconv.Atoi(maps[0].HostPort); err == nil && p > 0 {
				return formatSSHTarget(user, in.PublicIP, p)
			}
		}
	}
	if in.SSHHost != "" && in.SSHPort > 0 {
		return formatSSHTarget(user, in.SSHHost, in.SSHPort)
	}
	return ""
}

func formatSSHTarget(user, host string, port int) string {
	if port == 22 {
		return user + "@" + host
	}
	return fmt.Sprintf("%s@%s:%d", user, host, port)
}

// Instances lists all Vast.ai instances on the account.
func (c Client) Instances(ctx context.Context) ([]Instance, error) {
	code, body, err := c.do(ctx, http.MethodGet, "/instances/", nil)
	if err != nil {
		return nil, err
	}
	if code/100 != 2 {
		return nil, apiErr(code, body)
	}
	var resp struct {
		Instances []Instance `json:"instances"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("could not parse Vast.ai instances: %w", err)
	}
	return resp.Instances, nil
}

// Instance fetches a single Vast.ai instance by ID.
func (c Client) Instance(ctx context.Context, id int) (Instance, error) {
	code, body, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/instances/%d/", id), nil)
	if err != nil {
		return Instance{}, err
	}
	if code/100 != 2 {
		return Instance{}, apiErr(code, body)
	}
	var wrapped struct {
		Instances json.RawMessage `json:"instances"`
	}
	if json.Unmarshal(body, &wrapped) == nil && len(wrapped.Instances) > 0 {
		var single Instance
		if json.Unmarshal(wrapped.Instances, &single) == nil && single.ID > 0 {
			return single, nil
		}
		var list []Instance
		if json.Unmarshal(wrapped.Instances, &list) == nil && len(list) > 0 {
			return list[0], nil
		}
	}
	var direct Instance
	if err := json.Unmarshal(body, &direct); err != nil || direct.ID == 0 {
		return Instance{}, fmt.Errorf("instance %d not found in Vast.ai response", id)
	}
	return direct, nil
}

// SetState transitions an instance to "running" or "stopped".
func (c Client) SetState(ctx context.Context, id int, state string) error {
	if state != "running" && state != "stopped" {
		return fmt.Errorf("invalid Vast.ai instance state %q", state)
	}
	code, body, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/instances/%d/", id), map[string]string{"state": state})
	if err != nil {
		return err
	}
	if code/100 != 2 {
		return apiErr(code, body)
	}
	return nil
}

// Destroy permanently deletes a Vast.ai instance (ending compute & disk billing).
func (c Client) Destroy(ctx context.Context, id int) error {
	code, body, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/instances/%d/", id), nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return nil
	}
	if code/100 != 2 {
		return apiErr(code, body)
	}
	return nil
}

// RequestLogs asks Vast.ai for the instance's recent console/container logs.
func (c Client) RequestLogs(ctx context.Context, id int, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	code, body, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/instances/request_logs/%d/", id), map[string]string{"tail": strconv.Itoa(tail)})
	if err != nil {
		return "", err
	}
	if code/100 != 2 {
		return "", apiErr(code, body)
	}
	var resp struct {
		ResultURL string `json:"result_url"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return strings.TrimSpace(string(body)), nil //nolint:nilerr // plain-text log body when Vast returns raw logs
	}
	if resp.ResultURL == "" {
		return strings.TrimSpace(string(body)), nil
	}
	// Vast prepares the log file asynchronously; retry briefly on 404.
	var lastErr error
	for i := 0; i < 4; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(1500 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, resp.ResultURL, nil)
		if err != nil {
			return "", err
		}
		r, err := c.httpClient().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = r.Body.Close()
		if r.StatusCode/100 == 2 {
			return string(b), nil
		}
		lastErr = fmt.Errorf("log fetch HTTP %d", r.StatusCode)
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("could not download Vast.ai instance logs")
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}
