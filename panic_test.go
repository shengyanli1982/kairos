package kairos

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// executedSignal OnTaskExecuted 观测到的三元组快照
type executedSignal struct {
	result any
	reason error
	err    error
}

// panicTestCallback OnTaskExecuted/OnTaskRemoved 转发为 channel 同步边
type panicTestCallback struct {
	EmptyCallback
	executed chan executedSignal
	removed  chan string
}

func (cb *panicTestCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- executedSignal{result: result, reason: reason, err: err}
}

func (cb *panicTestCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// panicCbTestCallback OnTaskExecuted 自身 panic，验证 executor 侧收口且清理链不断
type panicCbTestCallback struct {
	EmptyCallback
	removed chan string
}

func (cb *panicCbTestCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	panic("cb-boom")
}

func (cb *panicCbTestCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// TestPanicHandlerSurvives handler panic → 进程存活 + err 收口为 ErrTaskPanic + reason 保持触发原因 + Count 归零 + 调度器可用
func TestPanicHandlerSurvives(t *testing.T) {
	cb := &panicTestCallback{executed: make(chan executedSignal, 1), removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("panic-handler", func(_ context.Context) (any, error) {
		panic("boom")
	}, time.Millisecond*50)
	assert.Nil(t, err)

	// 超时守卫仅 fail-fast，不参与同步判定
	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.err, ErrTaskPanic, "panic 必须收口进 err 槽")
		assert.Contains(t, sig.err.Error(), "boom", "err 必须携带 panic 值")
		assert.Contains(t, sig.err.Error(), "goroutine", "err 必须含 debug.Stack 栈文本")
		assert.Nil(t, sig.reason, "reason 保持触发原因：正常到期触发=nil")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskExecuted never fired after the handler panic")
	}

	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed after the handler panic")
	}
	assert.Equal(t, 0, s.Count(), "Count 必须最终归零")

	// 进程存活 + 调度器可用：后续新任务正常调度并完成
	id2, err := s.Set("after-panic", func(_ context.Context) (any, error) {
		return "alive", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)
	assert.NotEmpty(t, id2)

	select {
	case sig := <-cb.executed:
		assert.Equal(t, "alive", sig.result)
		assert.Nil(t, sig.err)
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler unusable after the handler panic")
	}
	select {
	case <-cb.removed:
	case <-time.After(2 * time.Second):
		t.Fatal("second task never removed")
	}
}

// TestPanicCallbackSurvives OnTaskExecuted 回调 panic → 收口 → defer 清理链照常完成、进程存活
func TestPanicCallbackSurvives(t *testing.T) {
	cb := &panicCbTestCallback{removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("panic-callback", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	// OnTaskExecuted panic 后唯一同步边是 OnTaskRemoved
	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("清理链断裂——OnTaskExecuted panic 后 OnTaskRemoved 未触发")
	}
	assert.Equal(t, 0, s.Count())
}

// TestPanicEarlyReturnPath EarlyReturn 分支 handler panic，reason=ErrTaskEarlyReturn 保持触发原因
func TestPanicEarlyReturnPath(t *testing.T) {
	cb := &panicTestCallback{executed: make(chan executedSignal, 1), removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	// 远期触发：EarlyReturn 是唯一触发源
	id, err := s.Set("panic-early-return", func(_ context.Context) (any, error) {
		panic("early-boom")
	}, time.Second*10)
	assert.Nil(t, err)

	task, err := s.Get(id) // 注册期内取句柄，race-free
	assert.Nil(t, err)
	task.EarlyReturn()

	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.err, ErrTaskPanic)
		assert.Contains(t, sig.err.Error(), "early-boom")
		assert.ErrorIs(t, sig.reason, ErrTaskEarlyReturn, "reason 保持触发原因（EarlyReturn）；reason keeps the trigger cause")
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskExecuted never fired on the EarlyReturn panic path")
	}

	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed on the EarlyReturn panic path")
	}
	assert.Equal(t, 0, s.Count())
}

// finPanicCallback OnTaskRemoved 自身 panic，验证删除收口的独立 recover
type finPanicCallback struct {
	EmptyCallback
	executed chan executedSignal
}

func (cb *finPanicCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- executedSignal{result: result, reason: reason, err: err}
}

func (cb *finPanicCallback) OnTaskRemoved(id, name string) {
	panic("fin-boom") // Delete 尾部 panic 经 safeDelete 收口
}

// TestPanicIsolated 独立 recover 互不连坐：
// (a) handler panic 不影响投递/回调；(b) OnTaskRemoved panic 经 safeDelete 收口，进程存活
func TestPanicIsolated(t *testing.T) {
	cb := &panicTestCallback{executed: make(chan executedSignal, 1), removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	// (a) handler recover 不连坐投递/回调
	_, err := s.Set("panic-isolated", func(_ context.Context) (any, error) {
		panic("iso-boom")
	}, time.Millisecond*50)
	assert.Nil(t, err)

	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.err, ErrTaskPanic, "OnTaskExecuted 必须照常收到 panic 错误；OnTaskExecuted must still receive the panic error")
	case <-time.After(2 * time.Second):
		t.Fatal("handler panic swallowed the OnTaskExecuted call (implicated)")
	}
	select {
	case <-cb.removed:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup chain stalled after the isolated handler panic")
	}

	// (b) OnTaskRemoved panic 经 safeDelete 静默收口，进程存活
	finCb := &finPanicCallback{executed: make(chan executedSignal, 1)}
	finS := New(NewConfig().WithCallback(finCb))
	defer finS.Stop()

	_, err = finS.Set("fin-panic", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	select {
	case <-finCb.executed: // 确认 panic 前投递已发生
	case <-time.After(2 * time.Second):
		t.Fatal("task never executed before the fin panic")
	}

	// 后续任务可正常调度
	id2, err := finS.Set("after-fin-panic", func(_ context.Context) (any, error) {
		return "ok", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)
	assert.NotEmpty(t, id2)

	select {
	case sig := <-finCb.executed:
		assert.Equal(t, "ok", sig.result)
		assert.Nil(t, sig.err)
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler unusable after the fin panic")
	}
	assert.Equal(t, 0, finS.Count())
}
