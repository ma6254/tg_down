package manager

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ma6254/tg_down/internal/config"
	"github.com/ma6254/tg_down/internal/database"
	"github.com/ma6254/tg_down/internal/utils"
)

// 使用空账号库让任务在启动后离线失败，阻塞失败事件模拟仍持有并发名额的传输。
func TestDispatchFIFO(t *testing.T) {
	for _, workers := range []int{1, 3} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			t.Setenv("TG_DOWN_HOME", t.TempDir())
			db, err := utils.OpenDatabase()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := config.NewStore(db).Set(config.KeyDownloadWorkers, fmt.Sprint(workers)); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 10; i++ {
				task := database.DownloadTask{Link: fmt.Sprint(i), Status: database.DownloadStatusPending}
				if i == 3 {
					task.Status = database.DownloadStatusFailed
				}
				if _, err := db.CreateDownloadTask(&task); err != nil {
					t.Fatal(err)
				}
			}
			prior := New(Config{})
			if _, err := prior.pause(2); err != nil {
				t.Fatal(err)
			}
			if _, err := prior.resume(2, false); err != nil {
				t.Fatal(err)
			}
			if _, err := prior.resume(3, true); err != nil {
				t.Fatal(err)
			}
			if _, err := prior.pause(5); err != nil {
				t.Fatal(err)
			}
			prior.Stop(context.Background())

			started := make(chan uint, 20)
			release := make(chan struct{}, 20)
			m := New(Config{OnEvent: func(e Event) {
				if e.Type != EventTaskUpdate {
					return
				}
				switch e.Task.Row.Status {
				case database.DownloadStatusRunning:
					started <- e.Task.Row.ID
				case database.DownloadStatusFailed:
					<-release
				}
			}})
			if err := m.Start(); err != nil {
				t.Fatal(err)
			}
			defer m.Stop(context.Background())
			defer close(release)
			want := []uint{1, 4, 6, 7, 8, 9, 10, 2, 3}
			for i, id := range want {
				if i >= workers {
					select {
					case n := <-started:
						t.Fatalf("slot exceeded: %d", n)
					case <-time.After(15 * time.Millisecond):
					}
					release <- struct{}{}
				}
				select {
				case got := <-started:
					if got != id {
						t.Fatalf("position %d: got %d want %d", i, got, id)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("stalled before %d", id)
				}
			}
		})
	}
}

// 模拟升级前未分配序号的任务，超过旧版的 1000 条预取和 200 条展示限制。
func TestLongQueueAfterRestart(t *testing.T) {
	t.Setenv("TG_DOWN_HOME", t.TempDir())
	db, err := utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1005) INSERT INTO download_tasks(link,status) SELECT 'old-'||i,'pending' FROM n").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.RequeueDownload(1, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	task := database.DownloadTask{Link: "new", Status: database.DownloadStatusPending}
	if _, err := db.CreateDownloadTask(&task); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.ListQueue(200)
	if err != nil || len(rows) != 1006 {
		t.Fatalf("queue length %d: %v", len(rows), err)
	}
	if rows[0].ID != 2 || rows[1003].ID != 1005 || rows[1004].ID != 1 || rows[1005].ID != task.ID {
		t.Fatal("unexpected ordering after restart")
	}
	if err := db.Exec("UPDATE download_tasks SET status='done' WHERE id BETWEEN 2 AND 1004").Error; err != nil {
		t.Fatal(err)
	}
	head, ok, err := db.NextDownload()
	if err != nil || !ok || head.ID != 1005 {
		t.Fatalf("lost head: %v %v", head, err)
	}
	if err := db.UpdateDownloadTask(1, map[string]any{"status": database.DownloadStatusRunning}); err != nil {
		t.Fatal(err)
	}
	rows, err = db.ListQueue(2)
	if err != nil || len(rows) != 5 || rows[0].ID != 1 || rows[1].ID != 1005 || rows[2].ID != task.ID {
		t.Fatalf("active tasks and history: %v %v", rows, err)
	}
}
