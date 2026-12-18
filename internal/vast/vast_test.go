package vast

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func server(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-vast-key-123456" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"msg":"invalid key"}`)
			return
		}
		key := r.Method + " " + r.URL.Path
		if fn, ok := routes[key]; ok {
			fn(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(s.Close)
	return Client{Base: s.URL, APIKey: "test-vast-key-123456"}
}

func TestVerifyAccountAndRejection(t *testing.T) {
	c := server(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /users/current/": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":42,"email":"gamer@example.com","credit":18.5}`)
		},
	})
	acct, err := c.Verify(context.Background())
	if err != nil || !acct.Valid || acct.Email != "gamer@example.com" || acct.BalanceUSD != 18.5 {
		t.Fatalf("got %+v err=%v", acct, err)
	}
	bad := c
	bad.APIKey = "wrong"
	if _, err := bad.Verify(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("expected ErrUnauthorized, got %v", err)
	}
	// Vast.ai also returns HTTP 404 {"msg":"Invalid user key"} for unknown keys.
	c404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"msg":"Invalid user key"}`)
	}))
	t.Cleanup(c404.Close)
	if _, err := (Client{Base: c404.URL, APIKey: "wrong"}).Verify(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("expected ErrUnauthorized on 404 Invalid user key, got %v", err)
	}
}

func TestSearchFiltersVMAndBandwidthAndCountry(t *testing.T) {
	c := server(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /bundles/": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			if !strings.Contains(q, `"vms_enabled":{"eq":true}`) {
				t.Errorf("default search must require vms_enabled: %s", q)
			}
			_, _ = io.WriteString(w, `{"offers":[
				{"id":1,"gpu_name":"RTX 4090","num_gpus":1,"gpu_ram":24576,"cpu_cores_effective":8,"cpu_ram":32768,"disk_space":200,"dph_total":0.35,"inet_up":500,"inet_down":500,"internet_up_cost_per_tb":1.0,"internet_down_cost_per_tb":1.0,"direct_port_count":10,"reliability2":0.99,"geolocation":"Singapore, SG","public_ipaddr":"1.2.3.4","vms_enabled":true,"verified":true},
				{"id":2,"gpu_name":"RTX 4090","num_gpus":1,"gpu_ram":24576,"dph_total":0.25,"inet_up":500,"inet_down":500,"internet_up_cost_per_tb":16.0,"internet_down_cost_per_tb":1.0,"direct_port_count":10,"reliability2":0.99,"geolocation":"Singapore, SG","public_ipaddr":"1.2.3.5","vms_enabled":true,"verified":true},
				{"id":3,"gpu_name":"RTX 3090","num_gpus":1,"gpu_ram":24576,"dph_total":0.20,"inet_up":500,"inet_down":500,"internet_up_cost_per_tb":0.0,"internet_down_cost_per_tb":0.0,"direct_port_count":10,"reliability2":0.99,"geolocation":"Frankfurt, DE","public_ipaddr":"1.2.3.6","vms_enabled":true,"verified":true},
				{"id":4,"gpu_name":"RTX 4090","num_gpus":1,"gpu_ram":24576,"dph_total":0.15,"inet_up":500,"inet_down":500,"internet_up_cost_per_tb":0.0,"internet_down_cost_per_tb":0.0,"direct_port_count":10,"reliability2":0.99,"geolocation":"Singapore, SG","public_ipaddr":"1.2.3.7","vms_enabled":false,"verified":true}
			]}`)
		},
	})
	offers, err := c.Search(context.Background(), Filter{Countries: []string{"SG"}})
	if err != nil {
		t.Fatal(err)
	}
	// Offer 2 rejected (egress $16/TB > $5 default), Offer 3 rejected (DE), Offer 4 rejected (not VM).
	if len(offers) != 1 || offers[0].ID != 1 {
		t.Fatalf("expected only offer 1, got %+v", offers)
	}
	if offers[0].VRAMGB != 24 || offers[0].RAMGB != 32 {
		t.Errorf("unexpected sizes: %+v", offers[0])
	}
}

func TestCountryCodeDoesNotSubstringMatchOtherCountries(t *testing.T) {
	if matchesCountry("China, CN", "", []string{"IN"}) {
		t.Error("IN must not match China")
	}
	if matchesCountry("Finland, FI", "", []string{"IN"}) {
		t.Error("IN must not match Finland")
	}
	if matchesCountry("Spain, ES", "", []string{"IN"}) {
		t.Error("IN must not match Spain")
	}
	if matchesCountry("Israel, IL", "", []string{"AE"}) {
		t.Error("AE must not match Israel")
	}
	if !matchesCountry("India, IN", "", []string{"IN"}) {
		t.Error("IN must match India, IN")
	}
	if !matchesCountry("Mumbai, IN", "", []string{"india", "mumbai"}) {
		t.Error("full city/country name must still match")
	}
}

func TestSearchHandlesRealVastFieldsAndDiverseProbing(t *testing.T) {
	c := server(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /bundles/": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"offers":[
				{"id":10,"gpu_name":"RTX 4090","gpu_arch":"nvidia","cpu_arch":"amd64","num_gpus":1,"gpu_ram":24576,"dph_total":0.42,"inet_up":600,"inet_down":600,"inet_up_cost":0.00390625,"inet_down_cost":0.002,"direct_port_count":10,"reliability2":0.99,"geolocation":"India, IN","public_ipaddr":"10.0.1.1","vms_enabled":true,"is_vm_deverified":false,"verification":"verified"},
				{"id":11,"gpu_name":"RTX 4090","gpu_arch":"nvidia","cpu_arch":"amd64","num_gpus":1,"gpu_ram":24576,"dph_total":0.20,"inet_up":600,"inet_down":600,"inet_up_cost":0.01171875,"inet_down_cost":0.01,"direct_port_count":10,"reliability2":0.99,"geolocation":"India, IN","public_ipaddr":"10.0.1.2","vms_enabled":true,"is_vm_deverified":false,"verification":"verified"},
				{"id":12,"gpu_name":"RTX 4090","gpu_arch":"nvidia","cpu_arch":"amd64","num_gpus":1,"gpu_ram":24576,"dph_total":0.20,"inet_up":600,"inet_down":600,"inet_up_cost":0.001,"inet_down_cost":0.001,"direct_port_count":10,"reliability2":0.99,"geolocation":"India, IN","public_ipaddr":"10.0.1.3","vms_enabled":true,"is_vm_deverified":true,"verification":"verified"}
			]}`)
		},
	})
	offers, err := c.Search(context.Background(), Filter{Countries: []string{"IN"}})
	if err != nil {
		t.Fatal(err)
	}
	// Offer 11 rejected ($12/TB from inet_up_cost * 1024), Offer 12 rejected (is_vm_deverified).
	if len(offers) != 1 || offers[0].ID != 10 || !offers[0].Verified || offers[0].BWUpCostTB < 3.9 || offers[0].BWUpCostTB > 4.1 {
		t.Fatalf("unexpected offers: %+v", offers)
	}
	// selectProbeIPs should pick distinct locations first.
	ips := selectProbeIPs([]Offer{
		{PublicIP: "1.1.1.1", Geolocation: "Quebec, CA"},
		{PublicIP: "1.1.1.2", Geolocation: "Quebec, CA"},
		{PublicIP: "1.1.1.3", Geolocation: "India, IN"},
	}, 2)
	if len(ips) != 2 || ips[0] != "1.1.1.1" || ips[1] != "1.1.1.3" {
		t.Errorf("expected diverse countries first, got %v", ips)
	}
}

func TestProbeOffersSortsByLowestLatency(t *testing.T) {
	offers := []Offer{
		{ID: 1, DPH: 0.20, PublicIP: "10.0.0.1"},
		{ID: 2, DPH: 0.40, PublicIP: "10.0.0.2"},
		{ID: 3, DPH: 0.15, PublicIP: "10.0.0.3"},
	}
	ProbeOffers(context.Background(), offers, func(_ context.Context, ip string) (int, bool) {
		switch ip {
		case "10.0.0.1":
			return 120, true
		case "10.0.0.2":
			return 35, true
		default:
			return 0, false
		}
	}, 10)
	if offers[0].ID != 2 || *offers[0].PingMS != 35 || offers[1].ID != 1 || offers[2].ID != 3 || offers[2].PingMS != nil {
		t.Errorf("unexpected order: %+v", offers)
	}
}

func TestParsePingMS(t *testing.T) {
	if ms, ok := parsePingMS("64 bytes from 1.1.1.1: icmp_seq=1 ttl=57 time=41.2 ms\n64 bytes from 1.1.1.1: icmp_seq=2 ttl=57 time=43.8 ms\n"); !ok || ms != 43 {
		t.Errorf("linux ping: got %d %v", ms, ok)
	}
	if ms, ok := parsePingMS("Reply from 1.1.1.1: bytes=32 time=28ms TTL=57"); !ok || ms != 28 {
		t.Errorf("windows ping: got %d %v", ms, ok)
	}
	if _, ok := parsePingMS("100% packet loss"); ok {
		t.Error("packet loss must not parse as ok")
	}
}

func TestSSHKeyEnsureIsIdempotent(t *testing.T) {
	posts := 0
	c := server(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /ssh/": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `[{"id":1,"ssh_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey old-comment"}]`)
		},
		"POST /ssh/": func(w http.ResponseWriter, _ *http.Request) {
			posts++
			_, _ = io.WriteString(w, `{"success":true}`)
		},
	})
	if err := c.EnsureSSHKey(context.Background(), "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey new-comment"); err != nil {
		t.Fatal(err)
	}
	if posts != 0 {
		t.Errorf("existing key should not be posted again: posts=%d", posts)
	}
	if err := c.EnsureSSHKey(context.Background(), "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDifferent laptop"); err != nil {
		t.Fatal(err)
	}
	if posts != 1 {
		t.Errorf("new key should be posted once: posts=%d", posts)
	}
}

func TestCreateLifecycleAndSSHTarget(t *testing.T) {
	var created map[string]any
	var stateSent string
	destroyed := false
	c := server(t, map[string]func(http.ResponseWriter, *http.Request){
		"PUT /asks/99/": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&created)
			_, _ = io.WriteString(w, `{"success":true,"new_contract":777}`)
		},
		"GET /instances/777/": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"instances":{"id":777,"actual_status":"running","public_ipaddr":"203.0.113.5","ssh_host":"ssh5.vast.ai","ssh_port":12345,"ports":{"22/tcp":[{"HostIp":"0.0.0.0","HostPort":"40022"}]}}}`)
		},
		"PUT /instances/777/": func(w http.ResponseWriter, r *http.Request) {
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			stateSent = b["state"]
			_, _ = io.WriteString(w, `{"success":true}`)
		},
		"DELETE /instances/777/": func(w http.ResponseWriter, _ *http.Request) {
			destroyed = true
			_, _ = io.WriteString(w, `{"success":true}`)
		},
	})
	id, err := c.Create(context.Background(), 99, CreateRequest{DiskGB: 150, Label: "ayis:vast-sg"})
	if err != nil || id != 777 {
		t.Fatalf("create: id=%d err=%v", id, err)
	}
	if created["image"] != DefaultVMImage || created["runtype"] != "ssh" {
		t.Errorf("unexpected create body: %+v", created)
	}
	inst, err := c.Instance(context.Background(), 777)
	if err != nil || inst.State() != "running" {
		t.Fatalf("instance: %+v err=%v", inst, err)
	}
	if got := inst.SSHTarget("ubuntu"); got != "ubuntu@203.0.113.5:40022" {
		t.Errorf("expected direct port target, got %q", got)
	}
	inst.Ports = nil
	if got := inst.SSHTarget("root"); got != "root@ssh5.vast.ai:12345" {
		t.Errorf("expected proxy fallback target, got %q", got)
	}
	if err := c.SetState(context.Background(), 777, "stopped"); err != nil || stateSent != "stopped" {
		t.Errorf("stop: err=%v state=%q", err, stateSent)
	}
	if err := c.Destroy(context.Background(), 777); err != nil || !destroyed {
		t.Errorf("destroy: err=%v destroyed=%v", err, destroyed)
	}
}
