package kairos

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestGetByName GetByName 四场景：uniqued 命中/未命中、非 uniqued 自然落空、非 running 快速失败
func TestGetByName(t *testing.T) {
	// (a)(b) uniqued 命中/未命中
	s := New(NewConfig().WithUniqued(true))
	defer s.Stop()

	id, err := s.Set("query-name", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Second*10) // 远期触发
	assert.Nil(t, err)

	byName, err := s.GetByName("query-name")
	assert.Nil(t, err)
	assert.NotNil(t, byName)

	byID, err := s.Get(id)
	assert.Nil(t, err)
	assert.Same(t, byID, byName, "GetByName 命中必须与 Get(id) 返回同一指针；a hit must return the very same pointer as Get(id)")

	missed, err := s.GetByName("missing-name")
	assert.Nil(t, missed)
	assert.ErrorIs(t, err, ErrTaskNotFound)

	// (c) 非 uniqued 模式：uniqCache 从不写入 → 自然 NotFound
	s2 := New(NewConfig())
	id2, err := s2.Set("plain-name", func(_ context.Context) (any, error) {
		return nil, nil
	}, time.Second*10)
	assert.Nil(t, err)
	assert.NotEmpty(t, id2)

	plain, err := s2.GetByName("plain-name")
	assert.Nil(t, plain)
	assert.ErrorIs(t, err, ErrTaskNotFound, "非 uniqued 模式必须自然 NotFound（禁止新增哨兵）；non-uniqued must naturally miss")

	// (d) 非 running → ErrSchedulerNotRunning
	s2.Stop()
	stopped, err := s2.GetByName("plain-name")
	assert.Nil(t, stopped)
	assert.ErrorIs(t, err, ErrSchedulerNotRunning, "running 检查必须先于 not-found；the running check must come first")
}

// TestListSnapshot List 快照语义：注入 N=5 条目逐项相等，Delete 后不含该条，空调度器 len==0
func TestListSnapshot(t *testing.T) {
	s := New(NewConfig()) // 非 uniqued：id 由返回值记录
	defer s.Stop()

	const n = 5
	expected := make([]TaskInfo, 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("list-%d", i)
		execAt := time.Now().Add(time.Duration(i+1) * time.Hour) // 远期触发
		id, err := s.SetAt(name, func(_ context.Context) (any, error) {
			return nil, nil
		}, execAt)
		assert.Nil(t, err)
		expected = append(expected, TaskInfo{ID: id, Name: name, ExecAt: execAt})
	}

	infos := s.List()
	assert.Len(t, infos, n)
	// ElementsMatch O(n²)，N 小无碍
	assert.ElementsMatch(t, expected, infos, "List 快照必须与注入值逐项相等；the snapshot must equal the injected tuples item by item")

	// Delete 后不再含该条
	s.Delete(expected[0].ID)
	infos = s.List()
	assert.Len(t, infos, n-1)
	for _, info := range infos {
		assert.NotEqual(t, expected[0].ID, info.ID, "已删除任务不得出现在快照中；a deleted task must not appear in the snapshot")
	}

	// 空调度器
	s2 := New(NewConfig())
	defer s2.Stop()
	assert.Len(t, s2.List(), 0)
}

// TestQueryConcurrent 50 goroutine 混杂操作，验证 -race 干净、Count 归零
func TestQueryConcurrent(t *testing.T) {
	s := New(NewConfig().WithUniqued(true)) // uniqued：GetByName 命中路径入并发面
	defer s.Stop()

	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			name := fmt.Sprintf("qc-%d", i)
			id, err := s.Set(name, func(_ context.Context) (any, error) {
				return i, nil
			}, time.Millisecond*time.Duration(20+i%30))
			if err != nil {
				t.Errorf("goroutine %d: Set failed: %v", i, err)
				return
			}

			// GetByName：命中（存活期）或 NotFound（已自然完成）皆合法
			if task, err := s.GetByName(name); err == nil {
				assert.NotNil(t, task)
			} else {
				assert.ErrorIs(t, err, ErrTaskNotFound)
			}

			// List 快照并发读，字段非空
			for _, info := range s.List() {
				assert.NotEmpty(t, info.ID)
				assert.NotEmpty(t, info.Name)
			}

			ch, doneErr := s.Done(id)
			if doneErr != nil {
				// 已自然完成 → NotFound 合法
				assert.ErrorIs(t, doneErr, ErrTaskNotFound)
				return
			}

			select {
			case <-ch: // 每生命周期恰好一次投递
			case <-time.After(5 * time.Second): // 守卫仅 fail-fast
				t.Errorf("goroutine %d: delivery never arrived", i)
				s.Delete(id)
				return
			}

			s.Delete(id) // 收尾清理
		}(i)
	}
	wg.Wait()

	assert.Equal(t, 0, s.Count(), "全部条目必须已摘除")
}
