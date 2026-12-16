package cache

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSegment_Set(t *testing.T) {
	segment := NewSegment()

	// 设置单个键值对
	segment.Set("key1", "value1")
	v, _ := segment.Get("key1")
	assert.Equal(t, "value1", v)

	// 并发写入同一键，终态为任一写入者的值
	var wg sync.WaitGroup
	numRoutines := 10
	wg.Add(numRoutines)
	for i := 0; i < numRoutines; i++ {
		v := i
		go func() {
			defer wg.Done()
			segment.Set("key2", v)
		}()
	}
	wg.Wait()

	v, _ = segment.Get("key2")
	assert.Contains(t, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, v.(int))
}

func TestSegment_Delete(t *testing.T) {
	segment := NewSegment()

	// 删除已存在的键
	segment.Set("key1", "value1")
	v, deleted := segment.Delete("key1")
	assert.Equal(t, "value1", v)
	assert.True(t, deleted)
	got, exists := segment.Get("key1")
	assert.Nil(t, got)
	assert.False(t, exists)

	// 删除不存在的键
	v, deleted = segment.Delete("key2")
	assert.Nil(t, v)
	assert.False(t, deleted)
}

func TestSegment_Count(t *testing.T) {
	segment := NewSegment()

	// 空分片
	assert.Equal(t, 0, segment.Count())

	// 非空分片
	segment.Set("key1", "value1")
	segment.Set("key2", "value2")
	assert.Equal(t, 2, segment.Count())
}

// TestSegmentDeleteWinner 并发删除同一 key，恰有 1 个胜出者
func TestSegmentDeleteWinner(t *testing.T) {
	segment := NewSegment()
	segment.Set("key1", "value1")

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
			value, deleted := segment.Delete("key1")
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
	assert.Equal(t, 0, segment.Count())
}

// TestGetWithInLock GetWith 锁内读：命中/未命中语义与锁内性验证
func TestGetWithInLock(t *testing.T) {
	t.Run("HitAndMiss", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "value1")

		// 命中：fn 收到值且 ok=true
		called := false
		var got any
		ok := segment.GetWith("key1", func(value any) {
			called = true
			got = value
		})
		assert.True(t, ok)
		assert.True(t, called)
		assert.Equal(t, "value1", got)

		// 未命中：fn 不执行且 ok=false
		missCalled := false
		ok = segment.GetWith("missing", func(value any) { missCalled = true })
		assert.False(t, ok)
		assert.False(t, missCalled)
	})

	t.Run("InLockProperty", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "value1")

		entered := make(chan struct{})
		release := make(chan struct{})
		getDone := make(chan bool, 1)
		go func() {
			ok := segment.GetWith("key1", func(value any) {
				close(entered)
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					t.Error("GetWith fn 未在限时内被放行（死锁风险）；GetWith fn was not released in time (deadlock risk)")
				}
			})
			getDone <- ok
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("fn 未进入段锁临界区：GetWith 未在持锁状态下执行 fn；fn never entered the critical section: GetWith did not run fn under the lock")
		}

		setDone := make(chan struct{})
		go func() {
			segment.Set("key1", "value2")
			close(setDone)
		}()

		// fn 持锁期间并发 Set 不得完成
		select {
		case <-setDone:
			close(release)
			t.Fatal("Set 与 fn 交错：GetWith 未在段锁内执行 fn；Set interleaved with fn: GetWith did not run fn inside the segment lock")
		default:
		}

		close(release)

		select {
		case <-setDone:
		case <-time.After(5 * time.Second):
			t.Fatal("release 后 Set 仍未完成；Set never completed after release")
		}

		select {
		case ok := <-getDone:
			assert.True(t, ok)
		case <-time.After(5 * time.Second):
			t.Fatal("GetWith 未返回；GetWith never returned")
		}

		v, exists := segment.Get("key1")
		assert.True(t, exists)
		assert.Equal(t, "value2", v, "release 后 Set 必须已生效；Set must have taken effect after release")
	})
}

// TestSegmentRange Range 全段遍历：快照性、空表零调用与锁内性验证
func TestSegmentRange(t *testing.T) {
	t.Run("FullTraversal", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "value1")
		segment.Set("key2", 2)
		segment.Set("key3", true)

		got := make(map[string]any)
		segment.Range(func(key string, value any) {
			got[key] = value
		})
		assert.Equal(t, map[string]any{"key1": "value1", "key2": 2, "key3": true}, got,
			"Range 必须遍历全部键值对且内容一致；Range must visit every pair with identical content")
	})

	t.Run("EmptyZeroCalls", func(t *testing.T) {
		segment := NewSegment()

		calls := 0
		segment.Range(func(key string, value any) { calls++ })
		assert.Equal(t, 0, calls, "空表 Range 必须零调用 fn；fn must never be called on an empty segment")
	})

	t.Run("InLockProperty", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "value1")

		entered := make(chan struct{})
		release := make(chan struct{})
		rangeDone := make(chan struct{})
		go func() {
			defer close(rangeDone)
			segment.Range(func(key string, value any) {
				close(entered)
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					t.Error("Range fn 未在限时内被放行（死锁风险）；Range fn was not released in time (deadlock risk)")
				}
			})
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("fn 未进入段锁临界区：Range 未在持锁状态下执行 fn；fn never entered the critical section: Range did not run fn under the lock")
		}

		setDone := make(chan struct{})
		go func() {
			defer close(setDone)
			segment.Set("key1", "value2")
		}()

		// fn 持锁期间并发 Set 不得完成
		select {
		case <-setDone:
			close(release)
			t.Fatal("Set 与 fn 交错：Range 未在段锁内执行 fn；Set interleaved with fn: Range did not run fn inside the segment lock")
		default:
		}

		close(release)

		select {
		case <-setDone:
		case <-time.After(5 * time.Second):
			t.Fatal("release 后 Set 仍未完成；Set never completed after release")
		}

		select {
		case <-rangeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Range 未返回；Range never returned")
		}

		v, exists := segment.Get("key1")
		assert.True(t, exists)
		assert.Equal(t, "value2", v, "release 后 Set 必须已生效；Set must have taken effect after release")
	})
}

// TestSegmentSetNX SetNX 原子写入：不存在则写入，已存在则不写，并发抢占恰有 1 个胜者
func TestSegmentSetNX(t *testing.T) {
	t.Run("AbsentStores", func(t *testing.T) {
		segment := NewSegment()

		actual, loaded := segment.SetNX("key1", "value1")
		assert.False(t, loaded, "不存在的 key 必须写入成功（loaded=false）；an absent key must be stored (loaded=false)")
		assert.Equal(t, "value1", actual)

		v, exists := segment.Get("key1")
		assert.True(t, exists)
		assert.Equal(t, "value1", v)
	})

	t.Run("PresentKeeps", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "old")

		actual, loaded := segment.SetNX("key1", "new")
		assert.True(t, loaded, "已存在的 key 不得被覆写（loaded=true）；a present key must not be overwritten (loaded=true)")
		assert.Equal(t, "old", actual, "actual 必须返回既有值；actual must carry the existing value")

		v, _ := segment.Get("key1")
		assert.Equal(t, "old", v, "既有值必须原样保留；the existing value must stay intact")
	})

	t.Run("ConcurrentSingleWinner", func(t *testing.T) {
		segment := NewSegment()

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
				actual, loaded := segment.SetNX("key1", idx)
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
				assert.Equal(t, i, winnerValue, "胜者 actual 必须为自己写入的值；the winner's actual must be its own value")
			}
		}
		assert.Equal(t, 1, winners, "同一 key 并发 SetNX 必须恰有 1 个胜者；exactly one winner per key")
		for i := 0; i < numRoutines; i++ {
			if results[i].loaded {
				assert.Equal(t, winnerValue, results[i].actual, "败者 actual 必须全等于胜者值；losers must all observe the winner's value")
			}
		}
		assert.Equal(t, 1, segment.Count())
	})
}

// TestSegmentDeleteIf DeleteIf 条件删除：match 真则删除，match 假或 key 不存在则不删
func TestSegmentDeleteIf(t *testing.T) {
	t.Run("MatchDeletes", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "idA")

		deleted := segment.DeleteIf("key1", func(v any) bool { return v.(string) == "idA" })
		assert.True(t, deleted, "match 为真必须删除；a true match must delete")

		_, exists := segment.Get("key1")
		assert.False(t, exists)
	})

	t.Run("MismatchKeeps", func(t *testing.T) {
		segment := NewSegment()
		segment.Set("key1", "idB")

		deleted := segment.DeleteIf("key1", func(v any) bool { return v.(string) == "idA" })
		assert.False(t, deleted, "match 为假不得删除；a false match must not delete")

		v, exists := segment.Get("key1")
		assert.True(t, exists)
		assert.Equal(t, "idB", v, "失配时既有映射必须原样保留；the existing mapping must stay intact on mismatch")
	})

	t.Run("AbsentNoMatchCall", func(t *testing.T) {
		segment := NewSegment()

		matchCalled := false
		deleted := segment.DeleteIf("missing", func(v any) bool {
			matchCalled = true
			return true
		})
		assert.False(t, deleted)
		assert.False(t, matchCalled, "key 不存在时 match 不得被调用；match must never run for an absent key")
	})
}
