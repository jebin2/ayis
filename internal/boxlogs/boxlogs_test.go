package boxlogs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func sampleGzip(t *testing.T, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte(body))
	_ = gz.Close()
	return buf.Bytes()
}

func TestCollectSSHSavesArchiveAndStripsLeadingBanner(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "box-logs")
	gz := sampleGzip(t, "hello-logs")
	withBanner := append([]byte("Warning: Permanently added host\n"), gz...)
	now := func() time.Time { return time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC) }
	path, err := CollectSSH(context.Background(), func(_ context.Context, _ string) ([]byte, error) {
		return withBanner, nil
	}, dir, "init-fail/i-0abc", now)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "20261218-010203-init-fail_i-0abc.tar.gz" {
		t.Errorf("unexpected filename: %s", path)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, gz) {
		t.Errorf("saved archive mismatch: err=%v len=%d", err, len(got))
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode=%v want 0600", st.Mode().Perm())
	}
}

type fakeConsole struct{ text string }

func (f fakeConsole) GetConsoleOutput(context.Context, *ec2.GetConsoleOutputInput, ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
	enc := base64.StdEncoding.EncodeToString([]byte(f.text))
	return &ec2.GetConsoleOutputOutput{Output: aws.String(enc)}, nil
}

func TestFetchAndSaveConsoleRedactsSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "box-logs")
	text, err := FetchConsole(context.Background(), fakeConsole{text: "joining tskey-auth-xxxxxxxxxxxx failed"}, "i-0123", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "tskey-auth-xxxxxxxxxxxx") {
		t.Fatalf("secret leaked in console output: %s", text)
	}
	now := func() time.Time { return time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC) }
	p, err := SaveConsole(dir, "i-0123", text, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "[redacted]") {
		t.Errorf("expected redacted console saved: %s", b)
	}
}

type fakeS3 struct {
	objs map[string][]byte
	mods map[string]time.Time
}

func (f fakeS3) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var contents []s3types.Object
	for k := range f.objs {
		t := f.mods[k]
		contents = append(contents, s3types.Object{Key: aws.String(k), LastModified: &t})
	}
	return &s3.ListObjectsV2Output{Contents: contents}, nil
}

func (f fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b := f.objs[aws.ToString(in.Key)]
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func TestPullS3DownloadsNewestAndSkipsExisting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "box-logs")
	t0 := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	s3f := fakeS3{
		objs: map[string][]byte{
			"logs/i-1-20261218-000000-shutdown.tar.gz":   sampleGzip(t, "old"),
			"logs/i-2-20261218-010000-build-fail.tar.gz": sampleGzip(t, "new"),
			"logs/ignore.txt": []byte("skip"),
		},
		mods: map[string]time.Time{
			"logs/i-1-20261218-000000-shutdown.tar.gz":   t0,
			"logs/i-2-20261218-010000-build-fail.tar.gz": t0.Add(time.Hour),
			"logs/ignore.txt": t0.Add(2 * time.Hour),
		},
	}
	saved, err := PullS3(context.Background(), s3f, "ayis-library-123", dir, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || !strings.HasSuffix(saved[0], "s3-i-2-20261218-010000-build-fail.tar.gz") {
		t.Fatalf("unexpected saved list: %v", saved)
	}
	// Running again hits the local cache cleanly.
	saved2, err := PullS3(context.Background(), s3f, "ayis-library-123", dir, "i-2", 5)
	if err != nil || len(saved2) != 1 {
		t.Fatalf("filtered pull: %v %v", saved2, err)
	}
}
