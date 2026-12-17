// Package runlog is `ayis log --run <id>`: one action's lines, from everywhere
// they were written - this computer's log (internal/journal), which also holds
// what the box said while ayis watched it, and the cloud watchdog's lines about
// the machine that run launched or started.
package runlog

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/jebin2/ayis/internal/awscfg"
	"github.com/jebin2/ayis/internal/box"
	"github.com/jebin2/ayis/internal/boxlogs"
	"github.com/jebin2/ayis/internal/bucket"
	"github.com/jebin2/ayis/internal/config"
	"github.com/jebin2/ayis/internal/journal"
	"github.com/jebin2/ayis/internal/local"
	"github.com/jebin2/ayis/internal/output"
	wd "github.com/jebin2/ayis/internal/watchdog"
)

var runID = regexp.MustCompile(`^[0-9a-z]{4,32}$`)

// Local is every line of the run in this computer's log, oldest file first.
func Local(path, id string) []string {
	var out []string
	files := []string{}
	for i := journal.Keep - 1; i >= 1; i-- {
		files = append(files, fmt.Sprintf("%s.%d", path, i))
	}
	files = append(files, path)
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			if strings.Contains(sc.Text(), " run="+id+" ") {
				out = append(out, sc.Text())
			}
		}
		_ = fh.Close()
	}
	return out
}

// Logs is what reading the watchdog's lines uses.
type Logs = wd.LogsAPI

// Watchdog is the cloud watchdog's lines carrying the run, from the last days.
func Watchdog(ctx context.Context, logs Logs, host, id string, since time.Time) ([]string, error) {
	r := &wd.Reader{Logs: logs, Host: host}
	evs, err := r.Since(ctx, "run="+id, since)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range evs {
		out = append(out, time.UnixMilli(e.MS).Format("2006-01-02T15:04:05-07:00")+" watchdog | "+strings.TrimPrefix(e.Msg, "ayis-watchdog: "))
	}
	return out, nil
}

// Run is `ayis log --run <id>`.
func Run(ctx context.Context, env *config.Env, get func(string) (string, bool), id string, out *output.Out) int {
	if !runID.MatchString(id) {
		out.Die("usage: ayis log --run <id> - the id the app shows for an action, or a line of ayis's log has")
		return 1
	}
	path := journal.Path(get)
	local := Local(path, id)
	_, _ = fmt.Fprintf(out.Stdout, "==> this computer (%s)\n", path)
	if len(local) == 0 {
		_, _ = fmt.Fprintln(out.Stdout, "    no line of this run")
	}
	for _, l := range local {
		_, _ = fmt.Fprintln(out.Stdout, l)
	}
	_, _ = fmt.Fprintln(out.Stdout, "==> the cloud watchdog, about the machine this run launched or started (last 14 days)")
	cfg, err := awscfg.New(ctx, env.Region())
	if err == nil {
		var lines []string
		if lines, err = Watchdog(ctx, cloudwatchlogs.NewFromConfig(cfg), env.Host(), id, time.Now().AddDate(0, 0, -14)); err == nil {
			if len(lines) == 0 {
				_, _ = fmt.Fprintln(out.Stdout, "    no line of this run")
			}
			for _, l := range lines {
				_, _ = fmt.Fprintln(out.Stdout, l)
			}
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(out.Stdout, "    could not be read: %v\n", err)
	}
	// Also show any saved local VM log bundles (and pull recent ones from S3).
	dir := boxlogs.Dir(get)
	if dir != "" && err == nil {
		if b := archiveBucket(ctx, cfg, env); b != "" {
			_, _ = boxlogs.PullS3(ctx, s3.NewFromConfig(cfg), b, dir, "", 5)
		}
	}
	if files := boxlogs.ListLocal(dir, ""); len(files) > 0 {
		_, _ = fmt.Fprintf(out.Stdout, "==> saved machine log bundles (%s)\n", dir)
		if len(files) > 10 {
			files = files[:10]
		}
		for _, f := range files {
			_, _ = fmt.Fprintf(out.Stdout, "    %s\n", f)
		}
	}
	return 0
}

// Pull is `ayis log pull`: collects diagnostic logs from the live machine (if
// reachable via SSH), its EC2 serial console (if an instance exists), and any
// VM log bundles uploaded to S3 on previous failures or shutdowns, saving all
// of them locally under ~/.local/state/ayis/box-logs/.
func Pull(ctx context.Context, env *config.Env, get func(string) (string, bool), out *output.Out) int {
	dir := boxlogs.Dir(get)
	if dir == "" {
		out.Die("could not determine a local folder for logs")
		return 1
	}
	got := 0
	home, _ := os.UserHomeDir()
	host := env.Host()
	node := env.Get("GAME_TS_NODE")
	if node == "" {
		node = host
	}
	cfg, cfgErr := awscfg.New(ctx, env.Region())
	var ec2c *ec2.Client
	if cfgErr == nil {
		ec2c = ec2.NewFromConfig(cfg)
	}
	bx := box.Box{EC2: ec2c, ID: env.Get("GAME_INSTANCE_ID"), Host: host, Node: node,
		Key: filepath.Join(home, ".ssh", host+".pem"), R: local.Exec{}, TagKey: config.TagKey}
	if p, err := boxlogs.CollectSSH(ctx, func(c context.Context, cmd string) ([]byte, error) {
		return bx.SSH(c, cmd, nil)
	}, dir, host+"-pull", time.Now); err == nil && p != "" {
		out.Echo("saved live machine logs: " + p)
		got++
	}
	if ec2c != nil && bx.ID != "" {
		if text, err := boxlogs.FetchConsole(ctx, ec2c, bx.ID, nil); err == nil && strings.TrimSpace(text) != "" {
			if p, err := boxlogs.SaveConsole(dir, bx.ID, text, nil, time.Now); err == nil {
				out.Echo("saved EC2 console log:   " + p)
				got++
			}
		}
	}
	if cfgErr == nil {
		if b := archiveBucket(ctx, cfg, env); b != "" {
			if saved, err := boxlogs.PullS3(ctx, s3.NewFromConfig(cfg), b, dir, "", 10); err == nil {
				for _, p := range saved {
					out.Echo("saved S3 VM log bundle:  " + p)
					got++
				}
			}
		}
	}
	if got == 0 {
		out.Echo("no live machine or S3 VM log bundles found (local folder: " + dir + ")")
	}
	return 0
}

func archiveBucket(ctx context.Context, cfg aws.Config, env *config.Env) string {
	if b := env.Get("GAME_S3_BUCKET"); b != "" {
		return b
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil || id == nil || aws.ToString(id.Account) == "" {
		return ""
	}
	return bucket.Name(aws.ToString(id.Account), env.Host(), env.Region())
}
