package dispatcher

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hero-coding/internal/config"
	"hero-coding/internal/state"
)

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	sha := run("rev-parse", "HEAD")
	return repo, sha
}

func newTestDispatcher(t *testing.T, repo string) (*Dispatcher, Paths, string) {
	t.Helper()
	root := t.TempDir()
	paths := DefaultPaths(root)
	if err := os.MkdirAll(paths.Inbox, 0o755); err != nil {
		t.Fatal(err)
	}
	storyPath := filepath.Join(paths.Inbox, "us-001.md")
	storyBody := "---\nid: us-001\ntitle: Test story\n---\n\nDo something.\n"
	if err := os.WriteFile(storyPath, []byte(storyBody), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"test": {
				Name:         "test",
				BaseURL:      "http://127.0.0.1:1",
				APIKey:       "test-key",
				DefaultModel: "test-model",
			},
		},
		Roles: map[string]config.RoleAssignment{
			"worker":   {Provider: "test"},
			"reviewer": {Provider: "test"},
		},
		Target: config.TargetConfig{
			Repo:    repo,
			BaseRef: "main",
		},
		MaxRetries: 1,
	}
	d, err := New(cfg, paths)
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}
	return d, paths, storyPath
}

func TestRunOnce_ResumePreflightCanceledPreservesStateAndWorktree(t *testing.T) {
	repo, baseSha := initTestRepo(t)
	d, paths, storyPath := newTestDispatcher(t, repo)

	branch := "hero/us-001"
	_, wtPath, err := prepareWorktree(context.Background(), prepareOpts{
		repo:      repo,
		baseRef:   "main",
		branch:    branch,
		storyKey:  "us-001",
		worktrees: paths.Worktrees,
	})
	if err != nil {
		t.Fatalf("prepareWorktree: %v", err)
	}

	prior := &state.Stats{
		StoryID:      "us-001",
		StoryTitle:   "Test story",
		Branch:       branch,
		BaseRef:      "main",
		BaseSha:      baseSha,
		WorktreePath: wtPath,
		FinalStatus:  "running",
	}
	if err := state.Write(paths.StateDir, "us-001", prior); err != nil {
		t.Fatalf("state.Write: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = d.RunOnce(ctx, storyPath)
	if err == nil {
		t.Fatal("expected error from canceled RunOnce, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got: %v", err)
	}

	// State must still be intact on disk.
	loaded, err := state.Load(paths.StateDir, "us-001")
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected interrupted state to be preserved on context cancellation, but it was cleared")
	}
	if loaded.BaseSha != baseSha || loaded.WorktreePath != wtPath || loaded.FinalStatus != "running" {
		t.Fatalf("unexpected state after cancellation: %+v", loaded)
	}

	// Branch and worktree must still exist.
	if !isWorktreeOnBranch(context.Background(), wtPath, branch) {
		t.Fatalf("expected worktree %s on branch %s to be preserved", wtPath, branch)
	}
}

func TestRunOnce_ResumePreflightCancelDuringGitRevParsePreservesState(t *testing.T) {
	repo, baseSha := initTestRepo(t)
	d, paths, storyPath := newTestDispatcher(t, repo)

	branch := "hero/us-001"
	_, wtPath, err := prepareWorktree(context.Background(), prepareOpts{
		repo:      repo,
		baseRef:   "main",
		branch:    branch,
		storyKey:  "us-001",
		worktrees: paths.Worktrees,
	})
	if err != nil {
		t.Fatalf("prepareWorktree: %v", err)
	}

	prior := &state.Stats{
		StoryID:      "us-001",
		StoryTitle:   "Test story",
		Branch:       branch,
		BaseRef:      "main",
		BaseSha:      baseSha,
		WorktreePath: wtPath,
		FinalStatus:  "running",
	}
	if err := state.Write(paths.StateDir, "us-001", prior); err != nil {
		t.Fatalf("state.Write: %v", err)
	}

	// Shadow git with a wrapper that sleeps during rev-parse --verify so the context
	// expires mid-command (causing exec.CommandContext to kill git with a signal).
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}
	fakeBin := t.TempDir()
	wrapper := "#!/bin/sh\nif [ \"$1\" = \"rev-parse\" ] && [ \"$2\" = \"--verify\" ]; then\n  exec sleep 5\nfi\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	_, err = d.RunOnce(ctx, storyPath)
	if err == nil {
		t.Fatal("expected deadline exceeded error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}

	loaded, err := state.Load(paths.StateDir, "us-001")
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected interrupted state to be preserved on mid-preflight cancellation, but it was cleared")
	}
	if !isWorktreeOnBranch(context.Background(), wtPath, branch) {
		t.Fatalf("expected worktree %s on branch %s to be preserved", wtPath, branch)
	}
}

func TestRunOnce_ResumePreflightMissingBaseShaClearsStaleState(t *testing.T) {
	repo, _ := initTestRepo(t)
	d, paths, storyPath := newTestDispatcher(t, repo)

	prior := &state.Stats{
		StoryID:      "us-001",
		StoryTitle:   "Test story",
		Branch:       "hero/us-001",
		BaseRef:      "main",
		BaseSha:      "0000000000000000000000000000000000000000",
		WorktreePath: filepath.Join(paths.Worktrees, "us-001"),
		FinalStatus:  "running",
	}
	if err := state.Write(paths.StateDir, "us-001", prior); err != nil {
		t.Fatalf("state.Write: %v", err)
	}

	// RunOnce will clear the stale state, create a fresh worktree, write fresh state,
	// and then fail when contacting the dummy LLM endpoint.
	_, err := d.RunOnce(context.Background(), storyPath)
	if err == nil {
		t.Fatal("expected worker error against dummy LLM endpoint")
	}

	loaded, err := state.Load(paths.StateDir, "us-001")
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected fresh state to be written after clearing stale state")
	}
	if loaded.BaseSha == prior.BaseSha {
		t.Fatalf("expected stale BaseSha %s to be replaced on fresh start", prior.BaseSha)
	}
}
