# Agent Execution Pattern

## Shared Executor (`internal/agents/executor.go`)

All 5 agents delegate CLI command execution to `agents.Execute()`. This function handles the mechanical parts that were previously duplicated across all agents:

1. Create `exec.CommandContext` with the CLI path and args
2. Set working directory (if provided)
3. Merge environment variables with `os.Environ()` (only when env map is non-empty)
4. Capture stdout/stderr into buffers, set stdin=nil
5. Time the execution (wall clock)
6. Extract exit code from `*exec.ExitError` (or -1 for non-exit errors like command-not-found)

## Process Groups and Interrupts

On Unix, `Execute()` starts each agent in its own process group (`procgroup_unix.go`) and `cmd.Cancel` kills the whole group. Two consequences:

- A terminal Ctrl+C is delivered to the foreground process group, which is now Orbit alone. Without this the agent CLI receives the SIGINT directly, whatever Orbit decides.
- Cancelling the context (timeout or interrupt) also kills what the agent started, such as `make test` and `xcodebuild`. Killing only the CLI leaves those running against the worktree.

Variant runs use two contexts (`runWithVariants` in `internal/orbit/variants.go`). `stopPhasesCtx` ends on the first interrupt and is what the between-variant and between-phase checks read (`o.stopPhases(ctx)`). The context passed to agents is detached from `shutdownCtx` and ends only on a second interrupt, which a separate `signal.Notify` channel catches because `signal.NotifyContext` swallows signals after its first. A variant waiting out a usage limit when the first interrupt arrives keeps waiting and then runs its phase; the second interrupt ends the wait. Single-run mode still cancels the agent on the first interrupt.

## Agent Responsibilities

Each agent still owns:
- **Arg building** (`buildArgs()`) — agent-specific CLI flags, prompt placement, resume handling
- **Post-processing** — parsing output, extracting costs, validating JSON

## Per-Agent Post-Processing

| Agent | Post-processing |
|-------|----------------|
| Claude Code | Parse JSON output for session ID, cost, turns, errors; override duration from API response |
| Codex | None by default; when `--json` is in the args (e.g. via `extra-args`), `parseEvents` counts completed turns, marks `turn.failed`/top-level `error` events as `IsError` even on exit 0, and keeps the stream as `RawJSON`. Item-level tool errors are not failures |
| Kiro | Query SQLite for session credits via `extractSessionCredits()` |
| Copilot | `ParseUsage()` on combined stdout/stderr for premium requests, tokens, durations |
| OpenCode | Validate JSON output, detect errors from empty/invalid JSON |

## Local Models Are Agent Aliases

A local model (e.g. LM Studio) is a `codex`-type alias in `.orbit.yaml` with
`--oss --local-provider lmstudio` and sandbox/feature overrides in `extra-args`
(see README "Local models"). Gotcha: `orbit run --skip-permissions` defaults to
true and forces `AutoApprove` on for every agent (`internal/orbit/orbit.go`,
`variants.go`), so an alias's `auto-approve: false` only takes effect with
`--skip-permissions=false`. A sandboxed local alias needs both; otherwise Codex
gets `--dangerously-bypass-approvals-and-sandbox` alongside `--sandbox`. These
permission defaults come from upstream (ArjenSchwarz/orbit) and this fork keeps
them identical; document opt-outs instead of changing the defaults.

`orbit local` used to be a separate mode (`Config.Local`) with its own task
selection, prompt, iteration cap, progress checks, `.orbit/halt` marker and a
`STOP` title gate. It was removed (specs/local-compute-agent Decision 17)
because Orbit should drive every agent through one loop. Progress detection,
iteration limits and a halt signal for all agents belong to
`specs/run-termination`; don't reintroduce them as per-agent or per-preset
branches in `runSingle`, and don't match task-title conventions such as `STOP`.

## Kiro WorkDir Resolution

Kiro resolves the working directory independently of the executor for its post-processing. When `opts.WorkDir` is empty, it calls `os.Getwd()` to determine the directory for session credit lookup. The executor receives `opts.WorkDir` as-is (empty means inherit).

## Environment Handling

When `cfg.Env` is nil or empty, the command inherits the default environment (Go's `exec.Cmd` default behavior). When env vars are provided, the current environment is explicitly copied via `os.Environ()` and the additional vars are appended. This means provided vars override existing ones with the same name (last value wins in the env slice).

## Shared Retry Executor (`internal/agents/retry.go`)

All retry-with-backoff logic is consolidated in `agents.RunWithRetry()`. This replaces 5 previously divergent retry loops:

- `runPhaseWithRetry` (single-run mode)
- `runPostPromptWithRetry` (single-run mode)
- `runVariantPhaseWithRetry` (variant mode)
- `runVariantPostCompletion` (variant mode)
- `consolidation.runWithRetry` (consolidation mode)

### Design

Callback-based `RetryConfig` struct with:

| Field | Type | Purpose |
|-------|------|---------|
| `MaxRetries` | `int` | Maximum number of attempts |
| `Sleep` | `func(time.Duration)` | Injected sleep (Clock.Sleep for testability) |
| `Execute` | `func(ctx, attempt)` | Runs the operation |
| `Classify` | `func(result, err)` | Returns nil for success, ClassifiedError for failure |
| `OnRetry` | `func(attempt, max, classified, backoff)` | Pre-sleep logging/UI |
| `AfterWait` | `func()` | Post-sleep cleanup (e.g., spinner stop) |

### Classify Callback Patterns

Two helper functions in `internal/orbit/single.go`:

1. **`classifyReturned`** — for callers where Execute already returns a `*ClassifiedError` (single-run mode). Passes it through or wraps unknown errors as fatal.
2. **`classifyFromAgent(agentName)`** — for callers where Execute returns raw agent results (variant/consolidation mode). Uses `agents.GetClassifier()` from the registry.

### Key Behaviors

- **Rate-limit wait**: resets attempt counter to 0 after sleeping, giving a fresh set of retries
- **Last attempt optimization**: skips sleep after the final failed attempt (no retry follows)
- **Context cancellation**: checked before each Execute call
- **Backoff priority**: rate-limit duration > explicit RetryAfter > exponential backoff (1s, 2s, 4s, 8s, 16s capped)

### Gotchas

- `o.sleepFunc()` in orbit package returns `time.Sleep` if `o.config.Clock` is nil. Tests that construct `Orbit` directly (not via `New()`) may not set Clock.
- Consolidation uses `time.Sleep` directly since it doesn't have a Clock dependency.
- Long sleeps (rate-limit waits) are broken into 30-second chunks with context checks between them, so Ctrl+C is responsive even during multi-hour usage limit waits.
- Rate-limit resets are capped at 5 to prevent infinite loops if the condition never resolves.

## Variant Post-Prompt Session Lifecycle (`internal/orbit/variants.go`)

`runVariantPostCompletion` mirrors single-run `runPostPrompt`:

1. `logManager.StartPostCompletion(ContinueSession)` returns `(sessionID, isResume)`.
2. If `isResume`, call `agent.Resume(sessionID, opts)`. On invalid-session
   error, fall back to a fresh UUID + `agent.Run`, and update the manager
   via `SetPostCompletionSessionID`.
3. On success, reconcile the agent-returned session id via
   `ReconcilePostCompletionSessionID` and clear the in-progress entry via
   `CompletePostCompletion`.

Without these calls, variant post-prompt always opens a brand-new session,
losing phase context and bypassing the documented post-completion lifecycle
(T-715).

## Claude Code Usage Limit Parsing (`internal/agents/claudecode/errors.go`)

`Classify` waits for any "hit your ... limit" (a period, a session or a model may be named) that carries a reset time. `parseUsageLimitReset()` reads the time from messages like `"resets 3am (Australia/Melbourne)"`, `"resets 3am"` or `"resets Dec 25 at 8pm (Australia/Melbourne)"`. The date and the timezone in parentheses are optional; without a timezone `time.Local` is used. A date names no year, so one more than two days gone is taken as next year's, and one that has only just passed waits the one-minute buffer. `usageLimitResetFrom()` takes the current time, for tests.
