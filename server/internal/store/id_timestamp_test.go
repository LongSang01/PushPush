package store

import (
	"sync"
	"testing"
)

func TestTimestampIDsConcurrentAndRestartFloor(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	const perWorker = 200
	idCh := make(chan int64, workers*perWorker)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				idCh <- st.NextID()
			}
		}()
	}
	wg.Wait()
	close(idCh)

	seen := make(map[int64]bool, workers*perWorker)
	var maxID int64
	for id := range idCh {
		if id < 1_700_000_000_000 {
			t.Fatalf("ID 不是 13 位毫秒时间戳: %d", id)
		}
		if seen[id] {
			t.Fatalf("ID 重复: %d", id)
		}
		seen[id] = true
		if id > maxID {
			maxID = id
		}
	}

	g, err := st.EnsurePullRateGroup("时间戳组", 30, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if g.ID < 1_700_000_000_000 {
		t.Fatalf("分组 ID 应为时间戳: %d", g.ID)
	}
	src := &PullSource{Slug: "custom_ts_id", Name: "ts", YAML: "name: ts\nrequest:\n  url: https://example.com\n"}
	if err := st.CreatePullSource(src); err != nil {
		t.Fatal(err)
	}
	task := &PullTask{
		SourceID: src.ID, Name: "ts-task", ParamsJSON: "{}", Cron: "0 9 * * *",
		Timezone: "Asia/Shanghai", RateGroupID: g.ID, GroupIDsJSON: "[]", Enabled: true,
	}
	if err := st.CreatePullTask(task); err != nil {
		t.Fatal(err)
	}
	if task.ID < 1_700_000_000_000 {
		t.Fatalf("任务 ID 应为时间戳: %d", task.ID)
	}

	for i := 0; i < 120; i++ {
		st.AddPullRun(&PullRun{TaskID: task.ID, RateGroupID: g.ID, StartedAt: task.CreatedAt + int64(i), Result: "unchanged"})
	}
	var cnt int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM pull_runs WHERE task_id=?`, task.ID).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 50 {
		t.Fatalf("pull_runs 应保留最新 50 条，实际 %d 条", cnt)
	}
	runs, err := st.ListPullRuns(task.ID, 100)
	if err != nil || len(runs) != 50 {
		t.Fatalf("ListPullRuns 应返回 50 条: len=%d err=%v", len(runs), err)
	}
	for i := 1; i < len(runs); i++ {
		if runs[i].ID >= runs[i-1].ID {
			t.Fatal("ListPullRuns 未按 ID 倒序排列")
		}
	}
	if runs[0].StartedAt != task.CreatedAt+119 {
		t.Fatalf("最新一条记录被误删: %+v", runs[0])
	}
	st.Close()

	st2, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if id := st2.NextID(); id <= maxID {
		t.Fatalf("重启后 ID 未延续单调递增：got=%d, prevMax=%d", id, maxID)
	}
}
