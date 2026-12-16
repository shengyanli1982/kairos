package cache

import (
	"github.com/cespare/xxhash/v2"
)

const (
	// segmentCount 分片数量（256）
	segmentCount = uint64(1 << 8)

	// segmentsOptVal 用于哈希取模的掩码值
	segmentsOptVal = segmentCount - 1
)

// Cache 基于分片的高并发键值缓存
type Cache struct {
	segments []*Segment
}

// NewCache 创建一个新的 Cache 实例
func NewCache() *Cache {
	segments := make([]*Segment, segmentCount)
	for i := uint64(0); i < segmentCount; i++ {
		segments[i] = NewSegment()
	}

	return &Cache{
		segments: segments,
	}
}

// Get 根据键获取值
func (c *Cache) Get(key string) (value any, ok bool) {
	return c.segments[xxhash.Sum64String(key)&segmentsOptVal].Get(key)
}

// Set 设置键值对
func (c *Cache) Set(key string, value any) {
	c.segments[xxhash.Sum64String(key)&segmentsOptVal].Set(key, value)
}

// Delete 删除指定键，返回被移除的值与胜出标志。
func (c *Cache) Delete(key string) (value any, deleted bool) {
	return c.segments[xxhash.Sum64String(key)&segmentsOptVal].Delete(key)
}

// GetWith 在段锁临界区内读取指定键的值（fn 限制同 Segment.GetWith）。
func (c *Cache) GetWith(key string, fn func(value any)) (ok bool) {
	return c.segments[xxhash.Sum64String(key)&segmentsOptVal].GetWith(key, fn)
}

// Range 顺序遍历全部分片，对每个键值对执行 fn（fn 限制同 Segment.Range）。
// 内部原语：仅供包内快照消费，禁止对外导出。
func (c *Cache) Range(fn func(key string, value any)) {
	for i := uint64(0); i < segmentCount; i++ {
		c.segments[i].Range(fn)
	}
}

// SetNX 段锁内原子抢占写入。
func (c *Cache) SetNX(key string, value any) (actual any, loaded bool) {
	return c.segments[xxhash.Sum64String(key)&segmentsOptVal].SetNX(key, value)
}

// DeleteIf 段锁内条件删除（match 限制同 Segment.DeleteIf）。
func (c *Cache) DeleteIf(key string, match func(v any) bool) (deleted bool) {
	return c.segments[xxhash.Sum64String(key)&segmentsOptVal].DeleteIf(key, match)
}

// Drain 顺序遍历全部分片逐段 Drain，汇总返回全部摘除的值。
func (c *Cache) Drain() []any {
	values := make([]any, 0)
	for i := uint64(0); i < segmentCount; i++ {
		values = append(values, c.segments[i].Drain()...)
	}
	return values
}

// Count 返回缓存中的键值对总数
func (c *Cache) Count() int {
	count := 0
	for i := uint64(0); i < segmentCount; i++ {
		count += c.segments[i].Count()
	}
	return count
}
