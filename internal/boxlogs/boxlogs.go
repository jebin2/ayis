// Package boxlogs retrieves and persists VM diagnostic logs onto the user's
// machine (~/.local/state/ayis/box-logs/) so failures on a disposable EC2 box
// or own server remain debuggable even after the machine is stopped or deleted.
//
// Three retrieval paths, in order of richness:
//  1. Live SSH pull (`CollectSSH`): runs /usr/local/bin/ayis-collect-logs --stdout
//     (with an inline fallback for older boxes) and saves a .tar.gz locally.
//  2. EC2 serial console (`SaveConsole`): when Tailscale/SSH never comes up,
//     saves redacted GetConsoleOutput locally.
//  3. S3 log backup (`PullS3`): downloads compact .tar.gz bundles that the VM
//     uploaded to s3://<bucket>/logs/ on build failure, idle shutdown, or OS shutdown.
package boxlogs

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jebin2/ayis/internal/journal"
)

// Keep is how many local VM log bundles/console dumps to retain before pruning.
var Keep = 20

var safeLabel = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Dir is where VM log bundles live on this computer, beside ayis.log.
func Dir(get func(string) (string, bool)) string {
	p := journal.Path(get)
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "box-logs")
}

func cleanLabel(label string) string {
	s := safeLabel.ReplaceAllString(strings.TrimSpace(label), "_")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "box"
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// collectCmd runs the installed collector if present, otherwise packs the core
// build/bootstrap/Sunshine/library logs directly so even older boxes work.
const collectCmd = `if [ -x /usr/local/bin/ayis-collect-logs ]; then sudo -n /usr/local/bin/ayis-collect-logs --stdout 2>/dev/null || /usr/local/bin/ayis-collect-logs --stdout; else ` +
	`T=$(mktemp -d); trap 'rm -rf "$T"' EXIT; ` +
	`sudo -n cp /var/log/ayis-bootstrap.log "$T/" 2>/dev/null || true; ` +
	`sudo -n cp -r /var/log/ayis-build "$T/build" 2>/dev/null || true; ` +
	`cp ~/steam-prewarm.log "$T/" 2>/dev/null || true; ` +
	`cp ~/.config/sunshine/sunshine.log "$T/" 2>/dev/null || true; ` +
	`sudo -n journalctl -u ayis-build.service -u ayis-library-restore.service -u ayis-library-shutdown.service -u scratch-disk.service -n 300 --no-pager > "$T/journal.log" 2>/dev/null || true; ` +
	`journalctl --user -u app-dev.lizardbyte.app.Sunshine -u sunshine -n 300 --no-pager > "$T/sunshine-user.log" 2>/dev/null || true; ` +
	`tar -czf - -C "$T" . 2>/dev/null; fi`

// CollectSSH pulls a diagnostic .tar.gz from a reachable machine over SSH and
// saves it into dir. Bounded by a 20s timeout if ctx has no shorter deadline.
func CollectSSH(ctx context.Context, ssh func(context.Context, string) ([]byte, error), dir, label string, now func() time.Time) (string, error) {
	if ssh == nil || dir == "" {
		return "", errors.New("no destination for machine logs")
	}
	if now == nil {
		now = time.Now
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := ssh(cctx, collectCmd)
	if err != nil {
		return "", err
	}
	// Verify gzip magic bytes (0x1f 0x8b) so SSH warning banners aren't saved as corrupt archives.
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		if idx := findGzipHeader(data); idx >= 0 {
			data = data[idx:]
		} else {
			return "", errors.New("machine did not return a valid log archive")
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s.tar.gz", now().UTC().Format("20060102-150405"), cleanLabel(label))
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return "", err
	}
	prune(dir)
	return dst, nil
}

func findGzipHeader(b []byte) int {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0x1f && b[i+1] == 0x8b {
			return i
		}
	}
	return -1
}

// ConsoleAPI is the EC2 call used to read serial console output when SSH is unreachable.
type ConsoleAPI interface {
	GetConsoleOutput(context.Context, *ec2.GetConsoleOutputInput, ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error)
}

// FetchConsole reads EC2 GetConsoleOutput (decoded and redacted) for an instance.
func FetchConsole(ctx context.Context, api ConsoleAPI, instanceID string, secrets []string) (string, error) {
	if api == nil || instanceID == "" {
		return "", errors.New("no instance to read console output from")
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := api.GetConsoleOutput(cctx, &ec2.GetConsoleOutputInput{InstanceId: aws.String(instanceID)})
	if err != nil {
		return "", err
	}
	if out == nil || out.Output == nil || *out.Output == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(*out.Output)
	if err != nil {
		return "", err
	}
	return journal.Redact(string(raw), secrets), nil
}

// SaveConsole writes redacted EC2 serial console output to dir and prunes old files.
func SaveConsole(dir, label, text string, secrets []string, now func() time.Time) (string, error) {
	if dir == "" || strings.TrimSpace(text) == "" {
		return "", errors.New("nothing to save")
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s-console.log", now().UTC().Format("20060102-150405"), cleanLabel(label))
	dst := filepath.Join(dir, name)
	if err := os.WriteFile(dst, []byte(journal.Redact(text, secrets)), 0o600); err != nil {
		return "", err
	}
	prune(dir)
	return dst, nil
}

// S3API is the S3 subset used to retrieve VM-uploaded log bundles from s3://<bucket>/logs/.
type S3API interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// PullS3 downloads recent VM log bundles from s3://<bucket>/logs/ into dir.
// If match is non-empty, only keys containing match are downloaded; otherwise the
// newest limit (default 5) bundles are fetched. Already-downloaded files are skipped.
func PullS3(ctx context.Context, api S3API, bucket, dir, match string, limit int) ([]string, error) {
	if api == nil || bucket == "" || dir == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	type item struct {
		key string
		mod time.Time
	}
	var found []item
	var token *string
	for {
		out, err := api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(bucket),
			Prefix:            aws.String("logs/"),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, err
		}
		for _, o := range out.Contents {
			k := aws.ToString(o.Key)
			if !strings.HasSuffix(k, ".tar.gz") {
				continue
			}
			if match != "" && !strings.Contains(k, match) {
				continue
			}
			found = append(found, item{key: k, mod: aws.ToTime(o.LastModified)})
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	sort.Slice(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
	if len(found) > limit {
		found = found[:limit]
	}
	if len(found) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var saved []string
	for _, it := range found {
		base := filepath.Base(it.key)
		dst := filepath.Join(dir, "s3-"+base)
		if _, err := os.Stat(dst); err == nil {
			saved = append(saved, dst)
			continue
		}
		obj, err := api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(it.key)})
		if err != nil {
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(obj.Body, 16<<20))
		_ = obj.Body.Close()
		if rerr != nil || len(data) == 0 {
			continue
		}
		if os.WriteFile(dst, data, 0o600) == nil {
			saved = append(saved, dst)
		}
	}
	prune(dir)
	return saved, nil
}

// ListLocal lists saved local VM log files in dir (newest first), optionally filtered by substr.
func ListLocal(dir, match string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type f struct {
		path string
		mod  time.Time
	}
	var list []f
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if match != "" && !strings.Contains(e.Name(), match) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, f{path: filepath.Join(dir, e.Name()), mod: info.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })
	out := make([]string, len(list))
	for i, it := range list {
		out[i] = it.path
	}
	return out
}

func prune(dir string) {
	files := ListLocal(dir, "")
	if len(files) <= Keep {
		return
	}
	for _, old := range files[Keep:] {
		_ = os.Remove(old)
	}
}
