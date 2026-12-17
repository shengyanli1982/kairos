package kairos

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// testStandardTaskCallback 断言正常到期路径 reason=nil
type testStandardTaskCallback struct {
	EmptyCallback
	t        *testing.T
	executed chan struct{}
}

func (tc *testStandardTaskCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	fmt.Printf("Task executed, id: %s, name: %s, data: %v, reason: %v, err: %v\n", id, name, result, reason, err)
	assert.Nil(tc.t, reason, "v2 正常到点触发 reason 必须为 nil")
	tc.executed <- struct{}{}
}

// testEarlyStopTaskCallback 断言提前返回路径 reason=ErrTaskEarlyReturn
type testEarlyStopTaskCallback struct {
	EmptyCallback
	t        *testing.T
	executed chan struct{}
}

func (tc *testEarlyStopTaskCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	fmt.Printf("Task executed, id: %s, name: %s, data: %v, reason: %v, err: %v\n", id, name, result, reason, err)
	assert.ErrorIs(tc.t, reason, ErrTaskEarlyReturn, "task should be canceled by self ctx cancel")
	tc.executed <- struct{}{}
}

// testParentCancelTaskCallback 断言父级取消路径 reason=ErrTaskCanceled
type testParentCancelTaskCallback struct {
	EmptyCallback
	t        *testing.T
	executed chan struct{}
}

func (tc *testParentCancelTaskCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	fmt.Printf("Task executed, id: %s, name: %s, data: %v, reason: %v, err: %v\n", id, name, result, reason, err)
	assert.ErrorIs(tc.t, reason, ErrTaskCanceled, "task should be canceled by parent ctx cancel")
	tc.executed <- struct{}{}
}

// waitExecuted 等待执行信号
func waitExecuted(t *testing.T, executed chan struct{}) {
	t.Helper()
	select {
	case <-executed:
	case <-time.After(2 * time.Second):
		t.Fatal("task never executed within the guard window")
	}
}

func TestTask_Standard(t *testing.T) {
	t.Run("timeout is less than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*200)
		defer parentCancel()

		name := "standard task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testStandardTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		waitExecuted(t, cb.executed)
	})

	t.Run("timeout is greater than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*1000)
		defer parentCancel()

		name := "standard task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testEarlyStopTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		task.EarlyReturn()

		waitExecuted(t, cb.executed)
	})
}

func TestTask_EarlyStop(t *testing.T) {
	t.Run("timeout is less than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*200)
		defer parentCancel()

		name := "early stop task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testEarlyStopTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		task.EarlyReturn()

		waitExecuted(t, cb.executed)
	})

	t.Run("timeout is greater than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*1000)
		defer parentCancel()

		name := "early stop task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testEarlyStopTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		task.EarlyReturn()

		waitExecuted(t, cb.executed)
	})
}

func TestTask_ParentCancel(t *testing.T) {
	t.Run("timeout is less than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*200)

		name := "parent cancel task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testParentCancelTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		parentCancel()

		waitExecuted(t, cb.executed)
	})

	t.Run("timeout is greater than waiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*1000)

		name := "parent cancel task"
		handleFunc := func(_ context.Context) (any, error) {
			return "lee", nil
		}

		cb := testParentCancelTaskCallback{t: t, executed: make(chan struct{}, 1)}
		s := New(NewConfig().WithCallback(&cb))

		task := newTask(parentCtx, name, handleFunc)
		task.owner = s
		task.start()
		parentCancel()

		waitExecuted(t, cb.executed)
	})
}

func TestTask_WaitingForCtxDone(t *testing.T) {
	parentCtx, parentCancel := context.WithTimeout(context.Background(), time.Millisecond*200)
	defer parentCancel()

	name := "waiting for ctx done task"
	handleFunc := func(ctx context.Context) (any, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		return "lee", nil
	}

	cb := testEarlyStopTaskCallback{t: t, executed: make(chan struct{}, 1)}
	s := New(NewConfig().WithCallback(&cb))

	task := newTask(parentCtx, name, handleFunc)
	task.owner = s
	task.start()
	task.EarlyReturn()

	waitExecuted(t, cb.executed)
}

// TestTask_CallbackOrder 验证回调次序：added → executed → removed
func TestTask_CallbackOrder(t *testing.T) {
	cb := &orderCallback{order: make(chan string, 4)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	_, err := s.Set("order task", func(_ context.Context) (any, error) {
		return "lee", nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	// 事件按到达次序读取：added → executed → removed
	for _, want := range []string{"added", "executed", "removed"} {
		select {
		case ev := <-cb.order:
			assert.Equal(t, want, ev, "回调次序契约 violated：期望 %s 先到", want)
		case <-time.After(2 * time.Second):
			t.Fatalf("callback event %s never fired", want)
		}
	}
}
