package kairos

import "time"

// Config 调度器配置
type Config struct {
	callback    Callback
	uniqued     bool
	execTimeout time.Duration
}

// NewConfig 创建 Config 实例
func NewConfig() *Config {
	return &Config{
		callback: NewEmptyTaskCallback(),
	}
}

// DefaultConfig 默认 Config
func DefaultConfig() *Config {
	return NewConfig()
}

// WithCallback 设置回调函数
func (c *Config) WithCallback(callback Callback) *Config {
	c.callback = callback
	return c
}

// WithUniqued 设置任务唯一性：true 时同名任务禁止重复注册并触发 OnTaskDuplicated；
// false（默认）允许同名共存。
func (c *Config) WithUniqued(uniqued bool) *Config {
	c.uniqued = uniqued
	return c
}

// WithExecTimeout 设置 handler 执行超时。
// 零值/负值表示无界（Stop 可能无界等待，生产环境建议配置正值）。
// d>0 时 execCtx 超时后取消，守约 handler 尽快返回解除阻塞；不强杀 goroutine。
// execCtx 经 WithoutCancel 派生，不因 Stop 被取消，handler 最后应对动作可完成。
func (c *Config) WithExecTimeout(d time.Duration) *Config {
	c.execTimeout = d
	return c
}

// isConfigValid 校验并快照 Config，返回供调度器持有的独立副本。
// 快照后用户对原对象的修改不再影响调度器行为；callback 为接口仅拷贝引用。
// nil 退化为默认配置；callback 缺失补默认实现；全程零写回用户对象。
func isConfigValid(conf *Config) *Config {
	if conf == nil {
		return DefaultConfig()
	}
	snapshot := &Config{
		callback:    conf.callback,
		uniqued:     conf.uniqued,
		execTimeout: conf.execTimeout,
	}
	if snapshot.callback == nil {
		snapshot.callback = NewEmptyTaskCallback()
	}
	return snapshot
}
