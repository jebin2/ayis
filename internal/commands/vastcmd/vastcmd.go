// Package vastcmd is `ayis vast`: discover nearby Vast.ai GPU virtual machines,
// measure live latency from this laptop, rent/start/stop/destroy VMs, and hand
// them into Ayis's streaming pipeline.
package vastcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jebin2/ayis/internal/ask"
	"github.com/jebin2/ayis/internal/boxlogs"
	"github.com/jebin2/ayis/internal/config"
	"github.com/jebin2/ayis/internal/hosts"
	"github.com/jebin2/ayis/internal/local"
	"github.com/jebin2/ayis/internal/output"
	"github.com/jebin2/ayis/internal/ownhost"
	"github.com/jebin2/ayis/internal/vast"
)

const usage = "usage: ayis vast [status|key [api-key]|search [flags]|create [offer-id] [flags]|start <name|id>|stop <name|id>|destroy <name|id>|logs <name|id>]"

// Deps is what `ayis vast` needs. Tests replace Client, Probe, Conn, Store, and Sleep.
type Deps struct {
	Env       *config.Env
	Store     hosts.Store
	Conn      ownhost.Conn
	Ask       *ask.Asker
	Runner    local.Runner
	AWSHost   string
	LogsDir   string
	Client    func(apiKey string) vast.Client
	Probe     vast.ProbeFunc
	Sleep     func(time.Duration)
	Now       func() time.Time
	SetupHost func(ctx context.Context, name string) int
}

// New builds Deps for this computer.
func New(get config.Lookup, env *config.Env, out *output.Out, setupHost func(context.Context, string) int) Deps {
	r := local.Exec{}
	return Deps{
		Env:   env,
		Store: hosts.Store{Path: hosts.PathFor(get)},
		Conn: ownhost.Conn{R: r, Key: ownhost.KeyPath(get), Hostname: func() string {
			if h, err := os.Hostname(); err == nil && h != "" {
				return h
			}
			return "laptop"
		}},
		Ask:       ask.FromEnv(out),
		Runner:    r,
		AWSHost:   env.Host(),
		LogsDir:   boxlogs.Dir(get),
		Client:    func(key string) vast.Client { return vast.Client{APIKey: key} },
		Probe:     vast.DefaultProbe(r),
		Sleep:     time.Sleep,
		Now:       time.Now,
		SetupHost: setupHost,
	}
}

func (d Deps) client() vast.Client {
	key := d.Env.Get("VAST_API_KEY")
	if d.Client != nil {
		return d.Client(key)
	}
	return vast.Client{APIKey: key}
}

func (d Deps) sleep(ctx context.Context, dur time.Duration) bool {
	if d.Sleep != nil {
		if ctx.Err() != nil {
			return false
		}
		d.Sleep(dur)
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(dur):
		return true
	}
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Run dispatches `ayis vast <subcommand>`.
func Run(ctx context.Context, d Deps, args []string, jsonFlag bool, out *output.Out) int {
	sub := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	for _, a := range args {
		if a == "--json" {
			jsonFlag = true
		}
	}
	asJSON := jsonFlag || out.JSON
	switch sub {
	case "status", "list", "ls":
		return d.Status(ctx, asJSON, out)
	case "key":
		return d.Key(ctx, args, out)
	case "search", "offers":
		return d.Search(ctx, args, asJSON, out)
	case "create", "rent", "up":
		return d.Create(ctx, args, out)
	case "start":
		return d.Start(ctx, args, out)
	case "stop":
		return d.Stop(ctx, args, out)
	case "destroy", "rm", "down", "delete":
		return d.Destroy(ctx, args, out)
	case "logs", "log":
		return d.Logs(ctx, args, out)
	}
	out.Die(usage)
	return 1
}

// Key is `ayis vast key [api-key]`: verifies and saves VAST_API_KEY in the OS keychain.
func (d Deps) Key(ctx context.Context, args []string, out *output.Out) int {
	key := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			key = strings.TrimSpace(a)
			break
		}
	}
	if key == "" {
		if !d.Ask.CanAsk() {
			out.Die("usage: ayis vast key <api-key> (get yours at cloud.vast.ai/manage-keys)")
			return 1
		}
		key = strings.TrimSpace(d.Ask.Secret("vast-api-key", "  Vast.ai API key: "))
		if key == "" {
			out.Die("no API key given - nothing changed")
			return 1
		}
	}
	if why := config.Validate("VAST_API_KEY", key); why != "" {
		out.Die("VAST_API_KEY: " + why)
		return 1
	}
	out.Say("verifying Vast.ai API key")
	c := d.Client(key)
	acct, err := c.Verify(ctx)
	if err != nil {
		out.Die("Vast.ai key check failed: " + err.Error())
		return 1
	}
	if err := d.Env.Set("VAST_API_KEY", key); err != nil {
		out.Die("could not save VAST_API_KEY: " + err.Error())
		return 1
	}
	out.LogAs("ok", fmt.Sprintf("saved Vast.ai key for %s (balance $%.2f)", acct.Email, acct.BalanceUSD))
	return 0
}

// StatusDoc is what `ayis vast status --json` prints.
type StatusDoc struct {
	Configured bool            `json:"configured"`
	Valid      bool            `json:"valid"`
	Email      string          `json:"email,omitempty"`
	BalanceUSD float64         `json:"balance_usd"`
	Instances  []InstanceEntry `json:"instances"`
	Error      string          `json:"error,omitempty"`
}

// InstanceEntry joins a Vast.ai instance with its Ayis host record (if registered).
type InstanceEntry struct {
	ID       int     `json:"id"`
	Name     string  `json:"name,omitempty"`
	Label    string  `json:"label,omitempty"`
	State    string  `json:"state"`
	GPU      string  `json:"gpu"`
	DPH      float64 `json:"dph_total"`
	DiskGB   float64 `json:"disk_gb"`
	Location string  `json:"location,omitempty"`
	SSH      string  `json:"ssh,omitempty"`
}

// Status is `ayis vast status [--json]`.
func (d Deps) Status(ctx context.Context, asJSON bool, out *output.Out) int {
	doc := StatusDoc{Instances: []InstanceEntry{}}
	key := d.Env.Get("VAST_API_KEY")
	if key == "" {
		doc.Error = "no Vast.ai API key saved - run: ayis vast key <api-key>"
		if asJSON {
			writeJSON(out, doc)
			return 0
		}
		out.Log(doc.Error)
		return 0
	}
	doc.Configured = true
	c := d.client()
	acct, err := c.Verify(ctx)
	if err != nil {
		doc.Error = err.Error()
		if asJSON {
			writeJSON(out, doc)
			return 0
		}
		if errors.Is(err, vast.ErrUnauthorized) {
			out.Die("Vast.ai API key was rejected - update it with: ayis vast key <api-key>")
			return 1
		}
		out.Die("could not reach Vast.ai: " + err.Error())
		return 1
	}
	doc.Valid, doc.Email, doc.BalanceUSD = true, acct.Email, acct.BalanceUSD
	insts, err := c.Instances(ctx)
	if err != nil {
		doc.Error = err.Error()
		if asJSON {
			writeJSON(out, doc)
			return 0
		}
		out.Die("could not list Vast.ai instances: " + err.Error())
		return 1
	}
	byVastID := d.hostsByVastID()
	for _, in := range insts {
		name := byVastID[strconv.Itoa(in.ID)]
		user := "root"
		if name != "" {
			if u := d.Store.Get(name).Field("user"); u != "" {
				user = u
			}
		}
		doc.Instances = append(doc.Instances, InstanceEntry{
			ID:       in.ID,
			Name:     name,
			Label:    in.Label,
			State:    in.State(),
			GPU:      in.GPUName,
			DPH:      in.DPHTotal,
			DiskGB:   in.DiskSpace,
			Location: in.Geolocation,
			SSH:      in.SSHTarget(user),
		})
	}
	if asJSON {
		writeJSON(out, doc)
		return 0
	}
	_, _ = fmt.Fprintf(out.Stdout, "Vast.ai account: %s (balance $%.2f)\n", doc.Email, doc.BalanceUSD)
	if len(doc.Instances) == 0 {
		_, _ = fmt.Fprintln(out.Stdout, "  no Vast.ai instances running - search nearby VMs: ayis vast search")
		return 0
	}
	for _, x := range doc.Instances {
		label := x.Name
		if label == "" {
			label = x.Label
		}
		if label == "" {
			label = "-"
		}
		_, _ = fmt.Fprintf(out.Stdout, "  %-10d %-16s %-10s %-14s $%.2f/hr  %-18s %s\n",
			x.ID, label, x.State, x.GPU, x.DPH, x.Location, x.SSH)
	}
	return 0
}

// SearchDoc is what `ayis vast search --json` prints.
type SearchDoc struct {
	Offers []vast.Offer `json:"offers"`
	Probed bool         `json:"probed"`
	Error  string       `json:"error,omitempty"`
}

// Search is `ayis vast search [flags] [--json]`.
func (d Deps) Search(ctx context.Context, args []string, asJSON bool, out *output.Out) int {
	f, probe, err := parseSearchFlags(args)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	// Fetch the full candidate pool first so live latency probing can discover
	// nearby hosts before trimming to --limit.
	f.Limit = 0
	offers, err := d.client().Search(ctx, f)
	if err != nil {
		if asJSON {
			writeJSON(out, SearchDoc{Offers: []vast.Offer{}, Error: err.Error()})
			return 0
		}
		out.Die("Vast.ai search failed: " + err.Error())
		return 1
	}
	if probe && len(offers) > 0 && d.Probe != nil {
		if !asJSON {
			out.Log(fmt.Sprintf("measuring live latency across %d Vast.ai VM offers...", min(len(offers), 24)))
		}
		vast.ProbeOffers(ctx, offers, d.Probe, 24)
	}
	if len(offers) > limit {
		offers = offers[:limit]
	}
	if asJSON {
		writeJSON(out, SearchDoc{Offers: offers, Probed: probe})
		return 0
	}
	if len(offers) == 0 {
		_, _ = fmt.Fprintln(out.Stdout, "  no gaming-ready Vast.ai VM offers matched (try loosening --country, --gpu, --max-price or --max-bw-cost)")
		return 0
	}
	_, _ = fmt.Fprintf(out.Stdout, "  %-10s %-16s %6s %8s %9s %8s  %s\n",
		"OFFER ID", "GPU", "PING", "$/HR", "BW $/TB", "UP Mbps", "LOCATION")
	for _, o := range offers {
		ping := "  -"
		if o.PingMS != nil {
			ping = fmt.Sprintf("%4dms", *o.PingMS)
		}
		_, _ = fmt.Fprintf(out.Stdout, "  %-10d %-16s %6s   $%5.2f  $%4.1f/%-4.1f %7.0f  %s\n",
			o.ID, clip(o.GPUName, 16), ping, o.DPH, o.BWUpCostTB, o.BWDownCostTB, o.InetUpMbps, o.Geolocation)
	}
	_, _ = fmt.Fprintln(out.Stdout, "\n  rent & set up: ayis vast create <OFFER_ID>")
	return 0
}

func parseSearchFlags(args []string) (vast.Filter, bool, error) {
	f := vast.Filter{Limit: 20}
	probe := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		need := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s requires a value", a)
			}
			i++
			return args[i], nil
		}
		switch a {
		case "--json":
		case "--no-probe":
			probe = false
		case "--probe":
			probe = true
		case "--unverified":
			f.IncludeUnverified = true
		case "--docker":
			f.AllowDocker = true
		case "--gpu":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			f.GPU = v
		case "--country":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			for _, part := range strings.Split(v, ",") {
				if t := strings.TrimSpace(part); t != "" {
					f.Countries = append(f.Countries, t)
				}
			}
		case "--max-price":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n <= 0 {
				return f, probe, fmt.Errorf("invalid --max-price %q", v)
			}
			f.MaxPriceUSD = n
		case "--max-bw-cost":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return f, probe, fmt.Errorf("invalid --max-bw-cost %q", v)
			}
			if n <= 0 {
				f.MaxBWCostPerTB = -1
			} else {
				f.MaxBWCostPerTB = n
			}
		case "--min-up":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			n, err := strconv.ParseFloat(v, 64)
			if err != nil || n <= 0 {
				return f, probe, fmt.Errorf("invalid --min-up %q", v)
			}
			f.MinUpMbps = n
		case "--disk":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 40 {
				return f, probe, fmt.Errorf("invalid --disk %q (minimum 40 GB)", v)
			}
			f.MinDiskGB = n
		case "--limit":
			v, err := need()
			if err != nil {
				return f, probe, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return f, probe, fmt.Errorf("invalid --limit %q", v)
			}
			f.Limit = n
		default:
			if strings.HasPrefix(a, "-") {
				return f, probe, fmt.Errorf("unknown flag %q for ayis vast search", a)
			}
		}
	}
	return f, probe, nil
}

func (d Deps) hostsByVastID() map[string]string {
	m := map[string]string{}
	for _, name := range d.Store.Names() {
		r := d.Store.Get(name)
		if id := r.Field("vast_id"); id != "" {
			m[id] = name
		}
	}
	return m
}

func writeJSON(out *output.Out, v any) {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintln(out.Stdout, string(b))
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
