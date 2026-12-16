package kairos

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestSetDuringStop 并发 Set+Stop → 每个 Set 要么返回 ErrSchedulerNotRunning、要么其任务被清理
func TestSetDuringStop(t *testing.T) {
	s := New(NewConfig())

	const n = 20
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			// 近期触发：executor 到期活动与 Stop 清理窗口交叠，最大化争抢面
			_, err := s.Set(fmt.Sprintf("stop-race-%d", idx), churnNoopHandler, time.Millisecond*5)
			errs[idx] = err
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		s.Stop()
	}()
	close(start)
	wg.Wait()

	for i := 0; i < n; i++ {
		assert.True(t, errs[i] == nil || errors.Is(errs[i], ErrSchedulerNotRunning),
			"Set 只允许 nil 或 ErrSchedulerNotRunning，got %v", errs[i])
	}
	assert.Equal(t, 0, s.Count(), "Stop 返回后不得残留任务条目")

	// Uniqued 模式 Stop 后 taskCache 与 uniqCache 双清零；新实例同名 Set 必须成功
	us := New(NewConfig().WithUniqued(true))
	uid, uerr := us.Set("uniq-stop", churnNoopHandler, time.Second*10)
	assert.Nil(t, uerr)
	assert.NotEmpty(t, uid)
	us.Stop()
	assert.Equal(t, 0, us.Count(), "Stop 后 taskCache 必须清零")
	assert.Equal(t, 0, us.uniqCache.Count(), "Stop 后 uniqCache 必须整表清空")

	ns := New(NewConfig().WithUniqued(true))
	defer ns.Stop()
	nid, nerr := ns.Set("uniq-stop", churnNoopHandler, time.Second*10)
	assert.Nil(t, nerr)
	assert.NotEmpty(t, nid, "Stop 后新实例同名 Set 必须成功")
}

// orderCallback 嵌入 EmptyCallback，三个回调共用同一 order 通道记录事件序列
type orderCallback struct {
	EmptyCallback
	order chan string
}

func (cb *orderCallback) OnTaskAdded(id, name string, execAt time.Time) {
	cb.order <- "added"
}

func (cb *orderCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.order <- "executed"
}

func (cb *orderCallback) OnTaskRemoved(id, name string) {
	cb.order <- "removed"
}

// TestCallbackOrderFuture 未来时间任务 OnTaskAdded 必须严格先于 OnTaskExecuted
func TestCallbackOrderFuture(t *testing.T) {
	cb := &orderCallback{order: make(chan string, 4)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	_, err := s.SetAt("future-order", churnNoopHandler, time.Now().Add(300*time.Millisecond))
	assert.Nil(t, err)

	select {
	case ev := <-cb.order:
		assert.Equal(t, "added", ev, "未来时间任务 OnTaskAdded 必须先于 OnTaskExecuted")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskAdded never fired")
	}
	select {
	case ev := <-cb.order:
		assert.Equal(t, "executed", ev, "added 之后的下一事件必须是 executed")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskExecuted never fired")
	}
}

// pastExecCallback 嵌入 EmptyCallback，仅覆写 OnTaskExecuted 作为执行完成信号
type pastExecCallback struct {
	EmptyCallback
	executed chan struct{}
}

func (cb *pastExecCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- struct{}{}
}

// TestSetAtPastImmediate SetAt 过去时间必须立即执行
func TestSetAtPastImmediate(t *testing.T) {
	cb := &pastExecCallback{executed: make(chan struct{}, 4)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.SetAt("past-immediate", churnNoopHandler, time.Now().Add(-time.Second))
	assert.Nil(t, err)
	assert.NotEmpty(t, id)

	select {
	case <-cb.executed:
	case <-time.After(2 * time.Second):
		t.Fatal("SetAt 过去时间未立即执行")
	}
}

// reentrantLockCallback 嵌入 EmptyCallback，回调内再入 s.Get/s.Set/s.Delete 验证不死锁
type reentrantLockCallback struct {
	EmptyCallback
	s      *Scheduler
	events chan string
}

func (cb *reentrantLockCallback) OnTaskAdded(id, name string, execAt time.Time) {
	switch name {
	case "mtx-outer":
		if _, err := cb.s.Get(id); err != nil {
			cb.events <- "added-get-fail"
			return
		}
		if _, err := cb.s.Set("mtx-inner", churnNoopHandler, time.Second*10); err != nil {
			cb.events <- "added-set-fail"
			return
		}
		cb.s.Delete(id)
		cb.events <- "added-ok"
	case "mtx-inner":
		cb.events <- "inner-added"
	}
}

func (cb *reentrantLockCallback) OnTaskDuplicated(id, name string) {
	if name != "mtx-dup" {
		return
	}
	if _, err := cb.s.Get(id); err != nil {
		cb.events <- "dup-get-fail"
		return
	}
	cb.s.Delete(id)
	cb.events <- "dup-ok"
}

// TestDuplicatedCallbackNoDeadlock 回调内再入 Get/Set/Delete 不得死锁（回调在 RUnlock 之后触发）
func TestDuplicatedCallbackNoDeadlock(t *testing.T) {
	cb := &reentrantLockCallback{events: make(chan string, 8)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	cb.s = s
	defer s.Stop()

	// OnTaskAdded 回调内再入 Get/Set/Delete
	addReturned := make(chan string, 1)
	go func() {
		id, err := s.Set("mtx-outer", churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
		addReturned <- id
	}()
	select {
	case id := <-addReturned:
		assert.NotEmpty(t, id)
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskAdded 内再入 Get/Set/Delete 死锁（回调必须在 RUnlock 之后触发）")
	}
	seen := make(map[string]bool, 2)
	for i := 0; i < 2; i++ {
		select {
		case ev := <-cb.events:
			seen[ev] = true
		case <-time.After(2 * time.Second):
			t.Fatal("回调内再入操作未完成")
		}
	}
	assert.True(t, seen["inner-added"], "内层 Set 必须成功注册并触发 OnTaskAdded")
	assert.True(t, seen["added-ok"], "OnTaskAdded 内再入 Get/Set/Delete 必须全部成功")

	// OnTaskDuplicated 回调内再入 Get/Delete
	firstReturned := make(chan string, 1)
	go func() {
		id, err := s.Set("mtx-dup", churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
		firstReturned <- id
	}()
	select {
	case id := <-firstReturned:
		assert.NotEmpty(t, id)
	case <-time.After(2 * time.Second):
		t.Fatal("首次 Set(mtx-dup) 未完成")
	}

	dupReturned := make(chan string, 1)
	go func() {
		id, err := s.Set("mtx-dup", churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
		dupReturned <- id
	}()
	select {
	case id2 := <-dupReturned:
		assert.NotEmpty(t, id2, "duplicate 路径必须返回胜者 id")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskDuplicated 内再入 Get/Delete 死锁（回调必须在 RUnlock 之后触发）")
	}
	select {
	case ev := <-cb.events:
		assert.Equal(t, "dup-ok", ev, "OnTaskDuplicated 内再入 Get/Delete 必须全部成功")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskDuplicated 内再入操作未完成")
	}
}
