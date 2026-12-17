package main

import (
	"context"
	"fmt"
	"time"

	ks "github.com/shengyanli1982/kairos"
)

// demoSchedCallback 示例回调实现
type demoSchedCallback struct{}

func (tc *demoSchedCallback) OnTaskExecuted(id, name string, result any, reason, err error) {
	fmt.Printf("# [CALLBACK] Task executed, id: %s, name: %s, data: %v, reason: %v, err: %v\n", id, name, result, reason, err)
}

func (tc *demoSchedCallback) OnTaskAdded(id, name string, execAt time.Time) {
	fmt.Printf("# [CALLBACK] Task added, id: %s, name: %s, execAt: %s\n", id, name, execAt.String())
}

func (tc *demoSchedCallback) OnTaskRemoved(id, name string) {
	fmt.Printf("# [CALLBACK] Task removed, id: %s, name: %s\n", id, name)
}

func (tc *demoSchedCallback) OnTaskDuplicated(id, name string) {
	fmt.Printf(">>> [CALLBACK] Task duplicated , id: %s, name: %s\n", id, name)
}

func main() {
	config := ks.NewConfig().WithCallback(&demoSchedCallback{}).WithUniqued(true)

	scheduler := ks.New(config)

	for i := 0; i < 10; i++ {
		index := i
		taskName := fmt.Sprintf("test_task_%d", index)

		taskID, err := scheduler.Set(taskName, func(ctx context.Context) (result any, err error) {
			return taskName, nil
		}, time.Millisecond*200)

		if err != nil {
			fmt.Printf("%% [MAIN] Error: %s\n", err.Error())
			return
		}

		task, err := scheduler.Get(taskID)
		if err != nil {
			fmt.Printf("%% [MAIN] Error: %s\n", err.Error())
			return
		}

		fmt.Printf("%% [MAIN] Task %d can be retrieved, id: %s, name: %s\n", index, task.GetMetadata().GetID(), task.GetMetadata().GetName())
	}

	// 添加同名任务触发重复检测
	repeatTaskName := "test_task_9"
	taskID, err := scheduler.Set(repeatTaskName, func(ctx context.Context) (result any, err error) {
		return repeatTaskName, nil
	}, time.Millisecond*200)

	if err != nil {
		fmt.Printf("%% [MAIN] Error: %s\n", err.Error())
		return
	}

	fmt.Printf("%% [MAIN] The duplicate task can be retrieved, id: %s, name: %s\n", taskID, repeatTaskName)

	// 等待任务执行
	time.Sleep(time.Millisecond * 500)

	scheduler.Stop()
}
