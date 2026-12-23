package orbit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/arjenschwarz/orbit/internal/agents"
	"github.com/arjenschwarz/orbit/internal/registry"
	"github.com/arjenschwarz/orbit/internal/testutil"
	"github.com/arjenschwarz/orbit/internal/variants"
)

// taskAgent stands in for a coding agent: each run completes the given tasks,
// one per call, in the folder it was started in. It fails when none are left.
type taskAgent struct {
	*testutil.TestAgent
	tasks []string
	calls int
}

func (a *taskAgent) Run(_ context.Context, opts agents.RunOptions) (*agents.RunResult, error) {
	a.calls++
	if len(a.tasks) == 0 {
		return &agents.RunResult{IsError: true}, errors.New("the agent stopped")
	}
	task := a.tasks[0]
	a.tasks = a.tasks[1:]

	// rune writes only below the folder it is started in.
	cmd := exec.Command("rune", "complete", filepath.Join("specs", "ferry", "tasks.md"), task)
	cmd.Dir = opts.WorkDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, errors.New(string(out))
	}
	return &agents.RunResult{SessionID: opts.SessionID, NumTurns: 1}, nil
}

func (a *taskAgent) Resume(ctx context.Context, _ string, opts agents.RunOptions) (*agents.RunResult, error) {
	return a.Run(ctx, opts)
}

// createSpecRepo makes a git repository with one spec of two phases, and points
// HOME at an empty folder so that the run registry is the test's own.
func createSpecRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("rune"); err != nil {
		t.Skip("rune not installed")
	}
	t.Setenv("HOME", t.TempDir())

	repo := t.TempDir()
	specDir := filepath.Join(repo, "specs", "ferry")
	if err := os.MkdirAll(specDir, 0755); err != nil {
		t.Fatal(err)
	}
	tasks := "# Ferry\n\n## First\n\n- [ ] 1. Lay the keel\n\n## Second\n\n- [ ] 2. Raise the mast\n"
	if err := os.WriteFile(filepath.Join(specDir, "tasks.md"), []byte(tasks), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("**/.orbit/\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"commit", "-q", "-m", "a spec"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo
}

// newVariantOrbit creates an Orbit for a run with versions of the spec in repo.
func newVariantOrbit(t *testing.T, repo string, count int, continueRun bool, agent *taskAgent) *Orbit {
	t.Helper()
	agent.TestAgent = testutil.NewTestAgent(t, "claude-code", testutil.NewScenario().Build())
	resolver := testutil.NewTestAgentResolver()
	resolver.Add("claude-code", agent)

	specDir := filepath.Join(repo, "specs", "ferry")
	o, err := New(Config{
		TasksFile:     filepath.Join(specDir, "tasks.md"),
		LogDir:        filepath.Join(specDir, ".orbit"),
		BranchName:    "main",
		WorkingDir:    repo,
		RepoRoot:      repo,
		SpecDir:       specDir,
		Agent:         "claude-code",
		BranchPrefix:  "orbit-impl",
		VariantCount:  count,
		MaxParallel:   1,
		ContinueRun:   continueRun,
		AgentResolver: resolver,
	})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	t.Cleanup(o.Close)
	return o
}

func variantStatuses(o *Orbit) []variants.VariantStatus {
	var statuses []variants.VariantStatus
	for _, v := range o.variantManager.GetVariantsSnapshot() {
		statuses = append(statuses, v.Status)
	}
	return statuses
}

func TestRunWithVariants_ContinueRunDoesNotAsk(t *testing.T) {
	repo := createSpecRepo(t)

	// The first version is finished and the second stops in its first phase.
	first := &taskAgent{tasks: []string{"1", "2"}}
	if err := newVariantOrbit(t, repo, 2, false, first).Run(); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Standard input is empty in a test, so a question would cancel the run.
	unasked := &taskAgent{}
	if err := newVariantOrbit(t, repo, 2, false, unasked).Run(); err == nil {
		t.Error("a run with an existing run went ahead without an answer")
	}

	second := &taskAgent{tasks: []string{"1", "2"}}
	o := newVariantOrbit(t, repo, 2, true, second)
	if err := o.Run(); err == nil {
		want := []variants.VariantStatus{variants.StatusCompleted, variants.StatusCompleted}
		if got := variantStatuses(o); !slices.Equal(got, want) {
			t.Errorf("statuses after continuing = %v, want %v", got, want)
		}
	} else {
		t.Errorf("continued run: %v", err)
	}
	if second.calls < 2 {
		t.Errorf("the continued run called the agent %d times, want the second version's two phases", second.calls)
	}
}

func TestRunWithVariants_ContinueRunStartsOneWhenThereIsNone(t *testing.T) {
	repo := createSpecRepo(t)

	o := newVariantOrbit(t, repo, 1, true, &taskAgent{tasks: []string{"1", "2"}})
	if err := o.Run(); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if got := variantStatuses(o); !slices.Equal(got, []variants.VariantStatus{variants.StatusCompleted}) {
		t.Errorf("statuses = %v, want one completed", got)
	}
}

// listedAs returns what the run registry holds for one variant of a run.
func listedAs(t *testing.T, o *Orbit, variantID int) *registry.RunEntry {
	t.Helper()
	entry, err := o.registry.Get(o.variantRegistryIDs[variantID])
	if err != nil || entry == nil {
		t.Fatalf("registry entry of variant %d = %v, %v", variantID, entry, err)
	}
	return entry
}

func TestRunWithVariants_RegistryRecordsPhases(t *testing.T) {
	repo := createSpecRepo(t)

	completed := func(number int) registry.Phase {
		return registry.Phase{Number: number, Status: registry.PhaseStatusCompleted, RunCount: 1}
	}

	// The first version is finished and the second stops in its second phase.
	stopped := newVariantOrbit(t, repo, 2, false, &taskAgent{tasks: []string{"1", "2", "1"}})
	if err := stopped.Run(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got, want := listedAs(t, stopped, 1).Phases, []registry.Phase{completed(1), completed(2)}; !slices.Equal(got, want) {
		t.Errorf("phases of the finished version = %v, want %v", got, want)
	}
	second := listedAs(t, stopped, 2)
	if second.Status != registry.StatusFailed {
		t.Errorf("status of the stopped version = %q, want %q", second.Status, registry.StatusFailed)
	}
	if len(second.Phases) != 2 || second.Phases[0] != completed(1) || second.Phases[1].Status != registry.PhaseStatusFailed {
		t.Errorf("phases of the stopped version = %v, want the first completed and the second failed", second.Phases)
	}

	continued := newVariantOrbit(t, repo, 2, true, &taskAgent{tasks: []string{"2"}})
	if err := continued.Run(); err != nil {
		t.Fatalf("continued run: %v", err)
	}
	skipped := listedAs(t, continued, 1)
	if skipped.Status != registry.StatusCompleted || skipped.FinishedAt == nil {
		t.Errorf("the skipped version is listed as %q, finished at %v; want it completed", skipped.Status, skipped.FinishedAt)
	}
	if got, want := listedAs(t, continued, 2).Phases, []registry.Phase{completed(2)}; !slices.Equal(got, want) {
		t.Errorf("phases of the continued version = %v, want %v", got, want)
	}
}
