package kairos

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// churnNoopHandler churn/原子性测试通用的空 handler（v2 签名）
func churnNoopHandler(_ context.Context) (any, error) { return nil, nil }

// atomicCountCallback 嵌入 EmptyCallback：OnTaskAdded/OnTaskDuplicated 原子计数
type atomicCountCallback struct {
	EmptyCallback
	added      atomic.Int64
	duplicated atomic.Int64
}

func (cb *atomicCountCallback) OnTaskAdded(id, name string, execAt time.Time) { cb.added.Add(1) }
func (cb *atomicCountCallback) OnTaskDuplicated(id, name string)              { cb.duplicated.Add(1) }

// TestUniquedConcurrent 50 goroutine 并发同名 Set，验证恰 1 个胜者、回调计数正确
func TestUniquedConcurrent(t *testing.T) {
	cb := &atomicCountCallback{}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	defer s.Stop()

	const n = 50
	ids := make([]string, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			ids[idx], errs[idx] = s.Set("uniq-hot", churnNoopHandler, time.Second*10)
		}(i)
	}
	close(start)
	wg.Wait()

	winner := ""
	for i := 0; i < n; i++ {
		assert.Nil(t, errs[i], "goroutine %d: Set must not fail", i)
		if i == 0 {
			winner = ids[i]
		}
		assert.Equal(t, winner, ids[i], "all concurrent Sets must return the same winner id")
	}
	assert.NotEmpty(t, winner)
	assert.Equal(t, int64(1), cb.added.Load(), "exactly one winner — OnTaskAdded counted once")
	assert.Equal(t, int64(n-1), cb.duplicated.Load(), "OnTaskDuplicated counted n-1 times")

	s.Delete(winner)
	assert.Equal(t, 0, s.Count())
}

// churnTestCallback 嵌入 EmptyCallback：added/duplicated 原子计数 + removed 信号通道
type churnTestCallback struct {
	EmptyCallback
	added      atomic.Int64
	duplicated atomic.Int64
	removed    chan string
}

func (cb *churnTestCallback) OnTaskAdded(id, name string, execAt time.Time) { cb.added.Add(1) }
func (cb *churnTestCallback) OnTaskDuplicated(id, name string)              { cb.duplicated.Add(1) }
func (cb *churnTestCallback) OnTaskRemoved(id, name string)                 { cb.removed <- id }

// TestChurnNoDoublePut 三路并发 churn ×1000 轮，验证无泄漏、无 panic、无重复注册
func TestChurnNoDoublePut(t *testing.T) {
	cb := &churnTestCallback{removed: make(chan string, 4096)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	defer s.Stop()

	const rounds = 1000
	var hotIDs sync.Map

	for r := 0; r < rounds; r++ {
		var wgRound sync.WaitGroup
		wgRound.Add(3)

		// G1 同名组：Set + 立即 Delete
		go func() {
			defer wgRound.Done()
			id, err := s.Set("churn-hot", churnNoopHandler, time.Millisecond*2)
			if err != nil {
				t.Errorf("churn G1: Set failed: %v", err)
				return
			}
			hotIDs.Store(id, struct{}{})
			s.Delete(id)
		}()

		// G2 异名组：每轮唯一名，Set + 立即 Delete
		go func(r int) {
			defer wgRound.Done()
			id, err := s.Set(fmt.Sprintf("churn-cold-%d", r), churnNoopHandler, time.Millisecond*2)
			if err != nil {
				t.Errorf("churn G2: Set failed: %v", err)
				return
			}
			s.Delete(id)
		}(r)

		// G3 完成组：Set 同名 → Done 等待收口，让 executor 自胜路径参与竞态
		go func() {
			defer wgRound.Done()
			id, err := s.Set("churn-hot", churnNoopHandler, time.Millisecond)
			if err != nil {
				t.Errorf("churn G3: Set failed: %v", err)
				return
			}
			hotIDs.Store(id, struct{}{})
			ch, doneErr := s.Done(id)
			if doneErr != nil {
				assert.ErrorIs(t, doneErr, ErrTaskNotFound)
				return
			}
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				t.Errorf("churn G3: delivery never arrived")
			}
		}()

		wgRound.Wait()
	}

	// 排空全部 OnTaskRemoved 信号，确保 teardown 完成后再断言
	expected := int(cb.added.Load())
	for i := 0; i < expected; i++ {
		select {
		case <-cb.removed:
		case <-time.After(30 * time.Second):
			t.Fatalf("only %d of %d removed signals arrived (teardown hang or double-Put deadlock)", i, expected)
		}
	}

	assert.Equal(t, 0, s.Count(), "taskCache must be empty after churn")
	assert.Equal(t, 0, s.uniqCache.Count(), "uniqCache must hold zero leaked mappings after churn")

	// churn 后同名 Set 必须成功且无 Duplicated 误报
	dupBefore := cb.duplicated.Load()
	addedBefore := cb.added.Load()
	id, err := s.Set("churn-hot", churnNoopHandler, time.Second*10)
	assert.Nil(t, err)
	assert.NotEmpty(t, id)
	assert.Equal(t, dupBefore, cb.duplicated.Load(), "no false Duplicated after churn")
	assert.Equal(t, addedBefore+1, cb.added.Load(), "the post-churn Set must register a new winner")
	_, seen := hotIDs.Load(id)
	assert.False(t, seen, "the new winner id must differ from every historical id")
	assert.Equal(t, 1, s.Count())

	s.Delete(id)
}

// TestDeleteIfOwnership 验证 Delete 尾部 DeleteIf 不误删已被新任务复占的 name 映射
func TestDeleteIfOwnership(t *testing.T) {
	s := New(NewConfig().WithUniqued(true))
	defer s.Stop()

	idA, err := s.Set("own-name", churnNoopHandler, time.Second*10)
	assert.Nil(t, err)

	const idB = "idB-simulated"
	s.uniqCache.Set("own-name", idB)

	s.Delete(idA)

	v, ok := s.uniqCache.Get("own-name")
	assert.True(t, ok, "a mismatching DeleteIf must not erase the new mapping")
	assert.Equal(t, idB, v)
}

// reentrantDuplicatedCallback 嵌入 EmptyCallback：OnTaskDuplicated 内再入 s.Set（异名），验证不死锁
type reentrantDuplicatedCallback struct {
	EmptyCallback
	s     *Scheduler
	inner chan string
}

func (cb *reentrantDuplicatedCallback) OnTaskDuplicated(id, name string) {
	innerID, err := cb.s.Set("inner-"+name, churnNoopHandler, time.Second*10)
	if err == nil {
		cb.inner <- innerID
	}
}

// TestDuplicatedCallbackOutside 验证 OnTaskDuplicated 回调内再入 s.Set 不死锁
func TestDuplicatedCallbackOutside(t *testing.T) {
	cb := &reentrantDuplicatedCallback{inner: make(chan string, 4)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	cb.s = s
	defer s.Stop()

	id1, err := s.Set("dup-outer", churnNoopHandler, time.Second*10)
	assert.Nil(t, err)

	setReturned := make(chan string, 1)
	go func() {
		id2, err := s.Set("dup-outer", churnNoopHandler, time.Second*10)
		assert.Nil(t, err)
		setReturned <- id2
	}()

	var id2 string
	select {
	case id2 = <-setReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("re-entrant Set inside OnTaskDuplicated deadlocked")
	}
	assert.Equal(t, id1, id2, "the duplicate path must return the winner id")

	select {
	case innerID := <-cb.inner:
		assert.NotEmpty(t, innerID, "the re-entrant Set must register successfully")
		s.Delete(innerID)
	case <-time.After(2 * time.Second):
		t.Fatal("the re-entrant Set never completed")
	}

	s.Delete(id1)
}

// removedOrderCallback 嵌入 EmptyCallback：OnTaskRemoved 触发瞬间采样 uniqCache 是否已清理
type removedOrderCallback struct {
	EmptyCallback
	s       *Scheduler
	cleanAt chan bool
}

func (cb *removedOrderCallback) OnTaskRemoved(id, name string) {
	cb.cleanAt <- cb.s.uniqCache.Count() == 0
}

// TestRemovedAfterCleanup 验证 OnTaskRemoved 触发时 uniqCache 必须已清理（状态清理先于用户回调）
func TestRemovedAfterCleanup(t *testing.T) {
	cb := &removedOrderCallback{cleanAt: make(chan bool, 1)}
	s := New(NewConfig().WithUniqued(true).WithCallback(cb))
	cb.s = s
	defer s.Stop()

	id, err := s.Set("order-name", churnNoopHandler, time.Second*10)
	assert.Nil(t, err)
	assert.Equal(t, 1, s.uniqCache.Count())

	s.Delete(id)

	select {
	case clean := <-cb.cleanAt:
		assert.True(t, clean, "uniqCache must already be clean when OnTaskRemoved fires")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskRemoved never fired")
	}

	assert.Equal(t, 0, s.Count())
}
