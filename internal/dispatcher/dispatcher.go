// Package dispatcher orchestrates one or more user-story rounds:
// worker → verifier → reviewer, with worktree management and resumable state.
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"hero-coding/internal/config"
	"hero-coding/internal/reviewer"
	"hero-coding/internal/role"
	"hero-coding/internal/state"
	"hero-coding/internal/story"
	"hero-coding/internal/verifier"
	"hero-coding/internal/worker"
)

var safeKey = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// Paths bundles the on-disk layout the dispatcher reads/writes.
type Paths struct {
	Root      string
	Inbox     string
	Done      string
	Runs      string
	StateDir  string
	Worktrees string
	Traces    string
}

// DefaultPaths derives the standard layout under root.
func DefaultPaths(root string) Paths {
	return Paths{
		Root:      root,
		Inbox:     filepath.Join(root, "inbox"),
		Done:      filepath.Join(root, "done"),
		Runs:      filepath.Join(root, "runs"),
		StateDir:  filepath.Join(root, "runs", "state"),
		Worktrees: filepath.Join(root, "worktrees"),
		Traces:    filepath.Join(root, "runs", "traces"),
	}
}

// Dispatcher executes stories. Construct once, reuse across stories.
type Dispatcher struct {
	cfg         *config.Config
	paths       Paths
	roles       role.Roles
	worker      *worker.Worker
	workerCfg   config.LLMConfig
	reviewerCfg config.LLMConfig
	log         *slog.Logger
}

// New builds a Dispatcher using role.Defaults(). Use NewWithRoles to
// override individual roles (e.g. swap in a stricter Worker prompt or
// pin a specific model per role).
func New(cfg *config.Config, paths Paths) (*Dispatcher, error) {
	return NewWithRoles(cfg, paths, role.Defaults())
}

func NewWithRoles(cfg *config.Config, paths Paths, roles role.Roles) (*Dispatcher, error) {
	workerCfg, err := cfg.LLMFor("worker")
	if err != nil {
		return nil, err
	}
	reviewerCfg, err := cfg.LLMFor("reviewer")
	if err != nil {
		return nil, err
	}
	return &Dispatcher{
		cfg:         cfg,
		paths:       paths,
		roles:       roles,
		worker:      worker.New(workerCfg, roles.Worker),
		workerCfg:   workerCfg,
		reviewerCfg: reviewerCfg,
		log:         slog.Default(),
	}, nil
}

// canResume checks every precondition that must hold before we can trust
// `prior` and continue from a half-finished run. Returns an empty string
// when the resume is safe, or a short reason describing why not.
//
// Things that can invalidate state between runs:
//   - operator ran scripts/setup-target.sh, nuking .git and re-seeding
//     (state.BaseSha vanishes from the new commit graph)
//   - operator did `git reset --hard <earlier>` or a force-pushed remote
//   - operator manually deleted the target repo and re-cloned
//
// The setup-target.sh script also wipes runs/state/ for the common case,
// so this function is the dispatcher-side belt for any path that did not
// run that script.
func (d *Dispatcher) canResume(ctx context.Context, prior *state.Stats) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, err := git(ctx, d.cfg.Target.Repo, "rev-parse", "--verify", prior.BaseSha+"^{commit}"); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", err
		}
		return fmt.Sprintf("baseSha %s no longer exists in target repo: %v", prior.BaseSha, err), nil
	}
	return "", nil
}

// RunOnce processes a single story file end-to-end.
func (d *Dispatcher) RunOnce(ctx context.Context, storyPath string) (*state.Stats, error) {
	s, err := story.Parse(storyPath)
	if err != nil {
		return nil, fmt.Errorf("parse story: %w", err)
	}
	sid := s.ID()
	branch := "hero/" + sid
	storyKey := safeKey.ReplaceAllString(sid, "_")

	prior, err := state.Load(d.paths.StateDir, storyKey)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	resume := prior != nil && prior.FinalStatus == "running"

	if resume {
		reason, err := d.canResume(ctx, prior)
		if err != nil {
			return prior, fmt.Errorf("resume preflight: %w", err)
		}
		if reason != "" {
			d.log.Warn("resume preconditions failed — discarding stale state and starting fresh",
				"reason", reason)
			_ = state.Clear(d.paths.StateDir, storyKey)
			prior = nil
			resume = false
		}
	}

	var stats *state.Stats
	var baseSha, worktreePath string
	startRound := 1
	var lastFeedback string

	defer func() {
		// Cleanup worktree unless the run is mid-flight (kept for resume).
		if worktreePath == "" {
			return
		}
		if stats == nil || stats.FinalStatus != "running" {
			cleanupWorktree(context.Background(), d.cfg.Target.Repo, worktreePath)
		}
	}()

	if resume {
		stats = prior
		if stats.Verifications == nil {
			stats.Verifications = []state.VerifierRecord{}
		}
		baseSha = prior.BaseSha
		worktreePath = prior.WorktreePath
		startRound = len(prior.Reviews) + 1
		if len(prior.Reviews) > 0 {
			lastFeedback = prior.Reviews[len(prior.Reviews)-1].Summary
		}
		d.log.Info("resuming story", "id", sid, "from_round", startRound)

		if !isWorktreeOnBranch(ctx, worktreePath, branch) {
			d.log.Warn("worktree missing/broken — rebuilding", "base", baseSha)
			_, wt, err := prepareWorktree(ctx, prepareOpts{
				repo: d.cfg.Target.Repo, baseRef: baseSha, branch: branch,
				storyKey: storyKey, worktrees: d.paths.Worktrees,
			})
			if err != nil {
				return nil, fmt.Errorf("rebuild worktree: %w", err)
			}
			worktreePath = wt
			stats.WorktreePath = wt
		} else if rescued, _ := rescueDirtyTree(ctx, worktreePath); rescued {
			d.log.Info("committed dirty changes from interrupted round")
		}
	} else {
		if prior != nil {
			_ = state.Clear(d.paths.StateDir, storyKey)
		}
		d.log.Info("starting story", "id", sid, "title", s.Frontmatter.Title)
		bs, wt, err := prepareWorktree(ctx, prepareOpts{
			repo: d.cfg.Target.Repo, baseRef: d.cfg.Target.BaseRef, branch: branch,
			storyKey: storyKey, worktrees: d.paths.Worktrees,
		})
		if err != nil {
			return nil, fmt.Errorf("prepare worktree: %w", err)
		}
		baseSha, worktreePath = bs, wt
		stats = &state.Stats{
			StoryID: sid, StoryTitle: s.Frontmatter.Title,
			Branch: branch, BaseRef: d.cfg.Target.BaseRef, BaseSha: baseSha,
			WorktreePath: worktreePath,
			Worker:       state.WorkerRef{BaseURL: d.workerCfg.BaseURL, Model: d.workerCfg.Model},
			Reviewer:     state.ReviewerRef{BaseURL: d.reviewerCfg.BaseURL, Model: d.reviewerCfg.Model},
			StartedAt:    state.NowISO(),
			WorkerRuns:   []state.WorkerRunStats{},
			Verifications: []state.VerifierRecord{},
			Reviews:      []state.ReviewRecord{},
			FinalStatus:  "running",
		}
		if err := state.Write(d.paths.StateDir, storyKey, stats); err != nil {
			return nil, err
		}
	}

	limit := d.cfg.MaxRetries
	if s.Frontmatter.MaxRetries != nil {
		limit = *s.Frontmatter.MaxRetries
	}
	outerStart := time.Now()

	for round := startRound; round <= limit; round++ {
		d.log.Info("round", "n", round, "limit", limit)
		w, err := d.worker.Run(ctx, worker.Options{
			Story: s, TargetRepo: worktreePath, Round: round,
			CaptainFeedback: lastFeedback,
			TraceDir:        d.paths.Traces,
		})
		if err != nil {
			return stats, fmt.Errorf("worker round %d: %w", round, err)
		}
		stats.WorkerRuns = append(stats.WorkerRuns, w)
		d.log.Info("worker done", "wall_ms", w.WallMs, "tools", w.ToolUseTotal, "kill", w.KillReason)

		if _, err := autoRescueCommit(ctx, worktreePath, round, s.Frontmatter.Scope); err != nil {
			d.log.Warn("auto-rescue failed", "err", err)
		}

		v, err := verifier.Run(ctx, verifier.Options{
			Story: s, TargetRepo: worktreePath, Round: round,
			DefaultCommands: d.cfg.DefaultVerifyCommands,
			Timeout:         d.cfg.VerifyTimeout, LogsDir: d.paths.Runs,
		})
		if err != nil {
			return stats, fmt.Errorf("verifier round %d: %w", round, err)
		}
		stats.Verifications = append(stats.Verifications, v)

		rv, err := reviewer.Run(ctx, reviewer.Options{
			Story: s, Reviewer: d.reviewerCfg, Role: d.roles.Reviewer,
			TargetRepo: worktreePath,
			BaseRef:    baseSha, Round: round, Verifier: v,
		})
		if err != nil {
			return stats, fmt.Errorf("reviewer round %d: %w", round, err)
		}
		stats.Reviews = append(stats.Reviews, rv)
		d.log.Info("reviewer", "verdict", rv.Verdict, "summary", truncate(rv.Summary, 120))

		if rv.Verdict == state.VerdictChangesRequested {
			feedback := reviewer.FormatFeedback(rv)
			if !v.Skipped && rv.ShortCircuited {
				// Verifier short-circuit: surface the failed-test summary directly.
				feedback = rv.Summary + "\n\n" + verifier.Summarize(v)
			}
			lastFeedback = feedback
			if err := story.AppendReviewerFeedback(storyPath, round, feedback); err != nil {
				d.log.Warn("append reviewer feedback failed", "err", err)
			}
		}
		commits, _ := countCommits(ctx, worktreePath, baseSha)
		stats.Commits = commits
		_ = state.Write(d.paths.StateDir, storyKey, stats)

		if rv.Verdict == state.VerdictApproved {
			stats.FinalStatus = "done"
			break
		}
	}

	if stats.FinalStatus == "running" {
		stats.FinalStatus = "gave_up"
	}
	stats.FinishedAt = state.NowISO()
	stats.TotalWallMs += time.Since(outerStart).Milliseconds()
	_ = state.Write(d.paths.StateDir, storyKey, stats)

	runFile, err := state.WriteRun(d.paths.Runs, stats)
	if err != nil {
		return stats, err
	}
	d.log.Info("done", "status", stats.FinalStatus, "commits", stats.Commits, "wall_ms", stats.TotalWallMs, "log", runFile)

	if stats.FinalStatus == "done" {
		if err := os.MkdirAll(d.paths.Done, 0o755); err != nil {
			return stats, err
		}
		dest := filepath.Join(d.paths.Done, filepath.Base(storyPath))
		if err := os.Rename(storyPath, dest); err != nil {
			d.log.Warn("move story to done failed", "err", err)
		}
	}
	return stats, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
