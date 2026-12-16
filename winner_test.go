package kairos

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// removedSignal OnTaskRemoved 收到的 (id, name) 快照
type removedSignal struct {
	id   string
	name string
}

// winnerTestCallback 覆写 OnTaskRemoved，作为 teardown 完成的同步边
type winnerTestCallback struct {
	EmptyCallback
	removed chan removedSignal
}

func (cb *winnerTestCallback) OnTaskRemoved(id, name string) {
	cb.removed <- removedSignal{id: id, name: name}
}

// TestLoserZeroAction 败者零动作 + 陈旧句柄断言：晚到 Delete 无 panic、陈旧句柄操作全部 no-op
func TestLoserZeroAction(t *testing.T) {
	cb := &winnerTestCallback{removed: make(chan removedSignal, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("loser-zero-action", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*200)
	assert.Nil(t, err)

	// 到期前留存陈旧句柄
	stale, err := s.Get(id)
	assert.Nil(t, err)
	assert.NotNil(t, stale)

	// 等 executor 自胜 teardown 完成
	select {
	case sig := <-cb.removed:
		assert.Equal(t, id, sig.id)
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed: executor self-win teardown did not complete")
	}

	// 晚到 Delete = 败者：零动作
	assert.NotPanics(t, func() { s.Delete(id) })
	assert.Equal(t, 0, s.Count(), "败者 Delete 不得改变任务数量")

	// 陈旧句柄断言：身份已清零，Cancel/Wait 退化为 no-op
	assert.NotPanics(t, func() { stale.Cancel() }, "陈旧句柄 Cancel 必须 no-op")
	assert.NotPanics(t, func() { stale.Wait() }, "陈旧句柄 Wait 必须立即返回")
	assert.Equal(t, "", stale.GetMetadata().GetID(),
		"胜出者 reset 必须清零陈旧句柄身份")
}

// TestWinnerTeardownOrder 胜出者 teardown 次序：name 快照先于 reset
func TestWinnerTeardownOrder(t *testing.T) {
	cb := &winnerTestCallback{removed: make(chan removedSignal, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	const taskName = "winner-teardown-order"
	// 远期触发：任务不会自然到期，用户 Delete 即唯一同步胜出者（uniqued 关闭，简化构造）
	id, err := s.Set(taskName, func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Second*10)
	assert.Nil(t, err)

	// 用户 Delete = 同步胜出者：抢删 → Cancel → name 快照 → Wait → reset+Put → TaskRef.Reset+Put → OnTaskRemoved
	s.Delete(id)

	// 超时守卫仅 fail-fast，不参与同步判定
	select {
	case sig := <-cb.removed:
		assert.Equal(t, id, sig.id)
		assert.NotEmpty(t, sig.name,
			"name 快照必须先于 reset：OnTaskRemoved 收到空 name 即次序违例；OnTaskRemoved saw an empty name: the snapshot must precede reset")
		assert.Equal(t, taskName, sig.name)
	case <-time.After(2 * time.Second):
		t.Fatal("OnTaskRemoved never fired after the winning Delete")
	}

	assert.Equal(t, 0, s.Count())
}
