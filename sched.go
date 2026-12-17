package kairos

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shengyanli1982/kairos/internal/cache"
)

var (
	ErrSchedulerNotRunning = errors.New("scheduler not running")
)

// Scheduler 任务调度器，管理任务的添加、执行和删除
type Scheduler struct {
	// mu Set/Stop 互斥锁：SetAt/add 持 RLock，Stop 持 Lock。锁序单向 mu → 段锁，禁止反向路径。
	mu      sync.RWMutex
	running atomic.Bool
	cfg     *Config

	taskCache *cache.Cache
	uniqCache *cache.Cache
	ctx       context.Context
	cancel    context.CancelFunc
	once      sync.Once
}

// New 创建并启动一个新的调度器
func New(conf *Config) *Scheduler {
	conf = isConfigValid(conf)

	s := &Scheduler{
		running:   atomic.Bool{},
		cfg:       conf,
		taskCache: cache.NewCache(),
		uniqCache: cache.NewCache(),
		once:      sync.Once{},
	}

	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.running.Store(true)

	return s
}

// Stop 停止调度器，两阶段清理全部任务并清空缓存（幂等，sync.Once）。
// 阶段一：锁内摘除全部 TaskRef（纯内存操作）。
// 阶段二：锁外逐任务 teardown（Cancel → Disarm → Wait → reset → Put → 回调）。
func (s *Scheduler) Stop() {
	s.once.Do(func() {
		// 阶段一：锁内摘除（纯内存操作，无等待/回调）
		s.mu.Lock()
		s.running.Store(false)
		s.cancel()
		refs := s.taskCache.Drain()
		s.mu.Unlock()

		// 阶段二：锁外胜出者 teardown 循环
		for _, data := range refs {
			taskRef := data.(*TaskRef)
			task := taskRef.task

			task.Cancel()
			task.Disarm()

			// id+name 快照先于 reset（回调数据自持）
			id := task.GetMetadata().GetID()
			name := task.GetMetadata().GetName()

			task.Wait()

			// 胜出者补齐 Task 侧 teardown：reset 在摘除后、Put 前
			task.reset()
			taskPool.Put(task)

			taskRef.Reset()
			taskRefPool.Put(taskRef)

			// safeCall 逐个收口：一个回调 panic 不中断其余清理
			safeCall(func() {
				s.cfg.callback.OnTaskRemoved(id, name)
			})
		}

		// uniqued 模式：uniqCache 整表 Drain 丢弃
		if s.cfg.uniqued {
			s.uniqCache.Drain()
		}
	})
}

// add 向调度器添加新任务。uniqued 模式下同名并发 Set 恰有一个胜者，
// 重复注册返回 (胜者 id, duplicated=true)。execAt 为计划触发时间。
// 装配顺序：构建 task → done/owner 注入 → deadline 装配 → taskRef 装配 →
// wg.Add(1) → taskCache.Set 占位发布 → uniqCache.SetNX 原子抢占 → spawn executor。
// add() 由 SetAt 在 s.mu.RLock 临界区内调用，本函数内禁止再加 mu、禁止调用任何回调。
func (s *Scheduler) add(name string, handleFunc TaskHandleFunc, execAt time.Time) (taskID string, duplicated bool) {
	// 构建 task（不启动），ctx 固定 s.ctx
	task := newTask(s.ctx, name, handleFunc)
	task.registered = true
	task.execTimeout = s.cfg.execTimeout
	taskID = task.GetMetadata().GetID()

	// done 装配期新分配（cap=1，每生命周期一次性）
	done := make(chan TaskResult, 1)

	// 投递态注入（发布之前装配）：done/owner 仅被 executor 消费
	task.done = done
	task.owner = s

	// taskRef 装配必须在占位发布之前
	taskRef := taskRefPool.Get().(*TaskRef)
	taskRef.task = task
	taskRef.done = done
	taskRef.execAt = execAt

	// deadline 装配：AfterFunc 触发即调 cc(DeadlineExceeded)，cc 按值捕获 task.cancel。
	// 必须先于占位发布。过去时间 execAt 异步立即触发。
	cc := task.cancel
	task.timer = time.AfterFunc(time.Until(execAt), func() { cc(context.DeadlineExceeded) })

	// wg.Add(1) 前移至装配期（发布之前）：发布后 wg 计数恒 ≥1
	task.wg.Add(1)

	// 占位发布前置：taskCache.Set 先于 SetNX，消除 TOCTOU
	s.taskCache.Set(taskID, taskRef)

	// uniqued 模式：SetNX 原子抢占，同名并发 Set 恰有一个胜者。
	// 命中后经 taskCache 校验映射存活：死亡则 DeleteIf 清理陈旧映射 → 单次重试。
	if s.cfg.uniqued {
		actual, loaded := s.uniqCache.SetNX(name, taskID)
		if loaded {
			winnerID, _ := actual.(string)
			if !s.isTaskAlive(winnerID) {
				s.uniqCache.DeleteIf(name, func(v any) bool {
					vid, _ := v.(string)
					return vid == winnerID
				})
				actual, loaded = s.uniqCache.SetNX(name, taskID)
			}
			if loaded {
				// 摘占位：与外部 Delete 按 taskCache.Delete 抢删定胜负
				if data, won := s.taskCache.Delete(taskID); won {
					ref := data.(*TaskRef)
					// 本地胜出：Disarm → Cancel → reset → Put，释放调度器侧资源
					task.Disarm()
					task.Cancel()
					task.reset()
					taskPool.Put(task)
					ref.Reset()
					taskRefPool.Put(ref)
				} else {
					// 外部胜出者已全责 teardown；败者仅补 wg.Done 解锁外部 Wait
					task.wg.Done()
				}
				return actual.(string), true
			}
			// 陈旧映射清理后重试胜出：占位已发布，继续 spawn
		}
	}

	// 发布先于 spawn
	go task.executor()

	return taskID, false
}

// isTaskAlive 校验 taskID 是否仍在 taskCache 中存活（陈旧映射判定的唯一依据）。
func (s *Scheduler) isTaskAlive(taskID string) bool {
	return s.taskCache.GetWith(taskID, func(any) {})
}

// SetAt 在指定时间执行任务。uniqued 模式下同名任务存活期间返回既有任务 ID，
// 并触发 OnTaskDuplicated；否则注册新任务并触发 OnTaskAdded。
// 注册全程持 s.mu.RLock，与 Stop 的 Lock 互斥。
// 回调在 RUnlock 之后分派，禁止在 RLock 内触发（防递归读锁死锁）。
func (s *Scheduler) SetAt(name string, handleFunc TaskHandleFunc, execAt time.Time) (string, error) {
	// 注册全程持 RLock；所有 return 路径显式配对 RUnlock
	s.mu.RLock()
	if !s.running.Load() {
		s.mu.RUnlock()
		return "", ErrSchedulerNotRunning
	}

	taskID, duplicated := s.add(name, handleFunc, execAt)
	s.mu.RUnlock()

	// 回调分派严格位于 RUnlock 之后，两分支互斥
	if duplicated {
		s.cfg.callback.OnTaskDuplicated(taskID, name)
	} else {
		s.cfg.callback.OnTaskAdded(taskID, name, execAt)
	}

	return taskID, nil
}

// Set 在指定延迟后执行任务
func (s *Scheduler) Set(name string, handleFunc TaskHandleFunc, delay time.Duration) (string, error) {
	return s.SetAt(name, handleFunc, time.Now().Add(delay))
}

// Get 获取指定 ID 的任务。ref.task 经 GetWith 在段锁临界区内读取。
// 返回的 *Task 仅在任务注册期间有效；任务完成/移除后对象回池复用，
// 禁止长期持有陈旧句柄，应改经 Done(id) 或 Delete(id) 按 ID 操作。
func (s *Scheduler) Get(id string) (*Task, error) {
	if !s.running.Load() {
		return nil, ErrSchedulerNotRunning
	}

	var task *Task
	ok := s.taskCache.GetWith(id, func(value any) {
		task = value.(*TaskRef).task
	})
	if !ok {
		return nil, ErrTaskNotFound
	}

	return task, nil
}

// GetByName 按名称反查任务（仅 uniqued 模式有意义）。
// 流程：running 检查 → uniqCache.Get(name) → 复用 Get(id)。
// 返回的 *Task 与 Get 同级，仅在任务注册期间有效，禁止长期持有陈旧句柄。
func (s *Scheduler) GetByName(name string) (*Task, error) {
	if !s.running.Load() {
		return nil, ErrSchedulerNotRunning
	}

	data, ok := s.uniqCache.Get(name)
	if !ok {
		return nil, ErrTaskNotFound
	}

	return s.Get(data.(string))
}

// List 返回当前注册任务的元数据视图。
// 一致性语义：逐段一致视图，非全局原子快照——遍历期间并发注册/删除的任务可能纳入或遗漏。
// Stop 后返回空视图，不检查 running 状态。
func (s *Scheduler) List() []TaskInfo {
	infos := make([]TaskInfo, 0)
	s.taskCache.Range(func(key string, value any) {
		ref := value.(*TaskRef)
		infos = append(infos, TaskInfo{ID: key, Name: ref.task.metadata.name, ExecAt: ref.execAt})
	})
	return infos
}

// Done 返回指定任务的结果通道。
// 注册期内取出 cap-1 只读 channel；任务完成/移除后返回 ErrTaskNotFound；
// chan 取出后即使对象回池，chan 及其缓冲结果永久有效。
// 每生命周期恰好一次投递，覆盖全部退出路径，cap=1 + 单次投递 → 零泄漏。
// ref.done 经 GetWith 在段锁临界区内读取，禁止锁外读。
func (s *Scheduler) Done(id string) (<-chan TaskResult, error) {
	if !s.running.Load() {
		return nil, ErrSchedulerNotRunning
	}

	var ch chan TaskResult
	ok := s.taskCache.GetWith(id, func(value any) {
		ch = value.(*TaskRef).done
	})
	if !ok {
		return nil, ErrTaskNotFound
	}

	return ch, nil
}

// Delete 删除指定 ID 的任务。原子抢删定胜负，胜出者独享 teardown，败者零动作。
// 流程：抢删 → 败者 return → 胜出者 Cancel → Disarm → name 快照 →
// uniqCache.DeleteIf → Wait → reset+Put → TaskRef.Reset+Put → OnTaskRemoved。
func (s *Scheduler) Delete(id string) {
	if !s.running.Load() {
		return
	}

	data, won := s.taskCache.Delete(id)
	if !won {
		return
	}

	taskRef := data.(*TaskRef)
	taskRef.task.Cancel()
	taskRef.task.Disarm()

	// name 快照先于 reset（回调数据自持）
	name := taskRef.task.GetMetadata().GetName()

	// uniqued 模式：DeleteIf 校验 id 归属，防止误删已被新任务复占的映射
	if s.cfg.uniqued {
		s.uniqCache.DeleteIf(name, func(v any) bool {
			vid, _ := v.(string)
			return vid == id
		})
	}

	taskRef.task.Wait()

	// 胜出者补齐 Task 侧 teardown：reset 在摘除后、Put 前
	taskRef.task.reset()
	taskPool.Put(taskRef.task)

	taskRef.Reset()
	taskRefPool.Put(taskRef)

	// 用户回调最后（状态清理先于回调）
	s.cfg.callback.OnTaskRemoved(id, name)
}

// Count 返回调度器中的任务数量。
// 逐段计数求和，非强一致点查。Stop 后返回 0，不检查 running 状态。
func (s *Scheduler) Count() int {
	return s.taskCache.Count()
}
