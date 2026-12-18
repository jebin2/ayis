package vastcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jebin2/ayis/internal/ask"
	"github.com/jebin2/ayis/internal/config"
	"github.com/jebin2/ayis/internal/hosts"
	"github.com/jebin2/ayis/internal/output"
	"github.com/jebin2/ayis/internal/ownhost"
	fx "github.com/jebin2/ayis/internal/testfixture"
	"github.com/jebin2/ayis/internal/vast"
)

type fakeVast struct {
	key        string
	state      string
	sshPort    int
	destroyed  bool
	sshKeys    []string
	logText    string
	offersJSON string
}

func newRig(t *testing.T, fv *fakeVast) (Deps, *bytes.Buffer, *bytes.Buffer, *fx.Runner) {
	t.Helper()
	if fv.key == "" {
		fv.key = "abcdef0123456789abcdef0123456789"
	}
	if fv.state == "" {
		fv.state = "running"
	}
	if fv.sshPort == 0 {
		fv.sshPort = 40022
	}
	if fv.offersJSON == "" {
		fv.offersJSON = `{"offers":[{"id":101,"gpu_name":"RTX 4090","num_gpus":1,"gpu_ram":24576,"cpu_cores_effective":8,"cpu_ram":32768,"disk_space":200,"dph_total":0.32,"inet_up":600,"inet_down":600,"internet_up_cost_per_tb":1.0,"internet_down_cost_per_tb":1.0,"direct_port_count":10,"reliability2":0.99,"geolocation":"Singapore, SG","public_ipaddr":"203.0.113.10","vms_enabled":true,"verified":true}]}`
	}
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/logs/555.txt" {
			_, _ = io.WriteString(w, fv.logText)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+fv.key {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"msg":"bad key"}`)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /users/current/":
			_, _ = io.WriteString(w, `{"id":1,"email":"player@example.com","credit":25.0}`)
		case "GET /ssh/":
			_, _ = io.WriteString(w, `[]`)
		case "POST /ssh/":
			var b struct {
				SSHKey string `json:"ssh_key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			fv.sshKeys = append(fv.sshKeys, b.SSHKey)
			_, _ = io.WriteString(w, `{"success":true}`)
		case "GET /bundles/":
			_, _ = io.WriteString(w, fv.offersJSON)
		case "PUT /asks/101/":
			_, _ = io.WriteString(w, `{"success":true,"new_contract":555}`)
		case "GET /instances/":
			if fv.destroyed {
				_, _ = io.WriteString(w, `{"instances":[]}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instances": []vast.Instance{{
					ID: 555, Label: "ayis:vast-sg", ActualStatus: fv.state, GPUName: "RTX 4090",
					DiskSpace: 120, DPHTotal: 0.32, Geolocation: "Singapore, SG",
					PublicIP: "203.0.113.10", SSHHost: "ssh5.vast.ai", SSHPort: fv.sshPort,
				}},
			})
		case "GET /instances/555/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instances": vast.Instance{
					ID: 555, Label: "ayis:vast-sg", ActualStatus: fv.state, GPUName: "RTX 4090",
					DiskSpace: 120, DPHTotal: 0.32, Geolocation: "Singapore, SG",
					PublicIP: "203.0.113.10", SSHHost: "ssh5.vast.ai", SSHPort: fv.sshPort,
				},
			})
		case "PUT /instances/555/":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			fv.state = b["state"]
			_, _ = io.WriteString(w, `{"success":true}`)
		case "DELETE /instances/555/":
			fv.destroyed = true
			_, _ = io.WriteString(w, `{"success":true}`)
		case "PUT /instances/request_logs/555/":
			_ = json.NewEncoder(w).Encode(map[string]string{"result_url": srvURL + "/logs/555.txt"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srvURL = srv.URL
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env")
	env := config.Load(func(k string) (string, bool) {
		if k == "AYIS_ENV_FILE" {
			return envFile, true
		}
		return "", false
	}, "")
	keyPath := filepath.Join(dir, "id_ed25519")
	_ = os.WriteFile(keyPath, []byte("PRIVATE"), 0o600)
	_ = os.WriteFile(keyPath+".pub", []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest ayis@laptop\n"), 0o644)

	r := &fx.Runner{Installed: map[string]bool{"ssh": true}}
	r.Hook = func(line string) (bool, string, error) {
		if strings.Contains(line, "id -un") {
			return true, "ubuntu\n", nil
		}
		if strings.Contains(line, "sh -s") {
			return true, "os=Linux\nid=ubuntu\npretty=Ubuntu 22.04\narch=x86_64\nuser=ubuntu\nmachine_id=abc123\n", nil
		}
		return true, "", nil
	}
	var outBuf, errBuf bytes.Buffer
	out := &output.Out{Stdout: &outBuf, Stderr: &errBuf}
	d := Deps{
		Env:     env,
		Store:   hosts.Store{Path: filepath.Join(dir, "hosts.json")},
		Conn:    ownhost.Conn{R: r, Key: keyPath},
		Ask:     &ask.Asker{Out: out},
		Runner:  r,
		AWSHost: "ayis",
		LogsDir: filepath.Join(dir, "box-logs"),
		Client:  func(k string) vast.Client { return vast.Client{Base: srv.URL, APIKey: k} },
		Probe:   func(_ context.Context, _ string) (int, bool) { return 38, true },
		Sleep:   func(time.Duration) {},
		Now:     func() time.Time { return time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC) },
	}
	return d, &outBuf, &errBuf, r
}

func TestVastKeySearchCreateStartStopDestroyFlow(t *testing.T) {
	fv := &fakeVast{logText: "boot log line\n"}
	d, outBuf, errBuf, _ := newRig(t, fv)
	out := &output.Out{Stdout: outBuf, Stderr: errBuf}

	// 1. Save & verify key.
	if rc := Run(context.Background(), d, []string{"key", fv.key}, false, out); rc != 0 {
		t.Fatalf("key failed: %s %s", outBuf, errBuf)
	}
	if d.Env.Get("VAST_API_KEY") != fv.key {
		t.Fatal("key not saved")
	}

	// 2. Search with JSON & live ping probe.
	outBuf.Reset()
	if rc := Run(context.Background(), d, []string{"search", "--country", "SG"}, true, out); rc != 0 {
		t.Fatalf("search failed: %s %s", outBuf, errBuf)
	}
	var sd SearchDoc
	if err := json.Unmarshal(outBuf.Bytes(), &sd); err != nil || len(sd.Offers) != 1 || sd.Offers[0].PingMS == nil || *sd.Offers[0].PingMS != 38 {
		t.Fatalf("unexpected search JSON: %s err=%v", outBuf.String(), err)
	}

	// 3. Create rents offer, sets up ubuntu user, stores in hosts.json, invokes SetupHost.
	setupCalled := ""
	d.SetupHost = func(_ context.Context, name string) int {
		setupCalled = name
		return 0
	}
	outBuf.Reset()
	if rc := Run(context.Background(), d, []string{"create", "--country", "SG"}, false, out); rc != 0 {
		t.Fatalf("create failed: %s %s", outBuf, errBuf)
	}
	if setupCalled != "vast-sg" {
		t.Fatalf("expected SetupHost(vast-sg), got %q", setupCalled)
	}
	rec := d.Store.Get("vast-sg")
	if rec.Field("provider") != "vast" || rec.Field("vast_id") != "555" || rec.Field("ssh") != "ubuntu@ssh5.vast.ai:40022" {
		t.Fatalf("unexpected host record: %+v", rec)
	}
	if len(fv.sshKeys) != 1 {
		t.Errorf("expected SSH key registered on Vast.ai")
	}

	// 4. Stop pauses billing and saves logs.
	if rc := Run(context.Background(), d, []string{"stop", "vast-sg"}, false, out); rc != 0 || fv.state != "stopped" {
		t.Fatalf("stop failed: rc=%d state=%s %s", rc, fv.state, errBuf)
	}

	// 5. Start resumes and updates SSH port if Vast changed it.
	fv.sshPort = 41111
	if rc := Run(context.Background(), d, []string{"start", "vast-sg"}, false, out); rc != 0 || fv.state != "running" {
		t.Fatalf("start failed: rc=%d state=%s %s", rc, fv.state, errBuf)
	}
	if got := d.Store.Get("vast-sg").Field("ssh"); got != "ubuntu@ssh5.vast.ai:41111" {
		t.Errorf("expected updated SSH port, got %q", got)
	}

	// 6. Status JSON joins Vast instance with Ayis host name.
	outBuf.Reset()
	if rc := Run(context.Background(), d, []string{"status"}, true, out); rc != 0 {
		t.Fatalf("status failed: %s", errBuf)
	}
	var st StatusDoc
	if err := json.Unmarshal(outBuf.Bytes(), &st); err != nil || !st.Valid || len(st.Instances) != 1 || st.Instances[0].Name != "vast-sg" {
		t.Fatalf("unexpected status JSON: %s err=%v", outBuf.String(), err)
	}

	// 7. Destroy terminates contract and forgets from hosts.json.
	if rc := Run(context.Background(), d, []string{"destroy", "vast-sg"}, false, out); rc != 0 || !fv.destroyed {
		t.Fatalf("destroy failed: rc=%d destroyed=%v %s", rc, fv.destroyed, errBuf)
	}
	if d.Store.Get("vast-sg").Field("ssh") != "" {
		t.Error("expected vast-sg forgotten after destroy")
	}
}
