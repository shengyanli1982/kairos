package kairos

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// 基准纪律要点：
//   - setup 后 ResetTimer；循环后先 StopTimer 再 Stop，teardown 移出计时
//   - RunParallel 内零共享变量；读型基准结果必须消费防死码消除
//   - 周期清理防积压；验证用小迭代（-benchtime=10x），禁止默认 1s
//
// 六族分类：A 注册族 / B 查询族 / C 完成删除族 / D 缓存原语族(见 internal/cache) / E 并发族 / F 生命周期族 / G 到期执行族

const (
	benchLongDelay = time.Hour // 基准期内永不触发执行
	benchCleanBatch = 64       // 每 64 次迭代摘除一批防积压
	benchQueryPoolSize = 256   // 查询型基准固定任务池规模
)

// benchNoopHandler 即时返回的空 handler，不污染计时口径
func benchNoopHandler(context.Context) (any, error) { return nil, nil }

// benchSink* 包级 sink，仅单 goroutine 基准使用，防死码消除
var (
	benchSinkTask *Task
	benchSinkChan <-chan TaskResult
	benchSinkInt  int
)

// benchRegisterPool 预注册固定规模的长 delay 查询池，返回任务 ID 列表
func benchRegisterPool(b *testing.B, s *Scheduler, namePrefix string) []string {
	b.Helper()
	ids := make([]string, benchQueryPoolSize)
	for i := range ids {
		id, err := s.Set(namePrefix+"-"+strconv.Itoa(i), benchNoopHandler, benchLongDelay)
		if err != nil {
			b.Fatal(err)
		}
		ids[i] = id
	}
	return ids
}

// ---------------------------------------------------------------------
// A 注册族
// ---------------------------------------------------------------------

// BenchmarkSchedulerSet 非 uniqued 模式下 Set 注册吞吐，含周期清理防积压
func BenchmarkSchedulerSet(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	ids := make([]string, 0, benchCleanBatch)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		id, err := s.Set("bench-set", benchNoopHandler, benchLongDelay)
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)

		if len(ids) == benchCleanBatch {
			b.StopTimer()
			for _, cid := range ids {
				s.Delete(cid)
			}
			ids = ids[:0]
			b.StartTimer()
		}
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerSetAtUniquedDuplicate uniqued 模式下同名重复注册的 dup 快路径
func BenchmarkSchedulerSetAtUniquedDuplicate(b *testing.B) {
	s := New(NewConfig().WithUniqued(true))
	defer s.Stop()

	winner, err := s.SetAt("bench-dup", benchNoopHandler, time.Now().Add(benchLongDelay))
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		id, err := s.Set("bench-dup", benchNoopHandler, benchLongDelay)
		if err != nil {
			b.Fatal(err)
		}
		if id != winner {
			b.Fatalf("uniqued duplicate returned non-winner id: %s", id)
		}
	}

	b.StopTimer()
	s.Stop()
}

// ---------------------------------------------------------------------
// B 查询族
// ---------------------------------------------------------------------

// BenchmarkSchedulerGet 按 ID 查询存活任务（分片定位 + 段锁读）
func BenchmarkSchedulerGet(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	ids := benchRegisterPool(b, s, "bench-get")

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		task, err := s.Get(ids[i%benchQueryPoolSize])
		if err != nil {
			b.Fatal(err)
		}
		benchSinkTask = task
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerGetByName uniqued 模式下按名称反查任务
func BenchmarkSchedulerGetByName(b *testing.B) {
	s := New(NewConfig().WithUniqued(true))
	defer s.Stop()

	ids := benchRegisterPool(b, s, "bench-gbn")
	names := make([]string, benchQueryPoolSize)
	for i := range ids {
		names[i] = "bench-gbn-" + strconv.Itoa(i)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		task, err := s.GetByName(names[i%benchQueryPoolSize])
		if err != nil {
			b.Fatal(err)
		}
		benchSinkTask = task
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerList List 元数据快照（逐段遍历 + TaskInfo 拷贝）
func BenchmarkSchedulerList(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	benchRegisterPool(b, s, "bench-list")

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		infos := s.List()
		if len(infos) != benchQueryPoolSize {
			b.Fatalf("list size = %d, want %d", len(infos), benchQueryPoolSize)
		}
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerCount 任务计数（逐段加锁读 len 求和）
func BenchmarkSchedulerCount(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	benchRegisterPool(b, s, "bench-count")

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		benchSinkInt += s.Count()
	}

	b.StopTimer()
	s.Stop()
}

// ---------------------------------------------------------------------
// C 完成与删除族
// ---------------------------------------------------------------------

// BenchmarkSchedulerDone 获取任务结果通道（段锁读 ref.done）
func BenchmarkSchedulerDone(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	ids := benchRegisterPool(b, s, "bench-done")

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		ch, err := s.Done(ids[i%benchQueryPoolSize])
		if err != nil {
			b.Fatal(err)
		}
		benchSinkChan = ch
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerDeleteChurn 注册+删除成对 churn 全链路吞吐
func BenchmarkSchedulerDeleteChurn(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		id, err := s.Set("bench-del", benchNoopHandler, benchLongDelay)
		if err != nil {
			b.Fatal(err)
		}
		s.Delete(id)
	}

	b.StopTimer()
	s.Stop()
}

// ---------------------------------------------------------------------
// E 并发族
// ---------------------------------------------------------------------

// BenchmarkSchedulerSetParallel RunParallel 并发注册，含 worker 本地周期清理
func BenchmarkSchedulerSetParallel(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		ids := make([]string, 0, benchCleanBatch)
		for pb.Next() {
			id, err := s.Set("bench-set-par", benchNoopHandler, benchLongDelay)
			if err != nil {
				b.Error(err)
				continue
			}
			ids = append(ids, id)
			if len(ids) == benchCleanBatch {
				for j := range ids {
					s.Delete(ids[j])
				}
				ids = ids[:0]
			}
		}
		for j := range ids {
			s.Delete(ids[j])
		}
	})

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerGetParallel RunParallel 并发查询（分片定位 + 段锁竞争读）
func BenchmarkSchedulerGetParallel(b *testing.B) {
	s := New(DefaultConfig())
	defer s.Stop()

	ids := benchRegisterPool(b, s, "bench-get-par")

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		n := 0
		for pb.Next() {
			task, err := s.Get(ids[n%benchQueryPoolSize])
			if err != nil {
				b.Error(err)
				n++
				continue
			}
			if task == nil {
				b.Error("nil task from Get")
			}
			n++
		}
	})

	b.StopTimer()
	s.Stop()
}

// ---------------------------------------------------------------------
// F 生命周期族
// ---------------------------------------------------------------------

// BenchmarkSchedulerLifecycle 空调度器 New+Stop 循环成本
func BenchmarkSchedulerLifecycle(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		s := New(DefaultConfig())
		s.Stop()
	}
}

// BenchmarkSchedulerStopWithPendingTasks Stop 对 1000 个挂起任务的全量 teardown 成本
func BenchmarkSchedulerStopWithPendingTasks(b *testing.B) {
	const pending = 1000

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s := New(DefaultConfig())
		for j := 0; j < pending; j++ {
			if _, err := s.Set("bench-stop", benchNoopHandler, benchLongDelay); err != nil {
				s.Stop()
				b.Fatal(err)
			}
		}
		b.StartTimer()
		s.Stop()
	}
}

// ---------------------------------------------------------------------
// G 到期执行族
// ---------------------------------------------------------------------

const (
	benchExpireDelay      = 50 * time.Microsecond // 短延迟，保证每次迭代内到期
	benchExpireBatch      = 256                    // 稳态基准每批任务数
	benchExpireBatchDelay = time.Millisecond       // 批量到期延迟，大于注册总时长
)

var benchSinkResult TaskResult

// benchExpireCallback G 族专用回调：OnTaskRemoved 经缓冲 chan 发完成信号
type benchExpireCallback struct {
	EmptyCallback
	removed chan struct{}
}

func (c *benchExpireCallback) OnTaskRemoved(id, name string) {
	c.removed <- struct{}{}
}

// BenchmarkSchedulerExpireLifecycle 短 delay 任务完整生命周期吞吐（Set→到期→执行→删除收口六环节全链路）
func BenchmarkSchedulerExpireLifecycle(b *testing.B) {
	cb := &benchExpireCallback{removed: make(chan struct{}, 1)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		id, err := s.Set("bench-expire", benchNoopHandler, benchExpireDelay)
		if err != nil {
			b.Fatal(err)
		}
		ch, err := s.Done(id)
		if err != nil {
			b.Fatal(err)
		}
		r := <-ch
		if r.Err != nil {
			b.Fatalf("expire result err = %v", r.Err)
		}
		benchSinkResult = r
		<-cb.removed
	}

	b.StopTimer()
	s.Stop()
}

// BenchmarkSchedulerExpireSteadyState 固定批量到期任务稳态吞吐（注册移出计时，等待整批完成）
func BenchmarkSchedulerExpireSteadyState(b *testing.B) {
	cb := &benchExpireCallback{removed: make(chan struct{}, benchExpireBatch)}
	s := New(NewConfig().WithCallback(cb))
	defer s.Stop()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := 0; j < benchExpireBatch; j++ {
			if _, err := s.Set("bench-expire-ss", benchNoopHandler, benchExpireBatchDelay); err != nil {
				s.Stop()
				b.Fatal(err)
			}
		}
		b.StartTimer()
		for j := 0; j < benchExpireBatch; j++ {
			<-cb.removed
		}
	}

	b.StopTimer()
	s.Stop()
}
