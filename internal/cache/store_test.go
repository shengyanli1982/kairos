package cache

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCacheDeleteWinner Cache 级并发删除，恰有 1 个胜出者
func TestCacheDeleteWinner(t *testing.T) {
	c := NewCache()
	c.Set("key1", "value1")

	const numRoutines = 50
	type deleteResult struct {
		value   any
		deleted bool
	}
	results := make([]deleteResult, numRoutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numRoutines)
	for i := 0; i < numRoutines; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			value, deleted := c.Delete("key1")
			results[idx] = deleteResult{value: value, deleted: deleted}
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	for i := 0; i < numRoutines; i++ {
		if results[i].deleted {
			winners++
			assert.Equal(t, "value1", results[i].value, "胜出者必须拿到被移除的值；the winner must observe the removed value")
		} else {
			assert.Nil(t, results[i].value, "败者必须得到 nil；losers must observe nil")
		}
	}
	assert.Equal(t, 1, winners, "同一 key 并发删除必须恰有 1 个胜出者；exactly one winner per key")
	assert.Equal(t, 0, c.Count())
}

// TestCacheGetWith Cache 级 GetWith：命中与未命中语义
func TestCacheGetWith(t *testing.T) {
	c := NewCache()
	c.Set("key1", "value1")

	called := false
	var got any
	ok := c.GetWith("key1", func(value any) {
		called = true
		got = value
	})
	assert.True(t, ok)
	assert.True(t, called)
	assert.Equal(t, "value1", got)

	missCalled := false
	ok = c.GetWith("missing", func(value any) { missCalled = true })
	assert.False(t, ok)
	assert.False(t, missCalled)
}

// TestCacheSetNX Cache 级 SetNX：不存在则写入，已存在则不写，并发抢占恰有 1 个胜者
func TestCacheSetNX(t *testing.T) {
	c := NewCache()

	actual, loaded := c.SetNX("key1", "value1")
	assert.False(t, loaded)
	assert.Equal(t, "value1", actual)

	actual, loaded = c.SetNX("key1", "value2")
	assert.True(t, loaded)
	assert.Equal(t, "value1", actual, "已存在必须返回既有值且拒绝覆写；present keys return the existing value and refuse overwrites")

	const numRoutines = 50
	type claimResult struct {
		actual any
		loaded bool
	}
	results := make([]claimResult, numRoutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numRoutines)
	for i := 0; i < numRoutines; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			actual, loaded := c.SetNX("key2", idx)
			results[idx] = claimResult{actual: actual, loaded: loaded}
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	var winnerValue any
	for i := 0; i < numRoutines; i++ {
		if !results[i].loaded {
			winners++
			winnerValue = results[i].actual
		}
	}
	assert.Equal(t, 1, winners, "同一 key 并发 SetNX 必须恰有 1 个胜者；exactly one winner per key")
	for i := 0; i < numRoutines; i++ {
		if results[i].loaded {
			assert.Equal(t, winnerValue, results[i].actual, "败者 actual 必须全等于胜者值；losers must all observe the winner's value")
		}
	}
	v, _ := c.Get("key2")
	assert.Equal(t, winnerValue, v)
}

// TestCacheDeleteIf Cache 级 DeleteIf：match 真则删除，match 假或不存在则不删
func TestCacheDeleteIf(t *testing.T) {
	c := NewCache()
	c.Set("key1", "idA")

	assert.False(t, c.DeleteIf("key1", func(v any) bool { return v.(string) == "idB" }),
		"match 为假不得删除；a false match must not delete")
	v, exists := c.Get("key1")
	assert.True(t, exists)
	assert.Equal(t, "idA", v)

	assert.True(t, c.DeleteIf("key1", func(v any) bool { return v.(string) == "idA" }),
		"match 为真必须删除；a true match must delete")
	_, exists = c.Get("key1")
	assert.False(t, exists)

	assert.False(t, c.DeleteIf("missing", func(v any) bool { return true }),
		"不存在的 key 必须返回 false；an absent key must return false")
}

// TestDrainPrimitive Drain 原语：摘空、返回值全集、二次 Drain 为空、并发守恒
func TestDrainPrimitive(t *testing.T) {
	// Segment 级：摘空、全集返回、二次 Drain 为空
	seg := NewSegment()
	for i := 0; i < 5; i++ {
		seg.Set(fmt.Sprintf("seg-k%d", i), i)
	}
	segVals := seg.Drain()
	assert.Equal(t, 5, len(segVals), "Drain 必须返回全部 5 个值；Drain must return all 5 values")
	assert.ElementsMatch(t, []any{0, 1, 2, 3, 4}, segVals,
		"Drain 返回值必须是存储值全集；the returned slice must be exactly the stored value set")
	assert.Equal(t, 0, seg.Count(), "Drain 后存储必须为空；the storage must be empty after Drain")
	assert.Empty(t, seg.Drain(), "二次 Drain 必须返回空；a second Drain must return empty")

	// Cache 级：跨段汇总
	c := NewCache()
	for i := 0; i < 5; i++ {
		c.Set(fmt.Sprintf("cache-key-%d", i), i*10)
	}
	cacheVals := c.Drain()
	assert.Equal(t, 5, len(cacheVals), "Cache.Drain 必须跨段汇总全部 5 个值；Cache.Drain must aggregate all 5 values across segments")
	assert.ElementsMatch(t, []any{0, 10, 20, 30, 40}, cacheVals)
	assert.Equal(t, 0, c.Count(), "Cache.Drain 后必须为空；the cache must be empty after Drain")
	assert.Empty(t, c.Drain(), "二次 Cache.Drain 必须返回空；a second Cache.Drain must return empty")

	// 并发 Drain/Set：写入与摘除总量守恒
	const writers, keysPerWriter, drainers = 25, 8, 25
	const total = writers * keysPerWriter
	c2 := NewCache()
	var drainedTotal atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			<-start
			for j := 0; j < keysPerWriter; j++ {
				c2.Set(fmt.Sprintf("w%d-k%d", base, j), base*keysPerWriter+j)
			}
		}(w)
	}
	for d := 0; d < drainers; d++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			drainedTotal.Add(int64(len(c2.Drain())))
		}()
	}
	close(start)
	wg.Wait()

	// 收口 Drain
	drainedTotal.Add(int64(len(c2.Drain())))
	assert.Equal(t, int64(total), drainedTotal.Load(),
		"守恒：200 个写入值必须恰被摘除一次（无重复、无丢失）；conservation: all 200 written values must be evicted exactly once (no duplicates, no losses)")
	assert.Equal(t, 0, c2.Count(), "全部摘除后 Count 必须为 0；Count must be 0 after all evictions")
}
