package kairos

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestPoolFactoryDefaults 冷池工厂产物必须为零值投递态
func TestPoolFactoryDefaults(t *testing.T) {
	task := taskPool.New().(*Task) // 直调工厂，确定性冷池
	assert.Nil(t, task.owner)      // 零值投递态
	assert.Nil(t, task.done)
	assert.NotNil(t, task.metadata)
	assert.False(t, task.registered) // 池回收对象默认 standalone
}

// TestStandaloneNewTaskNoPanic standalone 全生命周期无 panic
func TestStandaloneNewTaskNoPanic(t *testing.T) {
	task := newTask(context.Background(), "n", nil) // 只构建不启动
	task.Wait()                                     // 未启动任务 wg 零值，Wait 立即返回
	// chan 作完成信号，投递先于 defer wg.Done
	ch := make(chan TaskResult, 1)
	task.done = ch
	task.start()
	task.Cancel()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("standalone executor never reached the delivery point")
	}
	// 删除收口由 executor goroutine 收尾，任何 panic 都会崩溃测试进程
}

// TestResetNoopGuards reset 后陈旧句柄退化 no-op
func TestResetNoopGuards(t *testing.T) {
	task := newTask(context.Background(), "n", nil)
	assert.NotEmpty(t, task.GetMetadata().GetID())
	task.reset()
	assert.Empty(t, task.GetMetadata().GetID())
	assert.Empty(t, task.GetMetadata().GetName())
	assert.Nil(t, task.metadata.handleFunc)
	assert.False(t, task.registered)
	task.Cancel()      // 守卫 → no-op
	task.EarlyReturn() // 同上
	task.Wait()        // wg 零值，立即返回
}

// i5NoZombieCallback 覆写 OnTaskExecuted / OnTaskRemoved
type i5NoZombieCallback struct {
	EmptyCallback
	executed chan string
	removed  chan string
}

func (cb *i5NoZombieCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	cb.executed <- id
}

func (cb *i5NoZombieCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// TestInvariantI5NoZombie 过去时间任务不得先完成后注册（僵尸条目）
func TestInvariantI5NoZombie(t *testing.T) {
	cb := &i5NoZombieCallback{
		executed: make(chan string, 1),
		removed:  make(chan string, 1),
	}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	_, err := s.SetAt("past", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Now().Add(-time.Second))
	assert.Nil(t, err)

	// 超时守卫仅 fail-fast，不参与同步判定
	select {
	case <-cb.executed:
	case <-time.After(2 * time.Second):
		t.Fatal("task not executed")
	}

	// 用 OnTaskRemoved 作摘除完成信号
	select {
	case <-cb.removed:
	case <-time.After(2 * time.Second):
		t.Fatal("zombie entry: removed never fired")
	}
	assert.Equal(t, 0, s.Count())
}
