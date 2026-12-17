package cache

import (
	"strconv"
	"testing"
)

// 基准纪律要点：
//   - setup 后 ResetTimer；写入型基准循环后先 StopTimer 再清理，移出计时
//   - RunParallel 内零共享变量；读型基准结果必须消费防死码消除
//   - 写入型基准复用固定键池（1024 键），map 规模恒定无增长噪声
//   - 验证用小迭代（-benchtime=10x），禁止默认 1s
//
// 六族分类：本文件承担 D 缓存原语族（Cache 层 xxhash 分片 + 段锁）与 E 并发族缓存侧

const (
	benchKeyPoolSize = 1024 // 写入型基准键池规模
	benchSegKeySize  = 64   // 单段微基准键池规模
)

// benchSink* 包级 sink，仅单 goroutine 基准使用，防死码消除
var (
	benchSinkValue any
	benchSinkInt   int
)

// benchKeyPool 生成固定键池
func benchKeyPool(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = "bench-key-" + strconv.Itoa(i)
	}
	return keys
}

// benchPrefill 预填充全部键池（值固定为键下标 int）
func benchPrefill(c *Cache, keys []string) {
	for i := range keys {
		c.Set(keys[i], i)
	}
}

// ---------------------------------------------------------------------
// D 缓存原语族（Cache 层：xxhash 分片定位 + 段锁）
// ---------------------------------------------------------------------

// BenchmarkCacheSet 分片覆盖写入（xxhash 定位 + 段锁 + map 赋值）
func BenchmarkCacheSet(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		c.Set(keys[i%benchKeyPoolSize], i)
	}
}

// BenchmarkCacheGetHit 分片命中读取（分片定位 + 段锁 + map 查找）
func BenchmarkCacheGetHit(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		v, ok := c.Get(keys[i%benchKeyPoolSize])
		if !ok {
			b.Fatal("unexpected miss on prefilled key")
		}
		benchSinkValue = v
	}
}

// BenchmarkCacheSetNXHit SetNX 命中路径（不写入，仅检查存在性）
func BenchmarkCacheSetNXHit(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		actual, loaded := c.SetNX(keys[i%benchKeyPoolSize], "bench-sentinel")
		if !loaded {
			b.Fatal("unexpected SetNX miss on prefilled key")
		}
		benchSinkValue = actual
	}
}

// BenchmarkCacheDeleteChurn 删除+回填成对 churn，维持 map 规模恒定的稳态删除吞吐
func BenchmarkCacheDeleteChurn(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		v, deleted := c.Delete(keys[i%benchKeyPoolSize])
		if !deleted {
			b.Fatal("unexpected delete loss on existing key")
		}
		if n, ok := v.(int); !ok || n != i%benchKeyPoolSize {
			b.Fatalf("unexpected deleted value: %v", v)
		}
		c.Set(keys[i%benchKeyPoolSize], i%benchKeyPoolSize)
	}
}

// BenchmarkCacheRange 全表遍历快照（逐段加锁 + 逐条回调）
func BenchmarkCacheRange(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		n := 0
		c.Range(func(key string, value any) { n++ })
		if n != benchKeyPoolSize {
			b.Fatalf("range count = %d, want %d", n, benchKeyPoolSize)
		}
	}
}

// BenchmarkCacheCount 全表计数求和（逐段加锁读 len）
func BenchmarkCacheCount(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		benchSinkInt += c.Count()
	}
}

// BenchmarkCacheDrain 全表摘除（逐段清空 + 汇总），重填充移出计时
func BenchmarkCacheDrain(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		values := c.Drain()
		if len(values) != benchKeyPoolSize {
			b.Fatalf("drain size = %d, want %d", len(values), benchKeyPoolSize)
		}
		b.StopTimer()
		benchPrefill(c, keys)
		b.StartTimer()
	}
}

// BenchmarkSegmentSetGet 单段微基准：无分片派发的段级写读成对开销
func BenchmarkSegmentSetGet(b *testing.B) {
	keys := benchKeyPool(benchSegKeySize)
	seg := NewSegment()
	for i := range keys {
		seg.Set(keys[i], i)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		k := i % benchSegKeySize
		seg.Set(keys[k], k)
		v, ok := seg.Get(keys[k])
		if !ok {
			b.Fatal("unexpected miss on segment key")
		}
		if n, ok := v.(int); !ok || n != k {
			b.Fatalf("unexpected segment value: %v", v)
		}
	}
}

// ---------------------------------------------------------------------
// E 并发族（缓存侧）
// ---------------------------------------------------------------------

// BenchmarkCacheParallelMixed RunParallel 并发写读混合（Set 覆盖写 / Get 命中读交替）
func BenchmarkCacheParallelMixed(b *testing.B) {
	keys := benchKeyPool(benchKeyPoolSize)
	c := NewCache()
	benchPrefill(c, keys)

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		n := 0
		for pb.Next() {
			k := keys[n%benchKeyPoolSize]
			if n%2 == 0 {
				c.Set(k, n)
			} else {
				if _, ok := c.Get(k); !ok {
					b.Error("unexpected miss on prefilled key")
				}
			}
			n++
		}
	})
}
