package kairos

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// testSchedCallback 测试回调，removed 通道承接 OnTaskRemoved 信号
type testSchedCallback struct {
	removed chan string
}

func (tc *testSchedCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	fmt.Printf("Task executed, id: %s, name: %s, data: %v, reason: %v, err: %v\n", id, name, result, reason, err)
}

func (tc *testSchedCallback) OnTaskAdded(id, name string, execAt time.Time) {
	fmt.Printf("Task added, id: %s, name: %s, execAt: %s\n", id, name, execAt.String())
}

func (tc *testSchedCallback) OnTaskRemoved(id, name string) {
	fmt.Printf("Task removed, id: %s, name: %s\n", id, name)
	tc.removed <- id
}

func (tc *testSchedCallback) OnTaskDuplicated(id, name string) {
	fmt.Printf("Task duplicated, id: %s, name: %s\n", id, name)
}

// waitRemoved 等待摘除完成信号并返回 id
func waitRemoved(t *testing.T, removed chan string) string {
	t.Helper()
	select {
	case id := <-removed:
		return id
	case <-time.After(2 * time.Second):
		t.Fatal("task never removed within the guard window")
		return ""
	}
}

// waitDelivery 等待 Done 通道投递
func waitDelivery(t *testing.T, ch <-chan TaskResult) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("done channel never delivered within the guard window")
	}
}

// TestScheduler_Set 测试 Set 方法：添加任务并在延迟后执行
func TestScheduler_Set(t *testing.T) {
	config := NewConfig().WithCallback(&testSchedCallback{removed: make(chan string, 10)})
	scheduler := New(config)

	// 注册期内逐任务取出 Done channel
	dones := make([]<-chan TaskResult, 0, 10)
	for i := 0; i < 10; i++ {
		index := i
		taskID, err := scheduler.Set("test", func(_ context.Context) (result any, err error) {
			return fmt.Sprintf("test task: %d", index), nil
		}, time.Millisecond*200)

		assert.NotEmpty(t, taskID)
		assert.Nil(t, err)

		task, err := scheduler.Get(taskID)

		assert.NotNil(t, task)
		assert.Nil(t, err)

		ch, doneErr := scheduler.Done(taskID)
		assert.Nil(t, doneErr)
		dones = append(dones, ch)
	}

	// 等待 10 个任务全部执行投递完成
	for _, ch := range dones {
		waitDelivery(t, ch)
	}

	scheduler.Stop()

	assert.Equal(t, 0, scheduler.Count())
}

// TestScheduler_SetAt 测试 SetAt 方法：在指定时间执行任务
func TestScheduler_SetAt(t *testing.T) {
	config := NewConfig().WithCallback(&testSchedCallback{removed: make(chan string, 10)})
	scheduler := New(config)

	// 注册期内逐任务取出 Done channel
	dones := make([]<-chan TaskResult, 0, 10)
	for i := 0; i < 10; i++ {
		index := i
		taskID, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
			return fmt.Sprintf("test task: %d", index), nil
		}, time.Now().Add(time.Millisecond*200))

		assert.NotEmpty(t, taskID)
		assert.Nil(t, err)

		task, err := scheduler.Get(taskID)

		assert.NotNil(t, task)
		assert.Nil(t, err)

		ch, doneErr := scheduler.Done(taskID)
		assert.Nil(t, doneErr)
		dones = append(dones, ch)
	}

	// 等待 10 个任务全部执行投递完成
	for _, ch := range dones {
		waitDelivery(t, ch)
	}

	scheduler.Stop()

	assert.Equal(t, 0, scheduler.Count())
}

// TestScheduler_Delete 测试 Delete 方法：添加任务后立即删除
func TestScheduler_Delete(t *testing.T) {
	config := NewConfig().WithCallback(&testSchedCallback{removed: make(chan string, 10)}).WithUniqued(true)
	scheduler := New(config)

	for i := 0; i < 10; i++ {
		index := i
		taskID, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
			return fmt.Sprintf("test task: %d", index), nil
		}, time.Now().Add(time.Millisecond*200))

		assert.NotEmpty(t, taskID)
		assert.Nil(t, err)

		task, err := scheduler.Get(taskID)

		assert.NotNil(t, task)
		assert.Nil(t, err)

		assert.Equal(t, 1, scheduler.uniqCache.Count())
		assert.Equal(t, 1, scheduler.taskCache.Count())

		scheduler.Delete(taskID)

		task, err = scheduler.Get(taskID)

		assert.Nil(t, task)
		assert.ErrorIs(t, err, ErrTaskNotFound, "Task should not be found")
	}

	scheduler.Stop()

	assert.Equal(t, 0, scheduler.Count())
}

// TestScheduler_Stop 测试 Stop 方法：停止调度器后所有任务应被清理
func TestScheduler_Stop(t *testing.T) {
	config := NewConfig().WithCallback(&testSchedCallback{removed: make(chan string, 10)})
	scheduler := New(config)

	for i := 0; i < 10; i++ {
		index := i
		taskID, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
			return fmt.Sprintf("test task: %d", index), nil
		}, time.Now().Add(time.Millisecond*200))

		assert.NotEmpty(t, taskID)
		assert.Nil(t, err)

		task, err := scheduler.Get(taskID)

		assert.NotNil(t, task)
		assert.Nil(t, err)
	}

	scheduler.Stop()

	assert.Equal(t, 0, scheduler.Count())
}

// TestScheduler_TaskWithoutDuplicated 测试唯一性模式：同名任务在存活期间返回相同 ID
func TestScheduler_TaskWithoutDuplicated(t *testing.T) {
	cb := &testSchedCallback{removed: make(chan string, 4)}
	config := NewConfig().WithCallback(cb).WithUniqued(true)
	scheduler := New(config)

	taskId1, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
		return "test task", nil
	}, time.Now().Add(time.Millisecond*200))

	assert.NotEmpty(t, taskId1)
	assert.Nil(t, err)

	task, err := scheduler.Get(taskId1)

	assert.NotNil(t, task)
	assert.Nil(t, err)

	taskId2, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
		return "test task", nil
	}, time.Now().Add(time.Millisecond*200))

	assert.NotEmpty(t, taskId2)
	assert.Nil(t, err)

	task, err = scheduler.Get(taskId2)

	assert.NotNil(t, task)
	assert.Nil(t, err)

	assert.Equal(t, taskId1, taskId2, "Task IDs should be equal")

	// 等待 taskId1 触发完成且摘除，摘除完成后同名才能重新注册
	assert.Equal(t, taskId1, waitRemoved(t, cb.removed))

	taskId3, err := scheduler.SetAt("test", func(_ context.Context) (result any, err error) {
		return "test task", nil
	}, time.Now().Add(time.Millisecond*200))

	assert.NotEmpty(t, taskId3)
	assert.Nil(t, err)

	task, err = scheduler.Get(taskId3)

	assert.NotNil(t, task)
	assert.Nil(t, err)

	assert.NotEqual(t, taskId1, taskId3, "Task IDs should not be equal")

	// 等待 taskId3 执行投递完成
	ch3, doneErr := scheduler.Done(taskId3)
	assert.Nil(t, doneErr)
	waitDelivery(t, ch3)

	scheduler.Stop()

	assert.Equal(t, 0, scheduler.Count())
}
