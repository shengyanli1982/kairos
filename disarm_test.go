package kairos

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestSetAtPastExecAt 过去时间 execAt 必须立即触发，handler 恰好执行一次
func TestSetAtPastExecAt(t *testing.T) {
	cb := &v2TestCallback{executed: make(chan v2ExecSignal, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	// 过去 1 小时：立即触发
	_, err := s.SetAt("r2-past-exec", func(_ context.Context) (any, error) {
		return "past-ok", nil
	}, time.Now().Add(-time.Hour))
	assert.Nil(t, err)

	select {
	case sig := <-cb.executed:
		assert.Equal(t, "past-ok", sig.result, "过去时间触发 handler 必须执行且返回值透传")
		assert.Nil(t, sig.reason, "过去时间触发=正常到期语义，reason=nil")
		assert.Nil(t, sig.err)
	case <-time.After(2 * time.Second):
		t.Fatal("过去时间 execAt 任务未执行")
	}

	// 确认无重复投递
	select {
	case sig := <-cb.executed:
		t.Fatalf("过去时间任务重复执行：%+v", sig)
	default:
	}
}

// TestDisarmLateFireNoPanics Disarm 后 timer 迟触发不得 panic，不误杀池复用后的新任务
func TestDisarmLateFireNoPanics(t *testing.T) {
	task := newTask(context.Background(), "r2-latefire", func(_ context.Context) (any, error) {
		return "poison", nil
	})

	// cc 按值捕获 t.cancel——迟触发闭包内禁止解引用 t
	cc := task.cancel
	task.timer = time.AfterFunc(5*time.Millisecond, func() {
		cc(context.DeadlineExceeded)
	})

	// Disarm → reset → Put
	task.Disarm()
	task.reset()
	taskPool.Put(task)

	// 迟到的回调对已取消 cancelCtx 做 no-op，不得 panic
	assert.NotPanics(t, func() { cc(context.DeadlineExceeded) })

	// 池对象复用后，新任务 ctx 不被旧迟触发误杀
	ran := make(chan struct{}, 1)
	reused := newTask(context.Background(), "r2-reuse", func(_ context.Context) (any, error) {
		ran <- struct{}{}
		return "reuse-ok", nil
	})
	assert.Nil(t, reused.ctx.Err(), "复用任务初始 ctx 必须未取消")
	assert.NotPanics(t, func() { cc(context.DeadlineExceeded) }, "旧 cc 再次迟到不得 panic")
	assert.Nil(t, reused.ctx.Err(), "旧 cancelCtx 已终态，迟触发 no-op 不得误杀复用任务")

	// 复用任务正常触发执行
	reused.start()
	reused.EarlyReturn()
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("复用任务未能正常触发执行")
	}
	reused.Wait()
}

// TestDisarmDeleteRaceStress Delete × 濒到期任务循环放大竞态，不得 panic 或死锁
func TestDisarmDeleteRaceStress(t *testing.T) {
	s := New(NewConfig())
	defer s.Stop()

	for i := 0; i < 200; i++ {
		id, err := s.SetAt(fmt.Sprintf("r2-race-%d", i), func(_ context.Context) (any, error) {
			return "raced", nil
		}, time.Now().Add(time.Millisecond))
		assert.Nil(t, err)
		s.Delete(id)
	}
}
