package vastcmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jebin2/ayis/internal/boxlogs"
	"github.com/jebin2/ayis/internal/output"
	"github.com/jebin2/ayis/internal/vast"
)

// resolveRef maps a machine name (from hosts.json) or numeric Vast instance ID
// to (hostName, vastID, sshTarget).
func (d Deps) resolveRef(ref string) (name string, id int, sshTarget string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", 0, "", fmt.Errorf("missing machine name or Vast.ai instance ID")
	}
	if rec := d.Store.Get(ref); rec.Field("vast_id") != "" {
		n, perr := strconv.Atoi(rec.Field("vast_id"))
		if perr != nil || n <= 0 {
			return "", 0, "", fmt.Errorf("machine '%s' has invalid vast_id %q", ref, rec.Field("vast_id"))
		}
		return ref, n, rec.Field("ssh"), nil
	}
	if n, perr := strconv.Atoi(ref); perr == nil && n > 0 {
		for _, hn := range d.Store.Names() {
			r := d.Store.Get(hn)
			if r.Field("vast_id") == ref {
				return hn, n, r.Field("ssh"), nil
			}
		}
		return "", n, "", nil
	}
	return "", 0, "", fmt.Errorf("no Vast.ai machine named '%s' (run: ayis vast status)", ref)
}

// Start is `ayis vast start <name|id>`.
func (d Deps) Start(ctx context.Context, args []string, out *output.Out) int {
	ref := firstPositional(args)
	name, id, _, err := d.resolveRef(ref)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	c := d.client()
	out.Say(fmt.Sprintf("starting Vast.ai instance %d", id))
	if err := c.SetState(ctx, id, "running"); err != nil {
		out.Die("could not start Vast.ai instance: " + err.Error())
		return 1
	}
	inst, ok := d.waitRunning(ctx, c, id, out)
	if !ok {
		out.Die(fmt.Sprintf("Vast.ai instance %d did not come back up - check: ayis vast status", id))
		return 1
	}
	user := "ubuntu"
	if name != "" {
		if u := d.Store.Get(name).Field("user"); u != "" {
			user = u
		}
		if t := inst.SSHTarget(user); t != "" {
			_ = d.Store.Set(name, "ssh", t)
			out.Log(fmt.Sprintf("updated '%s' SSH endpoint to %s", name, t))
		}
	}
	out.LogAs("ok", fmt.Sprintf("Vast.ai instance %d is running", id))
	return 0
}

// Stop is `ayis vast stop <name|id>`: pulls logs locally, then pauses compute billing.
func (d Deps) Stop(ctx context.Context, args []string, out *output.Out) int {
	ref := firstPositional(args)
	name, id, sshTarget, err := d.resolveRef(ref)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	c := d.client()
	d.saveLogs(ctx, c, id, sshTarget, "vast-stop", out)
	out.Say(fmt.Sprintf("stopping Vast.ai instance %d (compute billing stops; disk storage still bills until destroyed)", id))
	if err := c.SetState(ctx, id, "stopped"); err != nil {
		out.Die("could not stop Vast.ai instance: " + err.Error())
		return 1
	}
	label := ref
	if name != "" {
		label = name
	}
	out.LogAs("ok", fmt.Sprintf("stopped %s (instance %d) - to end all billing: ayis vast destroy %s", label, id, label))
	return 0
}

// Destroy is `ayis vast destroy <name|id>`: pulls logs locally, terminates the
// Vast.ai contract so all billing stops, and forgets the host from hosts.json.
func (d Deps) Destroy(ctx context.Context, args []string, out *output.Out) int {
	ref := firstPositional(args)
	name, id, sshTarget, err := d.resolveRef(ref)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	c := d.client()
	d.saveLogs(ctx, c, id, sshTarget, "vast-destroy", out)
	out.Say(fmt.Sprintf("destroying Vast.ai instance %d (ending all compute and storage billing)", id))
	if err := c.Destroy(ctx, id); err != nil {
		out.Die("could not destroy Vast.ai instance: " + err.Error())
		return 1
	}
	if name != "" {
		if err := d.Store.Forget(name); err != nil {
			out.LogAs("warn", "instance destroyed on Vast.ai, but could not remove '"+name+"' from hosts.json: "+err.Error())
		}
	}
	out.LogAs("ok", fmt.Sprintf("Vast.ai instance %d destroyed - billing has ended", id))
	return 0
}

// Logs is `ayis vast logs <name|id>`: saves redacted VM logs locally.
func (d Deps) Logs(ctx context.Context, args []string, out *output.Out) int {
	ref := firstPositional(args)
	_, id, sshTarget, err := d.resolveRef(ref)
	if err != nil {
		out.Die(err.Error())
		return 1
	}
	c := d.client()
	if sshTarget == "" {
		if inst, ierr := c.Instance(ctx, id); ierr == nil {
			sshTarget = inst.SSHTarget("ubuntu")
		}
	}
	if !d.saveLogs(ctx, c, id, sshTarget, "vast-pull", out) {
		out.Die(fmt.Sprintf("could not pull logs for Vast.ai instance %d over SSH or Vast API", id))
		return 1
	}
	return 0
}

func (d Deps) saveLogs(ctx context.Context, c vast.Client, id int, sshTarget, reason string, out *output.Out) bool {
	if d.LogsDir == "" {
		return false
	}
	label := fmt.Sprintf("vast-%d", id)
	if sshTarget != "" {
		lctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		run := func(cctx context.Context, cmd string) ([]byte, error) {
			return d.Conn.SSH(cctx, sshTarget, cmd, nil)
		}
		path, err := boxlogs.CollectSSH(lctx, run, d.LogsDir, label+"-"+reason, d.now)
		cancel()
		if err == nil {
			out.Log("saved VM logs locally: " + path)
			return true
		}
	}
	// Fallback when SSH is down: ask Vast.ai's API for the instance logs.
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	text, err := c.RequestLogs(lctx, id, 400)
	cancel()
	if err != nil || strings.TrimSpace(text) == "" {
		return false
	}
	path, err := boxlogs.SaveConsole(d.LogsDir, label+"-"+reason, text, nil, d.now)
	if err != nil {
		return false
	}
	out.Log("saved Vast.ai instance logs locally: " + path)
	return true
}

func firstPositional(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}
