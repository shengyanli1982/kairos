package kairos

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	ErrTaskNotFound    = errors.New("task not found")
	ErrTaskCanceled    = errors.New("task canceled")
	ErrTaskTimeout     = errors.New("task timeout")
	ErrTaskEarlyReturn = errors.New("task early return")

	// ErrTaskPanic handler panic 收口后的哨兵错误（含栈信息）
	ErrTaskPanic = errors.New("task panic")
)

// defaultTaskHandleFunc 默认任务处理函数，返回 nil（非导出）
var defaultTaskHandleFunc TaskHandleFunc = func(ctx context.Context) (data any, err error) { return nil, nil }

// safeHandle 执行 handler，将 panic 收口为 ErrTaskPanic（含栈信息）
func safeHandle(fn TaskHandleFunc, ctx context.Context) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v\n%s", ErrTaskPanic, r, debug.Stack())
		}
	}()
	return fn(ctx)
}

// deliverResult 投递任务结果并回调 OnTaskExecuted：
// done 非空则投递（cap-1 非阻塞），owner 非空则回调；standalone 两者皆 nil 整链跳过。
// 静默 recover，panic 不中断后续清理链。实参必须为注册期捕获值。
func deliverResult(done chan TaskResult, owner *Scheduler, taskID, name string, result any, reason, err error) {
	defer func() {
		_ = recover() // 静默收口
	}()
	if done != nil {
		done <- TaskResult{Result: result, Reason: reason, Err: err}
	}
	if owner != nil {
		owner.cfg.callback.OnTaskExecuted(taskID, name, result, reason, err)
	}
}

// safeDelete 收口执行调度器摘除（defer ②）：静默 recover，panic 不中断后续清理链。
// 实参必须为注册期捕获值，禁止运行期读 t 字段。
func safeDelete(owner *Scheduler, taskID string) {
	defer func() {
		_ = recover() // 静默收口
	}()
	owner.Delete(taskID)
}

// safeCall 执行 fn 并静默收口其 panic：Stop teardown 循环专用，一个回调 panic 不中断其余清理。
func safeCall(fn func()) {
	defer func() {
		_ = recover() // 静默收口
	}()
	fn()
}

// taskPool 存储和复用 Task 对象；出厂零值投递态，standalone 场景下可安全运行
var taskPool = sync.Pool{New: func() any {
	return &Task{metadata: &TaskMetadata{}}
}}

// taskRefPool 用于存储和复用 TaskRef 对象
var taskRefPool = sync.Pool{New: func() any { return &TaskRef{} }}

// TaskResult 任务执行结果快照：每生命周期一次，经 Done(id) 的 cap-1 channel 投递
type TaskResult struct {
	Result any // handler 返回值
	Reason error // 触发原因：nil=正常触发；ErrTaskCanceled=取消；ErrTaskEarlyReturn=提前触发
	Err    error // 执行结果：handler err / ErrTaskPanic / ErrTaskTimeout（超时且 handler 返回后 ctx 已到期）
}

// TaskInfo 任务元数据快照：List 返回的不可变值类型，与任务生命周期解耦
type TaskInfo struct {
	ID     string    // 任务 ID
	Name   string    // 任务名称
	ExecAt time.Time // 计划触发时间
}

// TaskRef 封装任务本体与调度器侧引用数据。deadline 由 Task.timer 表达，释放经 Disarm。
type TaskRef struct {
	task *Task

	// done 结果通道：add() 装配期分配（cap=1），禁止池化复用；胜出者 Wait() 后 Reset 置 nil
	done chan TaskResult

	// execAt 计划触发时间：add() 装配期写入，List 段锁内只读，Reset 清零
	execAt time.Time
}

// Reset 重置任务引用。仅胜出者/Stop 循环在 Wait() 后、Put 前调用；
// done 置 nil 不丢投递——投递先于 defer ① wg.Done，Wait 以 wg.Done 为前置。
func (ref *TaskRef) Reset() {
	ref.task = nil
	ref.done = nil
	ref.execAt = time.Time{} // 池回收清零（与 done=nil 同理）
}

// TaskMetadata 包含任务的 id、name 和 handleFunc
type TaskMetadata struct {
	id         string
	name       string
	handleFunc TaskHandleFunc
}

// GetID 返回任务 ID
func (stm *TaskMetadata) GetID() string {
	return stm.id
}

// GetName 返回任务名称
func (stm *TaskMetadata) GetName() string {
	return stm.name
}

// GetHandleFunc 返回任务处理函数
func (stm *TaskMetadata) GetHandleFunc() TaskHandleFunc {
	return stm.handleFunc
}

// Task 可调度的任务单元。
// *Task 仅在注册期间有效，完成后回池复用；禁止长期持有句柄，应通过 ID 操作任务。
type Task struct {
	metadata  *TaskMetadata
	parentCtx context.Context
	ctx       context.Context
	cancel    context.CancelCauseFunc
	once      *sync.Once

	// timer deadline 定时器：add() 装配期设定，闭包按值捕获 cancel（迟触发为 no-op）；
	// teardown 经 Disarm 释放，reset 清 nil 兜底。standalone 零值 nil
	timer *time.Timer

	// wg 值字段：零值即可用，reset 清零回池。禁止按值拷贝
	wg sync.WaitGroup

	// done 结果投递通道：装配期注入，与 TaskRef.done 同一 chan。standalone 零值 nil → 跳过
	done chan TaskResult

	// owner 归属调度器：装配期注入，reset 清 nil。standalone 零值 nil → 跳过
	owner *Scheduler

	// registered 是否已装配注册：add() 置 true，reset() 恢复 false；defer 体内禁止读取
	registered bool

	// execTimeout handler 执行超时：add() 装配期注入，standalone=0=无界；defer 体内禁止读取
	execTimeout time.Duration
}

// newTask 构建任务（只构建，不启动，非导出）。
// 返回的 Task 不自行触发 executor，也不预增 wg；调度器路径由 add() 启动，
// 包内独立使用需显式调用 start()。禁止长期持有返回的 *Task 句柄。
func newTask(parentCtx context.Context, name string, handleFunc TaskHandleFunc) *Task {
	if handleFunc == nil {
		handleFunc = defaultTaskHandleFunc
	}

	if parentCtx == nil {
		parentCtx = context.Background()
	}

	task := taskPool.Get().(*Task)
	task.metadata.id = uuid.NewString()
	task.metadata.name = name
	task.metadata.handleFunc = handleFunc
	task.parentCtx = parentCtx
	task.ctx, task.cancel = context.WithCancelCause(parentCtx)
	// once 保持指针分配：置 nil 是陈旧句柄的 no-op 防线，禁止改值字段
	task.once = &sync.Once{}

	return task
}

// start 启动 executor goroutine（非导出）。仅 standalone/测试路径使用；
// 调用前任务须完成全部装配。注册路径由 add() 直接启动，不调用本方法。
func (t *Task) start() {
	t.wg.Add(1)
	go t.executor()
}

// reset 回池前清零身份字段，使陈旧句柄操作退化为 no-op。
// 仅 teardown 执行方（standalone executor 或胜出者）在删除收口后、Put 前调用；败者禁止调用。
func (t *Task) reset() {
	t.metadata.id = ""
	t.metadata.name = ""
	t.metadata.handleFunc = nil
	t.parentCtx = nil
	t.ctx = nil
	t.cancel = nil
	t.once = nil
	// timer 清 nil 兜底，防脏对象回池（正常路径 Disarm 先行已清）
	t.timer = nil
	// 值字段直接清零，覆盖残留计数
	t.wg = sync.WaitGroup{}
	t.done = nil
	t.owner = nil
	t.registered = false
	t.execTimeout = 0
}

// Disarm 停止并清空 deadline 定时器（非导出）：teardown 路径统一调用。
// 仅胜出者在摘除后调用。迟触发安全：迟到闭包对已取消 ctx 做 no-op，不 panic。
func (t *Task) Disarm() {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

// executor 任务执行循环：阻塞等待 ctx 完成，按 cause 分派执行。
//
// defer 清理链顺序（禁止重排）：
//   主体投递 → ① wg.Done → ② safeDelete → ③④ teardown 分支
//   - standalone：③ reset → ④ Put
//   - 注册·败者：跳过 ③④，由胜出者完成
//   - 注册·executor 自胜：teardown 已在 ② 内完成，跳过 ③④
//   - 注册·他方胜出：teardown 在 Wait 后由胜出者执行
//
// 捕获纪律：六元组在 executor 顶部求值，defer 体内禁止读取 t 字段。
// panic 收口：safeHandle / deliverResult / safeDelete 三者独立 recover，互不连坐。
// 两槽正交：reason=触发原因（nil/ErrTaskCanceled/ErrTaskEarlyReturn），err=执行结果。
// handler 经 execCtx 派生执行：WithoutCancel(t.ctx) + 可选 WithTimeout。
func (t *Task) executor() {
	// 注册期捕获：defer 体内禁止读取 t 字段；wg 取地址捕获，taskID 为值快照
	wg, metadata, standalone, owner, taskID, done := &t.wg, t.metadata, !t.registered, t.owner, t.metadata.id, t.done

	defer func() {
		wg.Done() // ① 严格先于 ②
		// ② 删除收口：注册任务才删，standalone 跳过；实参为注册期捕获值
		if owner != nil {
			safeDelete(owner, taskID)
		}
		// ③④ teardown：仅 standalone 兜底；注册任务一律跳过（reset+Put 归胜出者），禁止双 Put
		if standalone {
			t.reset()       // ③
			taskPool.Put(t) // ④ Put 永远最后
		}
	}()

	<-t.ctx.Done()
	reason := context.Cause(t.ctx)
	switch reason {
	case context.Canceled:
		// 取消：handler 不执行
		deliverResult(done, owner, taskID, metadata.name, nil, ErrTaskCanceled, nil)
	case context.DeadlineExceeded, ErrTaskEarlyReturn:
		// execCtx 派生：直传 t.ctx 触发时已 Done，从 s.ctx 派生则随 Stop 被杀 → WithoutCancel。
		// d>0 才叠加 WithTimeout（零值=无界）
		execCtx := context.WithoutCancel(t.ctx)
		if d := t.execTimeout; d > 0 {
			var cancelExec context.CancelFunc
			execCtx, cancelExec = context.WithTimeout(execCtx, d)
			// LIFO：分支内注册，先于主 defer 执行；禁止挪进主 defer
			defer cancelExec()
		}
		result, err := safeHandle(t.metadata.handleFunc, execCtx)
		// 执行超时检出：execTimeout>0 且 handler 返回后 execCtx 已到期，Join 并入 err 槽
		if t.execTimeout > 0 && execCtx.Err() != nil {
			err = errors.Join(err, ErrTaskTimeout)
		}
		// reason 槽分派：正常到点=nil；提前返回=ErrTaskEarlyReturn
		var reportReason error
		if reason == ErrTaskEarlyReturn {
			reportReason = ErrTaskEarlyReturn
		}
		deliverResult(done, owner, taskID, metadata.name, result, reportReason, err)
	}
}

// EarlyReturn 提前触发任务，与 Cancel 共享 once 互斥：先到者生效，后到者 no-op。
func (t *Task) EarlyReturn() {
	if t.once != nil {
		t.once.Do(func() {
			t.cancel(ErrTaskEarlyReturn)
		})
	}
}

// Cancel 取消任务，与 EarlyReturn 共享 once 互斥：先到者生效，后到者 no-op。
func (t *Task) Cancel() {
	if t.once != nil {
		t.once.Do(func() {
			t.cancel(context.Canceled)
		})
	}
}

// GetMetadata 获取任务元数据
func (t *Task) GetMetadata() *TaskMetadata {
	return t.metadata
}

// Wait 等待任务完成。注册路径 wg.Add 在 add() 装配期完成，保证 Wait 语义；
// standalone 未启动或已 reset 时立即返回。
func (t *Task) Wait() {
	t.wg.Wait()
}
