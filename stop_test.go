package kairos

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Stop 两阶段化：锁内 Drain 摘除 + 锁外胜出者 teardown，补 OnTaskRemoved

// stopRemovedCallback OnTaskRemoved 原子计数，Stop 返回后计数即确定
type stopRemovedCallback struct {
	EmptyCallback
	removed atomic.Int64
}

func (cb *stopRemovedCallback) OnTaskRemoved(id, name string) { cb.removed.Add(1) }

// TestStopRemovedCallback 注册 N=20 个未到期任务 → Stop → OnTaskRemoved 恰 N 次
func TestStopRemovedCallback(t *testing.T) {
	cb := &stopRemovedCallback{}
	s := New(NewConfig().WithCallback(cb))

	const n = 20
	for i := 0; i < n; i++ {
		_, err := s.Set(fmt.Sprintf("stop-removed-%d", i), churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
	}
	assert.Equal(t, n, s.Count(), "前置：N 个任务必须全部在册；precondition: all N tasks must be registered")

	s.Stop() // 返回后计数确定

	assert.Equal(t, int64(n), cb.removed.Load(),
		"Stop 清理 N 任务必须逐个补发 OnTaskRemoved 恰 N 次")
	assert.Equal(t, 0, s.Count(), "Stop 后 taskCache 必须清空")
}

// panicRemovedCallback 指定 name 的 OnTaskRemoved panic，其余原子计数
type panicRemovedCallback struct {
	EmptyCallback
	removed atomic.Int64
}

func (cb *panicRemovedCallback) OnTaskRemoved(id, name string) {
	if name == "stop-panic-k" {
		panic("boom: OnTaskRemoved panic 隔离测试")
	}
	cb.removed.Add(1)
}

// TestStopRemovedPanicIsolated 1 个 OnTaskRemoved panic → safeCall 收口，其余照常完成、进程存活
func TestStopRemovedPanicIsolated(t *testing.T) {
	cb := &panicRemovedCallback{}
	s := New(NewConfig().WithCallback(cb))

	const n = 20
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("stop-panic-%d", i)
		if i == n/2 {
			name = "stop-panic-k" // 按 name 判定的 panic 任务
		}
		_, err := s.Set(name, churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
	}

	assert.NotPanics(t, func() { s.Stop() },
		"一个回调 panic 不得击穿 Stop")

	assert.Equal(t, int64(n-1), cb.removed.Load(),
		"panic 被 safeCall 收口，其余必须照常完成")
	assert.Equal(t, 0, s.Count(), "Stop 后 taskCache 必须清空")
}

// stopMixedCallback OnTaskRemoved 信号通道
type stopMixedCallback struct {
	EmptyCallback
	removed chan string
}

func (cb *stopMixedCallback) OnTaskRemoved(id, name string) { cb.removed <- id }

// TestStopWithCompletedTasks 混态 Stop：已完成与未完成任务混合 → Stop 无 panic、Count()==0
func TestStopWithCompletedTasks(t *testing.T) {
	cb := &stopMixedCallback{removed: make(chan string, 16)}
	s := New(NewConfig().WithCallback(cb))

	// 已完成组：过去时间 → 立即执行 → executor 自胜
	const completed = 5
	for i := 0; i < completed; i++ {
		_, err := s.SetAt(fmt.Sprintf("mix-done-%d", i), churnNoopHandler, time.Now().Add(-time.Second))
		assert.Nil(t, err)
	}
	for i := 0; i < completed; i++ {
		select {
		case <-cb.removed:
		case <-time.After(2 * time.Second):
			t.Fatal("已完成任务的 OnTaskRemoved 未触发")
		}
	}

	// 未完成组：远期触发，只能由 Stop 清理
	const pending = 5
	for i := 0; i < pending; i++ {
		_, err := s.Set(fmt.Sprintf("mix-pending-%d", i), churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
	}
	assert.Equal(t, pending, s.Count(), "前置：仅未完成组在册；precondition: only the pending group is registered")

	s.Stop()

	// 未完成组经 Stop 循环补发 Removed
	for i := 0; i < pending; i++ {
		select {
		case <-cb.removed:
		case <-time.After(2 * time.Second):
			t.Fatal("Stop 循环的 OnTaskRemoved 未逐个补发")
		}
	}
	assert.Equal(t, 0, s.Count(), "Stop 后 taskCache 必须清空")
	// 双 Put 防护由 -race 与池身份守恒兜底
}

// hangTestCallback canary 信号：收到即证明 Stop 已进入临界区且 running=false 已生效
type hangTestCallback struct {
	EmptyCallback
	otherExecuted chan struct{}
}

func (cb *hangTestCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	if name == "other" {
		cb.otherExecuted <- struct{}{} // 缓冲通道，非阻塞
	}
}

// TestStopHangingHandlerOnlyBlocksSelf 挂死 handler 只阻塞 Stop 自身，不冻结 List/Set/Get
func TestStopHangingHandlerOnlyBlocksSelf(t *testing.T) {
	cb := &hangTestCallback{otherExecuted: make(chan struct{}, 4)}
	started := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	defer release() // 守卫 FAIL 路径也释放挂死 handler

	hangHandler := func(_ context.Context) (any, error) {
		started <- struct{}{} // 已进入挂死区
		<-releaseCh           // 挂死直至释放
		return nil, nil
	}

	s := New(NewConfig().WithCallback(cb))

	// 挂死任务：近期触发，handler 进入后挂住
	_, err := s.SetAt("hanging", hangHandler, time.Now().Add(10*time.Millisecond))
	assert.Nil(t, err)
	// canary 载体：远期不触发
	otherID, err := s.Set("other", churnNoopHandler, time.Hour)
	assert.Nil(t, err)

	select {
	case <-started: // handler 已进入挂死区
	case <-time.After(2 * time.Second): // 守卫仅 fail-fast
		t.Fatal("挂死 handler 未启动；the hanging handler never started")
	}

	stopReturned := make(chan struct{})
	go func() {
		s.Stop() // 仅 task.Wait 阻塞在挂死任务上
		close(stopReturned)
	}()

	// canary：Stop 已执行 running=false → cancel
	select {
	case <-cb.otherExecuted:
	case <-time.After(2 * time.Second):
		t.Fatal("canary 未触发：Stop 的 cancel 未唤醒 other 任务；the canary never fired: Stop's cancel did not wake the other task")
	}

	// 探针 1：List 不得被挂死冻结
	listDone := make(chan int, 1)
	go func() { listDone <- len(s.List()) }()
	select {
	case <-listDone: // 只断言能完成
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 阻塞期间 List 被冻结")
	}

	// 探针 2：Set 必须快速返回 ErrSchedulerNotRunning
	setDone := make(chan error, 1)
	go func() {
		_, e := s.Set("late", churnNoopHandler, time.Hour)
		setDone <- e
	}()
	select {
	case e := <-setDone:
		assert.True(t, errors.Is(e, ErrSchedulerNotRunning),
			"Stop 后 Set 必须 ErrSchedulerNotRunning", e)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 阻塞期间 Set 被冻结")
	}

	// 探针 3：Get 同样快速返回
	getDone := make(chan error, 1)
	go func() {
		_, e := s.Get(otherID)
		getDone <- e
	}()
	select {
	case e := <-getDone:
		assert.True(t, errors.Is(e, ErrSchedulerNotRunning),
			"Stop 后 Get 必须 ErrSchedulerNotRunning", e)
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 阻塞期间 Get 被冻结")
	}

	release() // 释放挂死 handler

	select {
	case <-stopReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("释放挂死 handler 后 Stop 未返回；Stop never returned after releasing the hanging handler")
	}
	assert.Equal(t, 0, s.Count(), "Stop 收口后 taskCache 必须清空；taskCache must be empty once Stop converged")
}
