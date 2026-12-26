package dispatcher

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hero-coding/internal/config"
)

func TestRunOnce_RejectsZeroMaxRetriesBeforeSetup(t *testing.T) {
	paths := DefaultPaths(t.TempDir())
	path := filepath.Join(paths.Root, "us-x.md")
	if err := os.WriteFile(path, []byte("---\nid: us-x\ntitle: Demo\nmax_retries: 0\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An invalid override must fail before the dispatcher needs a target repository.
	d := Dispatcher{
		cfg:   &config.Config{MaxRetries: 3, Target: config.TargetConfig{Repo: filepath.Join(paths.Root, "missing")}},
		paths: paths,
		log:   slog.Default(),
	}
	stats, err := d.RunOnce(context.Background(), path)
	if stats != nil || err == nil || !strings.Contains(err.Error(), "frontmatter.max_retries") {
		t.Fatalf("expected a max_retries error and no run, got stats=%+v err=%v", stats, err)
	}
	for _, dir := range []string{paths.Worktrees, paths.Runs} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("expected %s to be absent, got %v", dir, err)
		}
	}
}
