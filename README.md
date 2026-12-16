<div align="center">
	<img src="assets/logo.png" alt="logo">
</div>

[![Go Report Card](https://goreportcard.com/badge/github.com/shengyanli1982/kairos)](https://goreportcard.com/report/github.com/shengyanli1982/kairos)
[![Build Status](https://github.com/shengyanli1982/kairos/actions/workflows/test.yaml/badge.svg)](https://github.com/shengyanli1982/kairos/actions)
[![Go Reference](https://pkg.go.dev/badge/github.com/shengyanli1982/kairos.svg)](https://pkg.go.dev/github.com/shengyanli1982/kairos)

# Kairos

`kairos` is a production-oriented task scheduler for Go teams that need timeout watchdogs, delayed execution, and precise lifecycle control.

You can schedule a task to fire after a delay or at an exact moment, then react to it via callbacks, result channels, or direct task handles — with clear failure semantics and predictable shutdown behavior.

## Why Teams Choose Kairos

- **One library, full task lifecycle**: from basic delayed jobs to timeout watchdogs, early returns, cancellations, and execution timeouts.
- **Built for hot paths**: object pooling (`sync.Pool` for `Task`/`TaskRef`), segmented cache with short lock critical sections, and `time.AfterFunc`-based scheduling (zero wakeups when idle).
- **Clear reliability semantics**: orthogonal `reason`/`err` slots, idempotent `Stop`, two-phase shutdown, panic containment, and execution timeout governance.
- **Cross-platform confidence**: CI runs `go test -v ./...` on Linux, macOS, and Windows.
- **Evidence over slogans**: the repo includes `72` tests and `14` benchmarks (current tree count).

## Dual Positioning & Reason Semantics

`Kairos` is designed for two equally valid usages:

- **Timeout watchdog**: attach a task to the time budget of a monitored operation, and run your timeout-countermeasure actions when the budget elapses.
- **Delayed execution**: run a task at a predetermined moment in the future.

Since v2, the execution report — delivered via the `OnTaskExecuted` callback and via the `TaskResult` of `Done(id)` — is split into two orthogonal slots: `reason` carries **why the task fired**, `err` carries **how the execution went**. The same value reads differently depending on your positioning:

**`reason` slot (trigger cause)**

| reason (v2)          | Watchdog view                                                            | Delayed-execution view                         | handler executed? |
| -------------------- | ------------------------------------------------------------------------ | ---------------------------------------------- | ----------------- |
| `nil`                | The monitored time budget elapsed; run the timeout-countermeasure action | The scheduled moment arrived; normal execution | Yes               |
| `ErrTaskEarlyReturn` | The watchdog was released early via `EarlyReturn`                        | Executed ahead of schedule                     | Yes               |
| `ErrTaskCanceled`    | The task was revoked via `Cancel`                                        | Same as the watchdog view                      | No                |

**`err` slot (execution outcome)**

| err (v2)            | Meaning                                                                                                                                                                                |
| ------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| handler's own error | Whatever the handler returned                                                                                                                                                          |
| `ErrTaskPanic`      | A handler panic contained by the executor (wrapped with the panic value and stack text; test with `errors.Is`)                                                                         |
| `ErrTaskTimeout`    | **Execution timeout**: only when `WithExecTimeout(d > 0)` is configured and the handler ran past the execution-context deadline; joined with the handler's own error via `errors.Join` |

> [!NOTE]
>
> Migrating from v1? A normal on-time trigger was reported as `reason = ErrorTaskTimeout` in v1; the core mapping is: v1 `errors.Is(reason, ErrorTaskTimeout)` ≈ v2 `reason==nil`. `ErrTaskTimeout` now lives in the `err` slot and means _execution_ timeout. See [MIGRATION-v2.md](MIGRATION-v2.md) for the full change map, including the `Error*` → `Err*` sentinel renames.

## Quick Start

Requires Go 1.25+.

```bash
go get github.com/shengyanli1982/kairos
```

```go
package main

import (
	"context"
	"fmt"
	"time"

	ks "github.com/shengyanli1982/kairos"
)

func main() {
	config := ks.NewConfig()
	scheduler := ks.New(config)
	defer scheduler.Stop()

	taskID, err := scheduler.Set("test_task", func(ctx context.Context) (any, error) {
		time.Sleep(100 * time.Millisecond)
		return nil, nil
	}, 200*time.Millisecond)

	if err != nil {
		fmt.Printf("error: %s\n", err)
		return
	}

	task, _ := scheduler.Get(taskID)
	fmt.Printf("task scheduled: id=%s, name=%s\n",
		task.GetMetadata().GetID(), task.GetMetadata().GetName())
}
```

```bash
$ go run ./examples/simple
task scheduled: id=045a6ecb-..., name=test_task
```

## Configuration

`Kairos` has a `Config` object built with method chaining:

| Option               | Description                                                                                                                                                                   |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `WithCallback(cb)`   | Register lifecycle callbacks (`OnTaskAdded`, `OnTaskExecuted`, `OnTaskRemoved`, `OnTaskDuplicated`)                                                                           |
| `WithUniqued(bool)`  | When `true`, reject duplicate task names (duplicate `Set`/`SetAt` fires `OnTaskDuplicated` and returns the winner's `id`)                                                     |
| `WithExecTimeout(d)` | Set handler execution timeout. `d>0` cancels the handler's context after `d`; `d=0` (default) means unbounded — **production environments should configure a positive value** |

## Scheduler API

| Method                         | Description                                                                   |
| ------------------------------ | ----------------------------------------------------------------------------- |
| `New(config)`                  | Create and start a new `Scheduler`                                            |
| `Stop()`                       | Idempotent two-phase shutdown (see [Stop Semantics](#stop-semantics))         |
| `Set(name, handler, delay)`    | Schedule a task to fire after `delay`                                         |
| `SetAt(name, handler, execAt)` | Schedule a task to fire at an exact `time.Time` (past times fire immediately) |
| `Get(id)`                      | Retrieve a `*Task` by `id` (valid only while registered)                      |
| `GetByName(name)`              | Retrieve a `*Task` by name (meaningful in `WithUniqued(true)` mode)           |
| `Delete(id)`                   | Remove a task; atomic winner-takes-all semantics                              |
| `Done(id)`                     | Retrieve the exactly-once result channel (`<-chan TaskResult`)                |
| `List()`                       | Immutable snapshot (`[]TaskInfo`) of all registered tasks                     |
| `Count()`                      | Number of registered tasks                                                    |

## Task Handle

The `*Task` returned by `Get`/`GetByName` exposes:

| Method          | Description                                                       |
| --------------- | ----------------------------------------------------------------- |
| `GetMetadata()` | Access `GetID()`, `GetName()`, `GetHandleFunc()`                  |
| `EarlyReturn()` | Fire the handler immediately (`reason = ErrTaskEarlyReturn`)      |
| `Cancel()`      | Cancel without executing the handler (`reason = ErrTaskCanceled`) |
| `Wait()`        | Block until the task completes                                    |

> [!NOTE]
>
> `EarlyReturn` and `Cancel` are mutually exclusive via `sync.Once` — first caller wins, second is a no-op.
>
> The `*Task` handle is valid **only while the task is registered**. After completion or removal, the object may be recycled — use `Done(id)` or `Delete(id)` for lifecycle-decoupled access.

## Stop Semantics

`Stop` is idempotent (`sync.Once`) and runs in **two phases**:

1. **Phase 1 — eviction under lock**: mark not-running → cancel root context → drain all tasks from cache. Pure memory eviction, no waiting, no callbacks. Concurrent `Set`/`SetAt` calls fail fast with `ErrSchedulerNotRunning`.
2. **Phase 2 — teardown outside the lock**: for each drained task: cancel → disarm timer → snapshot `id`/`name` → wait for executor → recycle objects → fire `OnTaskRemoved` (guarded per call, a panicking callback cannot interrupt remaining cleanup).

**Hang-governance contract**:

- `WithExecTimeout(d)` only guarantees that once `d` elapses, the handler's execution context is canceled, so a compliant handler returns promptly. It **never force-kills** the handler goroutine.
- `execTimeout = 0` (default): execution is unbounded — **`Stop` may wait indefinitely for a hung handler**.
- During `Stop`, an already-running handler's `ctx` is **not** canceled by `Stop` itself (`context.WithoutCancel` derivation), so last-response actions can still complete.
- A hung handler blocks **only the `Stop` caller**; `List`/`Count` and other cache-segment operations stay responsive while `Stop` waits.

**Callback contract**:

- **Callbacks may be invoked concurrently from multiple goroutines**: `OnTaskExecuted` on each task's executor goroutine, `OnTaskAdded`/`OnTaskDuplicated` on the calling goroutine, `OnTaskRemoved` on whichever goroutine wins the removal. Implementations must be thread-safe.
- **Callbacks must not call `Stop`**: re-entering `Stop` from any callback deadlocks.

## Performance Notes

Kairos is optimized for sustained throughput and memory stability:

- `Task` and `TaskRef` objects are recycled via `sync.Pool` to reduce allocation pressure.
- Internal cache uses segmented locking with short critical sections.
- `time.AfterFunc` provides event-driven scheduling — no polling jitter, zero wakeups when idle.
- Past-time tasks fire asynchronously within microseconds via `AfterFunc(d≤0)`.
- Idempotent `Stop` and `Delete` use atomic winner-takes-all semantics to avoid redundant teardown.

Run local benchmarks:

```bash
go test -run=^$ -bench . -benchmem .
```

## Example Projects

Runnable demos:

- [`example/simple`](example/simple/demo.go) — minimal usage
- [`example/full`](example/full/demo.go) — callbacks, uniqued mode, duplicate detection

Run any demo directly:

```bash
go run ./example/simple
go run ./example/full
```

## Observability

The `Callback` interface provides lifecycle hooks for task events:

```go
type Callback interface {
	OnTaskAdded(id, name string, execAt time.Time)
	OnTaskExecuted(id, name string, result any, reason, err error)
	OnTaskRemoved(id, name string)
	OnTaskDuplicated(id, name string)
}
```

A single `Callback` implementation can be passed to `WithCallback` on the config. All four methods are optional — use `EmptyCallback` (the default) for no-op behavior.

Inspection APIs (all return copies or lock-internal reads, safe to use without touching scheduler internals):

| API        | Reports                                                                             |
| ---------- | ----------------------------------------------------------------------------------- |
| `List()`   | immutable `[]TaskInfo` snapshot: `ID`, `Name`, `ExecAt` for every registered task   |
| `Count()`  | current number of registered tasks                                                  |
| `Done(id)` | the exactly-once result channel; stays valid once retrieved even after task removal |

## Reliability by Design

- **Shutdown safety**: `Stop()` is idempotent with two-phase teardown; cache segments are never frozen by hung handlers.
- **Panic containment**: handler panics are recovered into `err = ErrTaskPanic` (with stack text); callback panics in `Stop` teardown are silently contained per call.
- **Typed failure contracts**: explicit errors such as `ErrSchedulerNotRunning`, `ErrTaskNotFound`, `ErrTaskCanceled`, `ErrTaskEarlyReturn`, `ErrTaskTimeout`, `ErrTaskPanic`.
- **Execution timeout governance**: `WithExecTimeout(d)` cancels the handler's context after `d` elapses, unblocking `Stop`/`Delete`/`Wait` in bounded time. Never force-kills goroutines.
- **Uniqued mode with stale-mapping recovery**: `SetNX` atomic claim with single-retry on stale mappings prevents phantom duplicates under high churn.

## API Reference

- GoDoc: [https://pkg.go.dev/github.com/shengyanli1982/kairos](https://pkg.go.dev/github.com/shengyanli1982/kairos)
