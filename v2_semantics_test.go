package kairos

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// v2ExecSignal OnTaskExecuted 回调观测的三元组
type v2ExecSignal struct {
	result any
	reason error
	err    error
}

// v2TestCallback OnTaskExecuted 转发为 channel 同步边
type v2TestCallback struct {
	EmptyCallback
	executed chan v2ExecSignal
}

func (cb *v2TestCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- v2ExecSignal{result: result, reason: reason, err: err}
}

// TestV2CtxAlive handler 收到的 execCtx 在触发时必须未取消，正常到期与 EarlyReturn 各验一次
func TestV2CtxAlive(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		ctxErrCh := make(chan error, 1)
		cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
		s := New(NewConfig().WithCallback(cb))
		defer s.Stop()

		_, err := s.Set("v2-ctx-deadline", func(ctx context.Context) (any, error) {
			assert.Nil(t, ctx.Err(), "正常到期路径 ctx 必须未取消")
			ctxErrCh <- ctx.Err()
			return "ok", nil
		}, time.Millisecond*20)
		assert.Nil(t, err)

		select {
		case sig := <-cb.executed:
			assert.Equal(t, "ok", sig.result)
			assert.Nil(t, sig.reason, "正常到期 reason=nil")
		case <-time.After(2 * time.Second): // 守卫仅 fail-fast
			t.Fatal("handler 未在正常到期路径执行")
		}
		assert.Nil(t, <-ctxErrCh)
	})

	t.Run("early-return", func(t *testing.T) {
		ctxErrCh := make(chan error, 1)
		cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
		s := New(NewConfig().WithCallback(cb))
		defer s.Stop()

		// EarlyReturn 是唯一触发源
		id, err := s.Set("v2-ctx-early", func(ctx context.Context) (any, error) {
			assert.Nil(t, ctx.Err(), "EarlyReturn 路径 ctx 必须未取消")
			ctxErrCh <- ctx.Err()
			return "early-ok", nil
		}, time.Second*10)
		assert.Nil(t, err)

		task, err := s.Get(id)
		assert.Nil(t, err)
		task.EarlyReturn()

		select {
		case sig := <-cb.executed:
			assert.Equal(t, "early-ok", sig.result)
			assert.ErrorIs(t, sig.reason, ErrTaskEarlyReturn)
		case <-time.After(2 * time.Second):
			t.Fatal("handler 未在 EarlyReturn 路径执行")
		}
		assert.Nil(t, <-ctxErrCh)
	})
}

// TestV2ReasonOrthogonal reason/err 两槽正交三态：正常到期=nil、取消=ErrTaskCanceled、提前=ErrTaskEarlyReturn
func TestV2ReasonOrthogonal(t *testing.T) {
	cb := &v2TestCallback{executed: make(chan v2ExecSignal, 4)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	// 正常到期 → reason=nil
	_, err := s.Set("v2-reason-normal", func(_ context.Context) (any, error) {
		return "normal", nil
	}, time.Millisecond*20)
	assert.Nil(t, err)

	select {
	case sig := <-cb.executed:
		assert.Nil(t, sig.reason, "正常到点触发 reason 必须为 nil")
		assert.Equal(t, "normal", sig.result)
		assert.Nil(t, sig.err)
	case <-time.After(2 * time.Second):
		t.Fatal("正常到期任务未执行")
	}

	// 取消 → reason=ErrTaskCanceled，handler 不执行
	handlerRan := make(chan struct{}, 1)
	id, err := s.Set("v2-reason-cancel", func(_ context.Context) (any, error) {
		handlerRan <- struct{}{}
		return "should-not-run", nil
	}, time.Second*10)
	assert.Nil(t, err)

	task, err := s.Get(id)
	assert.Nil(t, err)
	task.Cancel()

	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.reason, ErrTaskCanceled, "取消路径 reason=ErrTaskCanceled")
		assert.Nil(t, sig.result, "取消路径 result=nil")
		assert.Nil(t, sig.err)
	case <-time.After(2 * time.Second):
		t.Fatal("取消任务未上报")
	}
	// Canceled 分支不经 handler，投递已收到即判定确定性
	select {
	case <-handlerRan:
		t.Fatal("取消路径不得执行 handler")
	default:
	}

	// 提前 → reason=ErrTaskEarlyReturn
	id2, err := s.Set("v2-reason-early", func(_ context.Context) (any, error) {
		return "early", nil
	}, time.Second*10)
	assert.Nil(t, err)

	task2, err := s.Get(id2)
	assert.Nil(t, err)
	task2.EarlyReturn()

	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.reason, ErrTaskEarlyReturn, "提前触发 reason=ErrTaskEarlyReturn")
		assert.Equal(t, "early", sig.result)
	case <-time.After(2 * time.Second):
		t.Fatal("EarlyReturn 任务未上报")
	}
}

// TestV2ExecTimeoutReport ExecTimeout 上报进 err 槽，ErrTaskTimeout 与 DeadlineExceeded 双真
func TestV2ExecTimeoutReport(t *testing.T) {
	cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
	s := New(NewConfig().WithCallback(cb).WithExecTimeout(time.Millisecond * 50))
	defer s.Stop()

	_, err := s.Set("v2-exec-timeout", func(ctx context.Context) (any, error) {
		select {
		case <-time.After(time.Millisecond * 200):
			return "x", nil
		case <-ctx.Done(): // execCtx 到期立即返回
			return nil, ctx.Err()
		}
	}, time.Millisecond*20)
	assert.Nil(t, err)

	select {
	case sig := <-cb.executed:
		assert.ErrorIs(t, sig.err, ErrTaskTimeout, "执行超时必须并入 err 槽")
		assert.ErrorIs(t, sig.err, context.DeadlineExceeded, "handler 自身 err 必须并存")
		assert.Nil(t, sig.reason, "正常到期触发 reason=nil")
	case <-time.After(2 * time.Second):
		t.Fatal("ExecTimeout 任务未执行")
	}
}

// TestV2StopBoundedRelease 守约挂死 handler + ExecTimeout=100ms → Stop 必须有界解除
func TestV2StopBoundedRelease(t *testing.T) {
	started := make(chan struct{}, 1)
	hangHandler := func(ctx context.Context) (any, error) {
		started <- struct{}{} // 已进入挂死区
		<-ctx.Done()          // execTimeout 到期即返回
		return nil, ctx.Err()
	}

	s := New(NewConfig().WithExecTimeout(time.Millisecond * 100))
	defer s.Stop() // 幂等兜底

	_, err := s.SetAt("v2-stop-bounded", hangHandler, time.Now().Add(10*time.Millisecond))
	assert.Nil(t, err)

	select {
	case <-started:
	case <-time.After(2 * time.Second): // 守卫仅 fail-fast
		t.Fatal("守约挂死 handler 未进入挂死区")
	}

	t0 := time.Now()
	s.Stop() // handler 经 execTimeout 解除后有界返回
	assert.Less(t, time.Since(t0), time.Second, "ExecTimeout=100ms 下 Stop 必须有界解除")
	assert.Equal(t, 0, s.Count())
}

// stopNotKillReport execCtx 唤醒时的 err + handler 内部测量的存活时长
type stopNotKillReport struct {
	err     error
	elapsed time.Duration
}

// TestV2StopNotKillHandler Stop 不杀 handler：execCtx 唯一唤醒源是自身 execTimeout
func TestV2StopNotKillHandler(t *testing.T) {
	started := make(chan struct{}, 1)
	reported := make(chan stopNotKillReport, 1)
	handler := func(ctx context.Context) (any, error) {
		tStarted := time.Now() // 计时零点在 handler 内，零传播噪声
		started <- struct{}{}
		<-ctx.Done() // 仅 execTimeout 可唤醒
		reported <- stopNotKillReport{err: ctx.Err(), elapsed: time.Since(tStarted)}
		return nil, ctx.Err()
	}

	s := New(NewConfig().WithExecTimeout(time.Millisecond * 300))
	defer s.Stop() // 幂等兜底

	_, err := s.SetAt("v2-stop-not-kill", handler, time.Now().Add(10*time.Millisecond))
	assert.Nil(t, err)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler 未启动")
	}

	stopReturned := make(chan struct{})
	go func() {
		s.Stop() // handler 只能被自身 execTimeout 唤醒
		close(stopReturned)
	}()

	select {
	case rep := <-reported:
		assert.ErrorIs(t, rep.err, context.DeadlineExceeded,
			"handler 的 ctx 只能因自身 execTimeout 取消")
		assert.GreaterOrEqual(t, rep.elapsed, time.Millisecond*250,
			"handler 存活时长须达 execTimeout 到期点")
	case <-time.After(5 * time.Second):
		t.Fatal("handler 未被 execTimeout 唤醒")
	}

	select {
	case <-stopReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("handler 返回后 Stop 未收口")
	}
}

// TestV2SetAtPastImmediate SetAt(过去时间) = 立即执行且 reason=nil
func TestV2SetAtPastImmediate(t *testing.T) {
	cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.SetAt("v2-past-immediate", func(_ context.Context) (any, error) {
		return "past-ok", nil
	}, time.Now().Add(-time.Second))
	assert.Nil(t, err)
	assert.NotEmpty(t, id)

	select {
	case sig := <-cb.executed:
		assert.Equal(t, "past-ok", sig.result)
		assert.Nil(t, sig.reason, "SetAt(过去时间) 立即执行且 reason=nil")
	case <-time.After(2 * time.Second):
		t.Fatal("SetAt(过去时间) 未立即执行")
	}
}

// TestV2ExecTimeoutZeroUnbounded execTimeout=0 即无界，handler 执行期间 execCtx 不被取消
func TestV2ExecTimeoutZeroUnbounded(t *testing.T) {
	cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
	s := New(NewConfig().WithCallback(cb)) // 默认 execTimeout=0
	defer s.Stop()

	_, err := s.Set("v2-zero-unbounded", func(ctx context.Context) (any, error) {
		select {
		case <-ctx.Done(): // execTimeout=0 → execCtx 永不超时，本分支不得触发
			return nil, ctx.Err()
		case <-time.After(time.Millisecond * 200):
			assert.Nil(t, ctx.Err(), "execTimeout=0 时 handler 执行期间 ctx 不得被取消")
			return "done", nil
		}
	}, time.Millisecond*20)
	assert.Nil(t, err)

	select {
	case sig := <-cb.executed:
		assert.Equal(t, "done", sig.result)
		assert.Nil(t, sig.err)
		assert.Nil(t, sig.reason)
	case <-time.After(2 * time.Second):
		t.Fatal("默认配置下 handler 未正常完成")
	}
}
