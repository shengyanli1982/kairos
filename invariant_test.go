package kairos

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// i4EvictCallback 嵌入 EmptyCallback，仅覆写 OnTaskRemoved 作为摘除完成信号
type i4EvictCallback struct {
	EmptyCallback
	removed chan string
}

func (cb *i4EvictCallback) OnTaskRemoved(id, name string) {
	cb.removed <- id
}

// TestInvariantI1WaitInDelete wg.Done 必须先于删除收口，否则 executor 自胜路径死锁
func TestInvariantI1WaitInDelete(t *testing.T) {
	cb := &i4EvictCallback{removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("i1", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("executor 自胜 Delete 内含 Wait 死锁 — wg.Done 未先行")
	}
}

// i3RemovedSignal OnTaskRemoved 观测的 id/name 快照对
type i3RemovedSignal struct {
	id   string
	name string
}

// i3NameCallback 嵌入 EmptyCallback，仅覆写 OnTaskRemoved，转发 id/name 快照
type i3NameCallback struct {
	EmptyCallback
	removed chan i3RemovedSignal
}

func (cb *i3NameCallback) OnTaskRemoved(id, name string) {
	cb.removed <- i3RemovedSignal{id: id, name: name}
}

// TestInvariantI3ResetAfterDelete 删除收口先于 reset——OnTaskRemoved 收到的 name 为装配期值
func TestInvariantI3ResetAfterDelete(t *testing.T) {
	cb := &i3NameCallback{removed: make(chan i3RemovedSignal, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("i3-name", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	select {
	case sig := <-cb.removed:
		assert.Equal(t, id, sig.id)
		assert.NotEmpty(t, sig.name, "删除时 name 不得为空（reset 已先行）")
		assert.Equal(t, "i3-name", sig.name, "删除时 name 必须为装配期值")
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed")
	}
}

// TestInvariantI4EvictBeforeReset 任务从 taskCache 摘除必然在 reset 之前
func TestInvariantI4EvictBeforeReset(t *testing.T) {
	cb := &i4EvictCallback{removed: make(chan string, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	id, err := s.Set("i4", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Millisecond*50)
	assert.Nil(t, err)

	select {
	case removedID := <-cb.removed:
		assert.Equal(t, id, removedID)
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed")
	}

	got, err := s.Get(id)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, ErrTaskNotFound, "摘除后 Get 必须返回 NotFound")
	assert.Equal(t, 0, s.Count())
}

// TestPoolIdentity 池回收身份隔离：复用对象不得泄漏旧 id
func TestPoolIdentity(t *testing.T) {
	a := newTask(context.Background(), "A", nil)
	ch := make(chan TaskResult, 1)
	a.done = ch
	idA := a.GetMetadata().GetID()
	a.start()
	a.Cancel()

	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("task A never finished")
	}

	b := newTask(context.Background(), "B", nil)
	assert.NotEqual(t, idA, b.GetMetadata().GetID(), "池回收对象不得泄漏旧 id")
}
