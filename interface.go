package kairos

import (
	"context"
	"time"
)

// TaskHandleFunc 任务处理函数类型：接收执行上下文，返回数据和错误。
// execCtx 经 WithoutCancel 派生，触发时必未取消；可选叠加 WithTimeout。
// 守约实现应在 execCtx.Done() 后尽快返回（仅 ctx 取消，不强杀 goroutine）。
type TaskHandleFunc = func(ctx context.Context) (data any, err error)

// Callback 任务生命周期回调接口。
// 回调应快速返回；阻塞会阻塞对应流程。实现必须线程安全，可自多个 goroutine 并发调用。
// Callback 实现不得调用 Stop（死锁风险）。用户回调永远排在状态变更之后。
// executor 侧 OnTaskExecuted panic 被 recover 静默收口；其余路径 panic 自然传播。
type Callback interface {
	OnTaskAdded(id, name string, execAt time.Time)
	OnTaskExecuted(id, name string, result any, reason, err error)
	OnTaskRemoved(id, name string)
	OnTaskDuplicated(id, name string)
}

// EmptyCallback 空回调实现
type EmptyCallback struct{}

func (EmptyCallback) OnTaskExecuted(id, name string, result any, reason, err error) {}
func (EmptyCallback) OnTaskRemoved(id, name string)                                {}
func (EmptyCallback) OnTaskAdded(id, name string, execAt time.Time)                {}
func (EmptyCallback) OnTaskDuplicated(id, name string)                              {}

// NewEmptyTaskCallback 创建空回调实例
func NewEmptyTaskCallback() *EmptyCallback { return &EmptyCallback{} }
