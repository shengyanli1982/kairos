package main

import (
	"context"
	"fmt"
	"time"

	ks "github.com/shengyanli1982/kairos"
)

func main() {
	config := ks.NewConfig()

	scheduler := ks.New(config)
	defer scheduler.Stop()

	// 添加任务并获取任务 ID
	taskID, err := scheduler.Set("test_task", func(ctx context.Context) (result any, err error) {
		time.Sleep(time.Millisecond * 100) // 模拟负载
		return nil, nil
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

	fmt.Printf("%% [MAIN] Task can be retrieved, id: %s, name: %s\n", task.GetMetadata().GetID(), task.GetMetadata().GetName())
}
