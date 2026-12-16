# Kairos v1 → v2 Migration Guide (迁移指南)

Kairos v2 is a **major (breaking) release**. It reshapes the handler contract around
`context.Context`, splits the overloaded v1 `reason` argument into two orthogonal slots
(`reason` / `err`, 两槽正交), shrinks the exported surface, hardens lifecycle behavior, and
documents the `Stop` hang-governance contract (挂死治理契约).

This guide walks through every breaking change and every new API, following the official
v1→v2 change map. For the v2 usage semantics, see the README sections
**"Dual Positioning & Reason Semantics"** and **"Stop Semantics"**.

Runtime requirement: `context.WithoutCancel` semantics need Go 1.21+ (the module declares `go 1.25`).

## Change map (变更总览)

| # | Change | Kind | Migration action |
|---|--------|------|------------------|
| 1 | `TaskHandleFunc` signature: `func(done WaitForContextDone)` → `func(ctx context.Context)` | Breaking | Mechanical replacement; drop the `<-done` waiting pattern |
| 2 | `WaitForContextDone` type removed | Breaking | Replace all references with `context.Context` |
| 3 | `reason`/`err` two-slot orthogonality; `ErrorTaskTimeout` → `ErrTaskTimeout` moves to the `err` slot; all `Error*` sentinels renamed to `Err*` | Breaking | Apply the decision-logic mapping table in §3 |
| 4 | `NewTask` / `DefaultTaskHandleFunc` unexported | Breaking | Migrate to `time.AfterFunc` or the Scheduler API |
| 5 | New APIs: `WithExecTimeout`, `Done(id)`, `GetByName`, `List`, `ErrTaskPanic` | Non-breaking | Adopt the recommended production configuration in §5 |
| 6 | Behavior changes: panic containment, two-phase `Stop`, `OnTaskRemoved`@`Stop`, callback ordering, callbacks must not call `Stop` | Behavior | Read §6 |

## 1. `TaskHandleFunc` signature change (Breaking)

The handler type changed from a "done channel" parameter to a standard execution context:

```go
// v1
type WaitForContextDone = <-chan struct{}
type TaskHandleFunc = func(done WaitForContextDone) (data interface{}, err error)

// v2
type TaskHandleFunc = func(ctx context.Context) (data any, err error)
```

In v1 the handler was invoked **after** the trigger fired, and the `done` argument was the
trigger context's `Done()` channel — i.e. an **already-closed** channel. `<-done` returned
immediately and `for range done` iterated zero times, so the waiting pattern never actually
waited; it only obscured control flow.

In v2 the handler receives a live execution context (`execCtx`), derived with
`context.WithoutCancel` (ADR-007): it is **guaranteed not canceled at trigger time**
(`ctx.Err() == nil`, for both the normal-deadline and the `EarlyReturn` paths), and it is
**not canceled by `Stop`/`Delete`**. If `WithExecTimeout(d > 0)` is configured, `execCtx`
carries that timeout, giving long-running handlers a cooperative cancellation signal.

**Old → new code comparison:**

```go
// v1: the `<-done` / `for range done` pattern is dead code — remove it.
taskID, err := scheduler.Set("demo", func(done ks.WaitForContextDone) (result any, err error) {
	for range done {
		return "finished", nil // never reached: `done` is already closed
	}
	return nil, nil
}, time.Millisecond*200)

// v2: mechanical replacement of the first parameter.
taskID, err := scheduler.Set("demo", func(ctx context.Context) (result any, err error) {
	// ctx is alive here: ctx.Err() == nil.
	return "finished", nil
}, time.Millisecond*200)
```

A cooperative handler that respects an optional execution timeout:

```go
func(ctx context.Context) (any, error) {
	select {
	case <-ctx.Done():
		// WithExecTimeout elapsed: return promptly (守约 handler 尽快返回).
		return nil, ctx.Err()
	case r := <-work():
		return r, nil
	}
}
```

The bundled examples have already been rewritten to the v2 signature:
`example/simple/demo.go:18` and `example/full/demo.go:40,60`
(`func(done ks.WaitForContextDone)` → `func(ctx context.Context)`; the `<-done` waiting
pattern removed). The README Quick Start examples match them.

## 2. `WaitForContextDone` removed (Breaking)

The type alias `WaitForContextDone = <-chan struct{}` no longer exists. Every reference —
handler parameters, helper functions, stored fields — must be changed to `context.Context`:

```go
// v1
func myHandler(done ks.WaitForContextDone) (any, error) { ... }

// v2
func myHandler(ctx context.Context) (any, error) { ... }
```

## 3. `reason` / `err` two-slot orthogonality + sentinel renames (Breaking)

### 3.1 Two-slot model (两槽正交)

v1 overloaded the `reason` argument of `OnTaskExecuted`: a **normal, on-time trigger** was
reported as `reason = ErrorTaskTimeout` — a historical naming artifact that conflated
"why the task fired" with "how the execution went".

v2 splits the report into two orthogonal slots (delivered via `OnTaskExecuted` and via the
`TaskResult` from `Done(id)`):

- **`reason`** — the trigger cause only:
  - `nil` — fired on schedule (到点正常触发, `DeadlineExceeded` path);
  - `ErrTaskCanceled` — revoked via `Cancel` (the handler does **not** run);
  - `ErrTaskEarlyReturn` — fired ahead of schedule via `EarlyReturn`.
- **`err`** — the execution outcome only:
  - the handler's own returned error;
  - `ErrTaskPanic` — a handler panic contained by the executor (wrapped with the panic
    value and stack text; test with `errors.Is`);
  - `ErrTaskTimeout` — **redefined as an execution timeout**: set only when
    `WithExecTimeout(d > 0)` is configured and the handler ran past the `execCtx` deadline;
    it is joined with the handler's own error via `errors.Join`, so both `errors.Is` checks
    can be true at once.

No new trigger sentinel was introduced (`ErrorTaskTriggered` was explicitly rejected,
ADR-008): a normal trigger is simply `reason==nil`.

**Core decision-logic mapping (判断逻辑映射):**

> v1 `errors.Is(reason, ErrorTaskTimeout)` ≈ v2 `reason==nil`

**Scenario-by-scenario mapping:**

| Scenario | v1 | v2 |
|----------|----|----|
| Normal on-time trigger | `reason = ErrorTaskTimeout`, handler ran | `reason = nil`, handler ran |
| `EarlyReturn` | `reason = ErrorTaskEarlyReturn`, handler ran | `reason = ErrTaskEarlyReturn`, handler ran |
| `Cancel` | `reason = ErrorTaskCanceled`, handler skipped | `reason = ErrTaskCanceled`, handler skipped |
| Handler returned an error | `err` = handler error | `err` = handler error (unchanged slot) |
| Handler panicked | process crash (no containment) | `err` wraps `ErrTaskPanic` (+ stack text) |
| Handler exceeded `WithExecTimeout` | (concept did not exist) | `err` contains `ErrTaskTimeout` (via `errors.Join`) |

> **Note (额外 breaking)**: moving `ErrTaskTimeout` from the `reason` slot to the `err` slot
> — with the redefined "execution timeout" meaning — is a breaking change **on top of** the
> rename. Code that branched on `reason == ErrorTaskTimeout` to detect a normal trigger must
> switch to `reason==nil`; code that wants execution-timeout detection must configure
> `WithExecTimeout` and inspect the `err` slot.

### 3.2 Sentinel renames: `Error*` → `Err*` (六个哨兵新旧名对照)

All exported sentinel errors were renamed to the idiomatic `Err*` prefix. This is a
compile-breaking rename; `errors.Is` call sites need the new identifiers:

| v1 name | v2 name | v2 slot / meaning |
|---------|---------|-------------------|
| `ErrorTaskNotFound` | `ErrTaskNotFound` | API error: id unknown or task already completed/removed (`Get`/`GetByName`/`Done`) |
| `ErrorTaskCanceled` | `ErrTaskCanceled` | `reason` slot: canceled via `Cancel`, handler not executed |
| `ErrorTaskTimeout` | `ErrTaskTimeout` | **`err` slot (moved + redefined)**: handler execution exceeded `WithExecTimeout`; no longer a trigger signal |
| `ErrorTaskEarlyReturn` | `ErrTaskEarlyReturn` | `reason` slot: triggered ahead of schedule via `EarlyReturn` |
| `ErrorSchedulerNotRunning` | `ErrSchedulerNotRunning` | API error: scheduler not running (never started, or already stopped) |
| — (new in v2) | `ErrTaskPanic` | `err` slot: contained handler/callback panic (with stack text) |

## 4. `NewTask` / `DefaultTaskHandleFunc` unexported (Breaking)

The standalone constructor `NewTask` and the default handler variable `DefaultTaskHandleFunc`
are no longer exported (`NewTask` → package-private `newTask`; `DefaultTaskHandleFunc`
removed). Standalone tasks bypass the scheduler's assembly pipeline (callbacks, result
channel, pooled teardown), so they are no longer part of the public API.

> Compatibility note: in v1, a standalone `NewTask` that was not wired with the internal
> callbacks crashed with a nil-function SIGSEGV as soon as it triggered — there was no
> working standalone usage to preserve.

**Migrate to `time.AfterFunc` or the Scheduler API:**

```go
// v1 (no longer available)
task := ks.NewTask(context.Background(), "standalone", handler)

// v2 option A — plain stdlib for a one-shot delayed function:
timer := time.AfterFunc(200*time.Millisecond, func() {
	// ... work ...
})
timer.Stop() // cancel before it fires

// v2 option B — Scheduler API for managed tasks (registration, callbacks,
// result channel, uniqueness, graceful Stop):
scheduler := ks.New(ks.NewConfig())
defer scheduler.Stop()
taskID, err := scheduler.Set("standalone", func(ctx context.Context) (any, error) {
	// ... work ...
	return nil, nil
}, 200*time.Millisecond)
```

## 5. New APIs (Non-breaking) — quick tour & recommended configuration

v2 adds observability and hang-governance APIs. None of them break existing code.

- **`WithExecTimeout(d time.Duration) *Config`** — bounds handler execution via `execCtx`.
  Zero/negative `d` = unbounded = v1 behavior. It never force-kills goroutines; it only
  cancels the context so compliant handlers return promptly (see §6 / README "Stop Semantics").
- **`Done(id string) (<-chan TaskResult, error)`** — retrieves the exactly-once result
  channel of a registered task. `TaskResult` carries `{Result any, Reason error, Err error}`
  (the two-slot model of §3). The channel must be obtained while the task is registered;
  once obtained, it stays valid after the task completes.
- **`GetByName(name string) (*Task, error)`** — reverse lookup by task name (meaningful in
  `WithUniqued(true)` mode). The returned `*Task` follows the same handle-validity window
  as `Get`: valid only while the task is registered.
- **`List() []TaskInfo`** — immutable snapshot (`{ID, Name, ExecAt}`) of all registered
  tasks; safe to hold and pass around (no `*Task` pointers leak out).
- **`ErrTaskPanic`** — sentinel for contained panics, reported in the `err` slot.

**Recommended production configuration (推荐配置):**

```go
config := ks.NewConfig().
	WithCallback(callback).
	WithUniqued(true).
	WithExecTimeout(5 * time.Second) // bounded Stop/Delete/Wait in production
scheduler := ks.New(config)
defer scheduler.Stop()

taskID, err := scheduler.Set("report", handler, time.Minute)
if err != nil {
	return err
}

// Exactly-once result retrieval:
ch, err := scheduler.Done(taskID)
if err != nil {
	return err
}
res := <-ch
switch {
case errors.Is(res.Err, ks.ErrTaskPanic):
	// handler panicked; res.Err contains the stack text
case errors.Is(res.Err, ks.ErrTaskTimeout):
	// handler ran past the 5s execution timeout
case res.Reason == nil && res.Err == nil:
	// fired on schedule, handler succeeded; res.Result holds its return value
}

// Queries:
task, err := scheduler.GetByName("report") // *Task, valid while registered
for _, info := range scheduler.List() {
	log.Println(info.ID, info.Name, info.ExecAt)
}
```

## 6. Behavior changes (行为变更)

These changes alter runtime behavior rather than compile-time signatures.

### 6.1 Panic containment (panic 收口)

- v1: a panicking handler crashed the whole process; the task was never cleaned up.
- v2: everything running **inside the executor goroutine** is contained —
  - a handler panic is recovered and reported in the `err` slot as `ErrTaskPanic`
    (wrapped with the panic value and `debug.Stack()` text); the task is still cleaned up
    and the scheduler keeps running;
  - panics of executor-side callbacks (`OnTaskExecuted` and the internal finish chain) are
    recovered independently and **silently contained** — they do not abort the cleanup
    chain and are not forwarded to any reporting channel;
  - `OnTaskRemoved` fired from the `Stop` teardown loop is contained per call: one
    panicking callback cannot interrupt the remaining cleanup.
- Callbacks invoked on **user goroutines** (`OnTaskAdded`, `OnTaskDuplicated`,
  `OnTaskRemoved` from the `Delete` path) are **not** contained — panics propagate naturally
  (standard-library convention).
- Contract: **`Callback` implementations should not panic**; executor-side containment is a
  robustness net, not a reporting mechanism.

### 6.2 `Stop` is two-phase now (Stop 两阶段)

- **Phase 1 (under the write lock)**: mark not-running → cancel the root context → drain all
  task references from the cache. Pure memory eviction; no waiting and no callbacks happen
  under cache segment locks. Concurrent `Set`/`SetAt` fail fast with `ErrSchedulerNotRunning`
  (the v1 "Set-during-Stop fake success" window is closed).
- **Phase 2 (outside the lock)**: for each drained task — cancel, snapshot `id`/`name`, wait
  for the executor goroutine, recycle objects, fire `OnTaskRemoved(id, name)`.
- Effect: a hung handler blocks **only the `Stop` caller**; cache segments are never frozen
  (`List`/`Count` stay responsive). Configure `WithExecTimeout` to bound this wait (see the
  README "Stop Semantics" section for the full hang-governance contract).

### 6.3 `OnTaskRemoved` now fires during `Stop` (OnTaskRemoved@Stop)

v1 `Stop` evicted tasks silently — `OnTaskRemoved` was only fired on the `Delete` path.
v2 `Stop` fires `OnTaskRemoved(id, name)` for **every** task it removes, with semantics
aligned to the `Delete` path (state cleanup first, user callback last).

### 6.4 Callback ordering contract (回调次序契约)

- User callbacks always run **after** the corresponding state change (状态清理先于用户回调).
- Registration ordering is pinned: publish → spawn executor → unlock → `OnTaskAdded`
  (or `OnTaskDuplicated` for a duplicate name in `WithUniqued(true)` mode — the two
  callbacks are mutually exclusive; v1 could fire both for one duplicate `Set`).
- For future-time tasks, `OnTaskAdded` fires strictly before `OnTaskExecuted`. For
  past-time tasks (`SetAt(past)` = immediate execution), callbacks may arrive out of order.

### 6.5 Callbacks must not call `Stop` (Callback 禁调 Stop)

All four callbacks (`OnTaskAdded`, `OnTaskExecuted`, `OnTaskRemoved`, `OnTaskDuplicated`)
run outside the scheduler lock, but `Stop` holds the write lock and is serialized via
`sync.Once` — re-entering `Stop` from any callback still deadlocks. The prohibition stands
independently of the locking design.

Related contracts worth knowing (also documented in the README):

- **Concurrent dispatch**: callbacks may be invoked concurrently from multiple goroutines;
  implementations must be thread-safe.
- **Handle validity window (R5)**: a `*Task` from `Get`/`GetByName` is valid only while the
  task is registered; completed/removed task objects may be recycled into an internal pool.

---

*See also: README — "Dual Positioning & Reason Semantics" (v2 `reason`/`err` tables) and
"Stop Semantics" (hang-governance contract, 契约与边界).*
