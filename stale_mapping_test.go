package kairos

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// 陈旧映射治理 + Config 快照回归测试

// busyWorkSink busyWork 结果汇聚点，防止编译器优化消除
var busyWorkSink int

// busyWork 以纯计算模拟 handler 工作量，替代固定时长休眠
func busyWork() {
	n := 0
	for i := 0; i < 1<<28; i++ {
		n += i
	}
	busyWorkSink = n
}

// drainRemoved 排空 expected 个 OnTaskRemoved 信号，建立 happens-before 边
func drainRemoved(t *testing.T, removed <-chan string, expected int) {
	t.Helper()
	for i := 0; i < expected; i++ {
		select {
		case <-removed:
		case <-time.After(30 * time.Second):
			t.Fatalf("仅收到 %d/%d 个 removed 信号", i, expected)
		}
	}
}

// TestStaleMappingDirectRebirth 陈旧映射重注册：注入死 id 映射后同名 Set 必须真实注册
func TestStaleMappingDirectRebirth(t *testing.T) {
	cb := &atomicCountCallback{}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	defer s.Stop()

	const name = "stale-direct"
	const deadID = "dead-id-never-exists"
	// 构造陈旧态：映射指向未注册的 id
	s.uniqCache.Set(name, deadID)

	id, err := s.Set(name, func(_ context.Context) (any, error) {
		return "reborn", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)
	assert.NotEqual(t, deadID, id, "陈旧映射场景的新注册必须产生真实新任务")

	// 验证新任务真实存活
	tk, gerr := s.Get(id)
	assert.Nil(t, gerr)
	assert.NotNil(t, tk)
	assert.Equal(t, 1, s.Count())

	ch, derr := s.Done(id)
	assert.Nil(t, derr)
	select {
	case res := <-ch:
		assert.Equal(t, "reborn", res.Result)
		assert.Nil(t, res.Err)
	case <-time.After(2 * time.Second):
		t.Fatal("陈旧映射场景的新任务从未投递结果")
	}

	assert.Equal(t, int64(1), cb.added.Load(), "必须真实注册")
	assert.Equal(t, int64(0), cb.duplicated.Load(), "陈旧映射不得误报 OnTaskDuplicated")

	s.Delete(id)
	assert.Equal(t, 0, s.Count())
	assert.Equal(t, 0, s.uniqCache.Count(), "Delete 后 uniqCache 不得残留映射")
}

// TestStaleMappingDeleteRaceRebirth Delete Wait 窗口内并发同名 Set，新任务必须真实存活
func TestStaleMappingDeleteRaceRebirth(t *testing.T) {
	cb := &churnTestCallback{removed: make(chan string, 8)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	defer s.Stop()

	const name = "stale-race"
	started := make(chan struct{}, 1)

	// handler 拉长执行窗口，让 Delete 稳定进入 Wait 段
	id1, err := s.Set(name, func(_ context.Context) (any, error) {
		started <- struct{}{}
		busyWork()
		return nil, nil
	}, time.Millisecond*30)
	assert.Nil(t, err)

	<-started // handler 已开始执行

	// 用户 Delete 进入 Wait 段
	go s.Delete(id1)
	// 等待抢摘完成（Count 归零）
	for i := 0; s.Count() > 0; i++ {
		if i > 1<<22 {
			t.Fatal("Delete 未完成抢摘")
		}
		runtime.Gosched()
	}

	// Wait 窗口内并发同名注册
	id2, err := s.Set(name, func(_ context.Context) (any, error) {
		return "reborn-in-wait-window", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)
	assert.NotEqual(t, id1, id2, "Wait 窗口内的同名注册必须产生新任务")

	tk, gerr := s.Get(id2)
	assert.Nil(t, gerr, "Wait 窗口内新注册的任务必须可 Get")
	assert.NotNil(t, tk)

	ch, derr := s.Done(id2)
	assert.Nil(t, derr)
	select {
	case res := <-ch:
		assert.Equal(t, "reborn-in-wait-window", res.Result)
	case <-time.After(2 * time.Second):
		t.Fatal("Wait 窗口内新注册的任务从未投递结果")
	}

	// 收尾：排空全部 removed 信号后断言
	drainRemoved(t, cb.removed, int(cb.added.Load()))
	assert.Equal(t, 0, s.Count())
	assert.Equal(t, 0, s.uniqCache.Count(), "收尾后 uniqCache 不得残留陈旧映射")
}

// reentrantExecCallback 回调内重注册同 name，CAS 保证只链一代
type reentrantExecCallback struct {
	EmptyCallback
	s       *Scheduler // 装配后注入
	reborn  atomic.Bool
	regID   chan string // 重注册成功信号（回调内 Set 返回的新任务 id）
	execID  chan string // 第二代真实执行信号（新任务 handler 内发送）
	removed chan string // OnTaskRemoved 信号（两代任务 teardown 收敛观测）
}

func (cb *reentrantExecCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	if !cb.reborn.CompareAndSwap(false, true) {
		return // 第二代：链已验证，不再继续
	}
	id2, err2 := cb.s.Set(name, func(_ context.Context) (any, error) {
		cb.execID <- name
		return nil, nil
	}, time.Millisecond*50)
	if err2 == nil {
		cb.regID <- id2
	}
}

func (cb *reentrantExecCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// TestReentrantSetInOnTaskExecuted 回调内重注册链不断：OnTaskExecuted 回调内 Set 同名必须真实注册并执行
func TestReentrantSetInOnTaskExecuted(t *testing.T) {
	cb := &reentrantExecCallback{
		regID:   make(chan string, 1),
		execID:  make(chan string, 1),
		removed: make(chan string, 2),
	}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	cb.s = s
	defer s.Stop()

	const taskName = "chain-reborn"
	started := make(chan struct{}, 1)

	id1, err := s.Set(taskName, func(_ context.Context) (any, error) {
		started <- struct{}{}
		busyWork() // 拉长执行窗口
		return nil, nil
	}, time.Millisecond*30)
	assert.Nil(t, err)

	<-started // handler 已开始
	go s.Delete(id1)

	// 回调内 Set 必须注册成功
	select {
	case id2 := <-cb.regID:
		assert.NotEqual(t, id1, id2, "回调内重注册必须产生新任务 id")
		// 新任务必须真实执行
		select {
		case <-cb.execID:
		case <-time.After(2 * time.Second):
			t.Fatal("回调内重注册的新任务从未执行")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskExecuted 回调内重注册失败")
	}

	// 收敛：恰两代任务各产生一个 removed 信号
	drainRemoved(t, cb.removed, 2)
	assert.Equal(t, 0, s.Count())
}

// TestConcurrentDeleteSetChurn 并发 Delete+Set 混战后最终 Set 必须真实注册、可查
func TestConcurrentDeleteSetChurn(t *testing.T) {
	cb := &churnTestCallback{removed: make(chan string, 4096)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	defer s.Stop()

	const name = "brawl-name"
	const goroutines = 8
	const rounds = 40

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				id, err := s.Set(name, func(_ context.Context) (any, error) {
					return nil, nil
				}, time.Duration(5+r%3)*time.Millisecond)
				if err != nil {
					t.Errorf("混战 Set 失败: %v", err)
					return
				}
				if r%2 == 0 {
					s.Delete(id) // 主动删除
				} // 到点自删
			}
		}(g)
	}
	wg.Wait()

	// 收敛：排空全部 OnTaskRemoved 信号
	drainRemoved(t, cb.removed, int(cb.added.Load()))
	assert.Equal(t, 0, s.Count())

	// 最终 Set 必须真实注册
	finalID, err := s.Set(name, func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Minute) // 远期不触发
	assert.Nil(t, err)
	assert.NotEmpty(t, finalID)

	tk, gerr := s.Get(finalID)
	assert.Nil(t, gerr, "混战后最终 Set 的任务必须可 Get")
	assert.NotNil(t, tk)

	infos := s.List()
	assert.Len(t, infos, 1, "Count 与实际可查任务必须一致")
	if len(infos) == 1 {
		assert.Equal(t, finalID, infos[0].ID)
	}
	assert.Equal(t, 1, s.Count())

	s.Delete(finalID)
	assert.Equal(t, 0, s.Count())
	assert.Equal(t, 0, s.uniqCache.Count(), "混战后 uniqCache 不得残留陈旧映射")
}

// TestConfigSnapshotIsolation Config 快照隔离：用户并发修改原对象不影响调度器，isConfigValid 不写回
func TestConfigSnapshotIsolation(t *testing.T) {
	// isConfigValid 不得写回用户对象
	raw := &Config{uniqued: true}
	s0 := New(raw)
	assert.Nil(t, raw.callback, "isConfigValid 不得污染用户对象")
	assert.NotNil(t, s0.cfg.callback, "快照侧必须补默认回调")
	s0.Stop()

	// 修改原对象不影响调度器
	cb := &churnTestCallback{removed: make(chan string, 128)}
	conf := NewConfig().WithUniqued(true).WithCallback(cb)
	s := New(conf)
	defer s.Stop()
	conf.WithUniqued(false)
	assert.True(t, s.cfg.uniqued, "调度器必须持有快照，用户修改原对象不得影响行为")

	// 并发修改原 Config 与调度器 Set 并存
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 2000; i++ {
			conf.WithUniqued(i%2 == 0)
		}
	}()
	for i := 0; i < 100; i++ {
		_, err := s.Set(fmt.Sprintf("snap-%d", i), func(_ context.Context) (any, error) {
			return nil, nil
		}, time.Millisecond*5)
		assert.Nil(t, err)
	}
	wg.Wait()

	// 收敛：排空 removed 信号后断言 Count 归零
	drainRemoved(t, cb.removed, int(cb.added.Load()))
	assert.Equal(t, 0, s.Count())
}
