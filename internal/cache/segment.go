package cache

import "sync"

// Segment 线程安全的键值存储分片
type Segment struct {
	lock    sync.Mutex
	storage map[string]any
}

// NewSegment 创建一个新的 Segment 实例
func NewSegment() *Segment {
	return &Segment{
		lock:    sync.Mutex{},
		storage: make(map[string]any),
	}
}

// Get 根据键获取值
func (s *Segment) Get(key string) (any, bool) {
	s.lock.Lock()
	defer s.lock.Unlock()

	value, exists := s.storage[key]
	return value, exists
}

// Set 设置键值对
func (s *Segment) Set(key string, value any) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.storage[key] = value
}

// Delete 删除指定键，返回被移除的值与胜出标志。
// 并发删除同一 key 时恰有一个胜出者（deleted=true），其余为败者（nil, false）。
func (s *Segment) Delete(key string) (value any, deleted bool) {
	s.lock.Lock()
	defer s.lock.Unlock()

	value, deleted = s.storage[key]
	if deleted {
		delete(s.storage, key)
	}
	return value, deleted
}

// GetWith 在段锁临界区内读取指定键的值，仅当键存在时调用 fn 并返回 ok=true。
// fn 限制：仅做纯数据读取/拷贝，禁止引用逃逸到锁外；禁止回调；禁止调用任何 cache API（段锁不可重入，会死锁）。
func (s *Segment) GetWith(key string, fn func(value any)) (ok bool) {
	s.lock.Lock()
	defer s.lock.Unlock()

	value, ok := s.storage[key]
	if ok {
		fn(value)
	}
	return ok
}

// Range 在段锁临界区内顺序遍历全部键值对，对每对执行 fn（内部原语，仅供包内快照消费）。
// fn 限制：仅做纯数据拷贝，禁止引用逃逸到锁外；禁止回调；禁止调用任何 cache API（段锁不可重入，会死锁）。
func (s *Segment) Range(fn func(key string, value any)) {
	s.lock.Lock()
	defer s.lock.Unlock()

	for key, value := range s.storage {
		fn(key, value)
	}
}

// SetNX 段锁内原子抢占写入：key 不存在则写入返回 (value, false)；已存在返回 (既有值, true)。
func (s *Segment) SetNX(key string, value any) (actual any, loaded bool) {
	s.lock.Lock()
	defer s.lock.Unlock()

	if v, ok := s.storage[key]; ok {
		return v, true
	}
	s.storage[key] = value
	return value, false
}

// DeleteIf 段锁内条件删除：key 存在且 match(value)=true 则删除并返回 true，否则返回 false。
// match 在段锁内执行：仅做纯值比较，禁止回调，禁止调用任何 cache API（会死锁）。
func (s *Segment) DeleteIf(key string, match func(v any) bool) (deleted bool) {
	s.lock.Lock()
	defer s.lock.Unlock()

	value, ok := s.storage[key]
	if ok && match(value) {
		delete(s.storage, key)
		return true
	}
	return false
}

// Drain 段锁内摘走全部值并清空存储，返回摘除的值集合。
// 段锁内仅做纯内存摘除，禁止等待/回调；同一值在并发摘除中恰被返回一次。
func (s *Segment) Drain() []any {
	s.lock.Lock()
	defer s.lock.Unlock()

	values := make([]any, 0, len(s.storage))
	for _, value := range s.storage {
		values = append(values, value)
	}
	clear(s.storage) // 纯内存摘除，保留底层桶复用
	return values
}

// Count 返回存储中的键值对数量
func (s *Segment) Count() int {
	s.lock.Lock()
	defer s.lock.Unlock()

	return len(s.storage)
}
