package vastcmd

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jebin2/ayis/internal/output"
	"github.com/jebin2/ayis/internal/ownhost"
	"github.com/jebin2/ayis/internal/vast"
)

// Create is `ayis vast create [offer-id] [flags]`.
func (d Deps) Create(ctx context.Context, args []string, out *output.Out) int {
	if d.Env.Get("VAST_API_KEY") == "" {
		out.Die("no Vast.ai API key saved - run: ayis vast key <api-key>")
		return 1
	}
	var offerID int
	var name, image string
	diskGB := vast.DefaultDiskGB
	noSetup := false
	var searchArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		need := func() (string, bool) {
			if i+1 >= len(args) {
				out.Die(a + " requires a value")
				return "", false
			}
			i++
			return args[i], true
		}
		switch a {
		case "--name":
			v, ok := need()
			if !ok {
				return 1
			}
			name = v
		case "--disk":
			v, ok := need()
			if !ok {
				return 1
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 40 {
				out.Die("invalid --disk (minimum 40 GB)")
				return 1
			}
			diskGB = n
			searchArgs = append(searchArgs, "--disk", v)
		case "--image":
			v, ok := need()
			if !ok {
				return 1
			}
			image = v
		case "--no-setup":
			noSetup = true
		case "--gpu", "--country", "--max-price", "--max-bw-cost", "--min-up":
			v, ok := need()
			if !ok {
				return 1
			}
			searchArgs = append(searchArgs, a, v)
		case "--unverified", "--docker", "--no-probe", "--probe":
			searchArgs = append(searchArgs, a)
		default:
			if strings.HasPrefix(a, "-") {
				out.Die("unknown option " + a + " for ayis vast create")
				return 1
			}
			if offerID == 0 {
				n, err := strconv.Atoi(a)
				if err != nil || n <= 0 {
					out.Die(fmt.Sprintf("invalid offer id %q", a))
					return 1
				}
				offerID = n
			}
		}
	}
	if name != "" {
		if why := ownhost.NameOK(name, d.AWSHost); why != "" {
			out.Die(why)
			return 1
		}
		if d.Store.Get(name).Field("ssh") != "" {
			out.Die(fmt.Sprintf("there is already a machine called '%s'", name))
			return 1
		}
	}

	c := d.client()
	// 1. Ensure Ayis's SSH key exists locally and is registered on Vast.ai.
	out.Say("preparing SSH key for Vast.ai")
	if err := d.Conn.EnsureKey(ctx); err != nil {
		out.Die("could not prepare ayis's SSH key: " + err.Error())
		return 1
	}
	pubBytes, err := os.ReadFile(d.Conn.Key + ".pub")
	if err != nil {
		out.Die("could not read ayis's SSH public key: " + err.Error())
		return 1
	}
	if err := c.EnsureSSHKey(ctx, string(pubBytes)); err != nil {
		out.Die("could not register SSH key on Vast.ai: " + err.Error())
		return 1
	}

	// 2. Pick an offer if the user did not supply an explicit offer ID.
	var picked *vast.Offer
	if offerID == 0 {
		f, probe, err := parseSearchFlags(searchArgs)
		if err != nil {
			out.Die(err.Error())
			return 1
		}
		out.Say("searching for the best nearby Vast.ai GPU VM")
		f.Limit = 0
		offers, err := c.Search(ctx, f)
		if err != nil {
			out.Die("Vast.ai search failed: " + err.Error())
			return 1
		}
		if len(offers) == 0 {
			out.Die("no gaming-ready Vast.ai VM offers matched - run 'ayis vast search' to see available hosts")
			return 1
		}
		if probe && d.Probe != nil {
			vast.ProbeOffers(ctx, offers, d.Probe, 24)
		}
		picked = &offers[0]
		offerID = picked.ID
		pingNote := ""
		if picked.PingMS != nil {
			pingNote = fmt.Sprintf(", %dms ping", *picked.PingMS)
		}
		out.Log(fmt.Sprintf("picked offer %d: %s in %s ($%.2f/hr, bw $%.1f/TB%s)",
			picked.ID, picked.GPUName, picked.Geolocation, picked.DPH, picked.BWUpCostTB, pingNote))
	}

	// 3. Rent the VM.
	out.Say(fmt.Sprintf("renting Vast.ai VM from offer %d (%d GB disk)", offerID, diskGB))
	label := "ayis"
	if name != "" {
		label = "ayis:" + name
	}
	instID, err := c.Create(ctx, offerID, vast.CreateRequest{
		Image:  image,
		DiskGB: diskGB,
		Label:  label,
	})
	if err != nil {
		out.Die("could not rent Vast.ai VM: " + err.Error())
		return 1
	}
	out.Log(fmt.Sprintf("rented Vast.ai instance %d - billing has started", instID))

	// 4. Wait until Vast reports running + SSH endpoint.
	inst, ok := d.waitRunning(ctx, c, instID, out)
	if !ok {
		d.saveLogs(ctx, c, instID, "", "vast-boot-timeout", out)
		out.Die(fmt.Sprintf("Vast.ai instance %d did not reach running state - destroy it to stop billing: ayis vast destroy %d", instID, instID))
		return 1
	}
	rootTarget := inst.SSHTarget("root")
	out.Log(fmt.Sprintf("instance %d is running (%s, %s, $%.2f/hr) at %s",
		instID, inst.GPUName, inst.Geolocation, inst.DPHTotal, rootTarget))

	// 5. Wait for SSH to accept connections, then ensure non-root gaming user.
	if !d.waitSSH(ctx, rootTarget, out) {
		d.saveLogs(ctx, c, instID, "", "vast-ssh-timeout", out)
		out.Die(fmt.Sprintf("SSH on %s did not come up in time - inspect logs or destroy: ayis vast destroy %d", rootTarget, instID))
		return 1
	}
	userTarget, user := d.ensureGamingUser(ctx, rootTarget, out)

	if name == "" {
		name = d.defaultHostName(inst)
	}
	facts := d.Conn.ReadFacts(ctx, userTarget)
	fam := "ubuntu"
	osName := "Linux"
	machineKey := ""
	if facts != nil {
		if f := ownhost.Family(facts); f != "unsupported" {
			fam = f
		}
		if o := facts.Get("os"); o != "" {
			osName = o
		}
		machineKey = ownhost.MachineKey(facts)
	}
	kv := []string{
		"ssh", userTarget,
		"os", osName,
		"family", fam,
		"user", user,
		"provider", "vast",
		"vast_id", strconv.Itoa(instID),
		"vast_gpu", inst.GPUName,
		"vast_dph", fmt.Sprintf("%.3f", inst.DPHTotal),
		"vast_location", inst.Geolocation,
		"vast_disk_gb", strconv.Itoa(diskGB),
	}
	if machineKey != "" {
		kv = append(kv, "machine", machineKey)
	}
	if picked != nil {
		kv = append(kv, "vast_bw_up", fmt.Sprintf("%.2f", picked.BWUpCostTB), "vast_bw_down", fmt.Sprintf("%.2f", picked.BWDownCostTB))
	}
	if err := d.Store.Set(name, kv...); err != nil {
		out.Die("could not save Vast.ai machine in hosts.json: " + err.Error())
		return 1
	}
	out.Log(fmt.Sprintf("registered Vast.ai VM as '%s' (%s)", name, userTarget))

	if noSetup || d.SetupHost == nil {
		out.Log(fmt.Sprintf("next: ayis host setup %s  (to stop billing later: ayis vast destroy %s)", name, name))
		return 0
	}
	rc := d.SetupHost(ctx, name)
	if rc != 0 {
		d.saveLogs(ctx, c, instID, userTarget, "vast-setup-failed", out)
		out.LogAs("warn", fmt.Sprintf("setup did not finish - instance %d is still billing; retry 'ayis host setup %s' or destroy with 'ayis vast destroy %s'", instID, name, name))
	}
	return rc
}

func (d Deps) waitRunning(ctx context.Context, c vast.Client, id int, out *output.Out) (vast.Instance, bool) {
	out.Say(fmt.Sprintf("waiting for Vast.ai instance %d to boot", id))
	deadline := d.now().Add(6 * time.Minute)
	start := d.now()
	for {
		inst, err := c.Instance(ctx, id)
		if err == nil && inst.State() == "running" && inst.SSHTarget("root") != "" {
			out.Wait("vast-boot", "done", "Vast.ai VM booted", int(d.now().Sub(start).Seconds()), 360)
			return inst, true
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			out.Wait("vast-boot", "done", "Vast.ai boot timed out", int(d.now().Sub(start).Seconds()), 360)
			return inst, false
		}
		msg := "provisioning VM"
		if err == nil && inst.State() != "" {
			msg = "state: " + inst.State()
			if inst.StatusMsg != "" {
				msg += " (" + clip(inst.StatusMsg, 60) + ")"
			}
		}
		out.Wait("vast-boot", "wait", msg, int(d.now().Sub(start).Seconds()), 360)
		if !d.sleep(ctx, 5*time.Second) {
			return inst, false
		}
	}
}

func (d Deps) waitSSH(ctx context.Context, target string, out *output.Out) bool {
	out.Say("waiting for SSH on " + target)
	deadline := d.now().Add(3 * time.Minute)
	start := d.now()
	for {
		if _, err := d.Conn.Raw(ctx, target, "true", nil); err == nil {
			out.Wait("vast-ssh", "done", "SSH ready", int(d.now().Sub(start).Seconds()), 180)
			return true
		}
		if d.now().After(deadline) || ctx.Err() != nil {
			out.Wait("vast-ssh", "done", "SSH timed out", int(d.now().Sub(start).Seconds()), 180)
			return false
		}
		out.Wait("vast-ssh", "wait", "waiting for sshd", int(d.now().Sub(start).Seconds()), 180)
		if !d.sleep(ctx, 5*time.Second) {
			return false
		}
	}
}

// ensureGamingUser creates a non-root 'ubuntu' account with passwordless sudo
// and copies root's authorized_keys to it, because Steam and LightDM autologin
// refuse to run as root.
func (d Deps) ensureGamingUser(ctx context.Context, rootTarget string, out *output.Out) (target, user string) {
	const script = `
set -e
if ! id -u ubuntu >/dev/null 2>&1; then
  useradd -m -s /bin/bash -G sudo,video,audio,input,render ubuntu 2>/dev/null || useradd -m -s /bin/bash -G sudo,video,audio ubuntu
fi
echo 'ubuntu ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/ayis-ubuntu
chmod 440 /etc/sudoers.d/ayis-ubuntu
install -d -m 700 -o ubuntu -g ubuntu /home/ubuntu/.ssh
if [ -f /root/.ssh/authorized_keys ]; then
  cp /root/.ssh/authorized_keys /home/ubuntu/.ssh/authorized_keys
  chown ubuntu:ubuntu /home/ubuntu/.ssh/authorized_keys
  chmod 600 /home/ubuntu/.ssh/authorized_keys
fi
`
	if _, err := d.Conn.SSH(ctx, rootTarget, script, nil); err != nil {
		out.LogAs("warn", "could not prepare non-root 'ubuntu' user (continuing as root): "+err.Error())
		return rootTarget, "root"
	}
	uTarget := swapSSHUser(rootTarget, "ubuntu")
	if _, err := d.Conn.Raw(ctx, uTarget, "id -un", nil); err != nil {
		out.LogAs("warn", "ubuntu SSH check failed (continuing as root)")
		return rootTarget, "root"
	}
	return uTarget, "ubuntu"
}

func swapSSHUser(target, user string) string {
	if at := strings.LastIndexByte(target, '@'); at >= 0 {
		return user + target[at:]
	}
	return user + "@" + target
}

func (d Deps) defaultHostName(inst vast.Instance) string {
	base := "vast"
	if inst.Geolocation != "" {
		parts := strings.Split(inst.Geolocation, ",")
		cc := strings.TrimSpace(parts[len(parts)-1])
		if slug := ownhost.NameFrom(cc); slug != "" && len(slug) <= 6 {
			base = "vast-" + slug
		}
	}
	if ownhost.NameOK(base, d.AWSHost) == "" && d.Store.Get(base).Field("ssh") == "" {
		return base
	}
	cand := fmt.Sprintf("%s-%d", base, inst.ID)
	if len(cand) > 38 {
		cand = fmt.Sprintf("vast-%d", inst.ID)
	}
	return cand
}
