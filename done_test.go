package kairos

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// doneExecSignal OnTaskExecuted 回调观测三元组
type doneExecSignal struct {
	result any
	reason error
	err    error
}

// doneTestCallback 嵌入 EmptyCallback，转发 OnTaskExecuted/OnTaskRemoved 为 channel 信号
type doneTestCallback struct {
	EmptyCallback
	executed chan doneExecSignal
	removed  chan string
}

func (cb *doneTestCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- doneExecSignal{result: result, reason: reason, err: err}
}

func (cb *doneTestCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// TestDoneHappyPath 注册期内取 Done chan → 到期执行 → 投递与回调观测逐项一致
func TestDoneHappyPath(t *testing.T) {
	cb := &doneTestCallback{executed: make(chan doneExecSignal, 1), removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("done-happy", func(_ context.Context) (any, error) {
		return "payload", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	ch, err := s.Done(id)
	assert.Nil(t, err)
	assert.NotNil(t, ch)

	var sig doneExecSignal
	select {
	case sig = <-cb.executed:
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskExecuted never fired")
	}

	select {
	case res := <-ch:
		assert.Equal(t, "payload", res.Result)
		assert.Nil(t, res.Reason, "正常到点触发 Reason=nil")
		assert.Nil(t, res.Err)
		// 投递内容与回调观测逐项一致
		assert.Equal(t, sig.result, res.Result)
		assert.Equal(t, sig.reason, res.Reason)
		assert.Equal(t, sig.err, res.Err)
	case <-time.After(2 * time.Second):
		t.Fatal("done channel never delivered")
	}
}

// TestDoneCancelAndNotFound 四场景：Cancel 路径、完成移除后 NotFound、非 running 状态、panic handler
func TestDoneCancelAndNotFound(t *testing.T) {
	cb := &doneTestCallback{executed: make(chan doneExecSignal, 4), removed: make(chan string, 4)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	// (a) Cancel 路径：handler 未跑
	handlerRan := make(chan struct{}, 1)
	id, err := s.Set("done-cancel", func(_ context.Context) (any, error) {
		handlerRan <- struct{}{}
		return "should-not-run", nil
	}, time.Second*10)
	assert.Nil(t, err)

	ch, err := s.Done(id)
	assert.Nil(t, err)

	task, err := s.Get(id)
	assert.Nil(t, err)
	task.Cancel()

	select {
	case res := <-ch:
		assert.ErrorIs(t, res.Reason, ErrTaskCanceled)
		assert.Nil(t, res.Result, "handler 未跑 → Result 必须为 nil")
		assert.Nil(t, res.Err)
	case <-time.After(2 * time.Second):
		t.Fatal("done channel never delivered on the cancel path")
	}
	select {
	case <-handlerRan:
		t.Fatal("handler ran on the cancel path")
	default:
	}

	// (b) 完成移除后 Done → ErrTaskNotFound
	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed after cancel")
	}
	gotCh, err := s.Done(id)
	assert.Nil(t, gotCh)
	assert.ErrorIs(t, err, ErrTaskNotFound)

	// (d) panic handler → Err=ErrTaskPanic
	id2, err := s.Set("done-panic", func(_ context.Context) (any, error) {
		panic("done-boom")
	}, time.Millisecond*50)
	assert.Nil(t, err)
	ch2, err := s.Done(id2)
	assert.Nil(t, err)

	select {
	case res := <-ch2:
		assert.ErrorIs(t, res.Err, ErrTaskPanic, "投递必须覆盖 panic 恢复路径")
		assert.Nil(t, res.Reason, "正常到期 reason=nil")
	case <-time.After(2 * time.Second):
		t.Fatal("done channel never delivered on the panic path")
	}
	select {
	case <-cb.removed:
	case <-time.After(2 * time.Second):
		t.Fatal("panic task never removed")
	}

	// (c) 非 running → ErrSchedulerNotRunning；running 检查先于 not-found
	s2 := New(NewConfig())
	id3, err := s2.Set("done-stopped", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Second*10)
	assert.Nil(t, err)
	s2.Stop()

	gotCh, err = s2.Done(id3)
	assert.Nil(t, gotCh)
	assert.ErrorIs(t, err, ErrSchedulerNotRunning, "running 检查必须先于 not-found")
}

// TestDoneConcurrent 契约 2 时序验证 + 50 goroutine 并发操作 → Count 归零
func TestDoneConcurrent(t *testing.T) {
	s := New(NewConfig())
	defer s.Stop()

	// 契约 2：Delete 返回后缓冲投递立即可读
	idA, err := s.Set("done-timing", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Second*10)
	assert.Nil(t, err)
	chA, err := s.Done(idA)
	assert.Nil(t, err)

	s.Delete(idA)

	select {
	case res := <-chA:
		assert.ErrorIs(t, res.Reason, ErrTaskCanceled)
		assert.Nil(t, res.Result)
	default:
		t.Fatal("Wait 返回后缓冲投递必须立即可读")
	}

	// 并发面：50 goroutine 混合 Done/Get/Delete/Set 与自然完成
	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			id, err := s.Set(fmt.Sprintf("conc-%d", i), func(_ context.Context) (any, error) {
				return i, nil
			}, time.Millisecond*time.Duration(20+i%30))
			if err != nil {
				t.Errorf("goroutine %d: Set failed: %v", i, err)
				return
			}

			ch, doneErr := s.Done(id)
			if doneErr != nil {
				assert.ErrorIs(t, doneErr, ErrTaskNotFound)
				return
			}

			if i%3 == 0 {
				s.Delete(id)
			}

			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Errorf("goroutine %d: delivery never arrived", i)
				s.Delete(id)
				return
			}

			if i%3 != 0 {
				_, _ = s.Get(id)
				s.Delete(id)
			}
		}(i)
	}
	wg.Wait()

	assert.Equal(t, 0, s.Count(), "全部条目必须已摘除")
}

// TestDoneWindowContract 注册期内取出的 chan 在任务删除后仍有效；删除后再取 Done → NotFound
func TestDoneWindowContract(t *testing.T) {
	s := New(NewConfig())
	defer s.Stop()

	id, err := s.Set("done-window", func(_ context.Context) (any, error) {
		return "window-payload", nil
	}, time.Second*10)
	assert.Nil(t, err)

	ch, err := s.Done(id)
	assert.Nil(t, err)
	assert.NotNil(t, ch)

	s.Delete(id)

	// 取出后永久有效：回池 reset 不影响已逃逸的 chan
	select {
	case res := <-ch:
		assert.ErrorIs(t, res.Reason, ErrTaskCanceled)
		assert.Nil(t, res.Result)
	case <-time.After(2 * time.Second):
		t.Fatal("任务删除后缓冲结果不可读")
	}

	gotCh, err := s.Done(id)
	assert.Nil(t, gotCh)
	assert.ErrorIs(t, err, ErrTaskNotFound)
}
