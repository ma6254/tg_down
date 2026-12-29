package manager

import (
	"context"
	"testing"
	"time"

	"github.com/ma6254/tg_down/internal/database"

	"github.com/ma6254/tg_down/internal/tgclient/mtproto"
	"github.com/ma6254/tg_down/internal/utils"
)

// TestEnqueueMediaAllowOverLimit 确认超过上限的媒体默认跳过，显式强制时仍落库。
func TestEnqueueMediaAllowOverLimit(t *testing.T) {
	t.Setenv("TG_DOWN_HOME", t.TempDir())

	db, err := utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	m := New(Config{Workers: 1})
	t.Cleanup(func() { m.Stop(context.Background()) })

	media := &mtproto.Media{
		Link:         "https://t.me/a/4",
		FileName:     "big.mp4",
		Size:         mtproto.MaxFileSize + 1,
		Downloadable: false,
	}

	var skipped CreateResult
	skippedBatch := newSubmission(m, mtproto.Session{}, 1, false, false, &skipped)
	skippedBatch.add(mtproto.Peer{}, media, "", 0)
	if err := skippedBatch.commit(db); err != nil {
		t.Fatal(err)
	}
	if len(skipped.Created) != 0 || len(skipped.Skipped) != 1 {
		t.Fatalf("未强制时结果 = %+v，期望 skipped 1 条", skipped)
	}

	var forced CreateResult
	forcedBatch := newSubmission(m, mtproto.Session{}, 1, false, true, &forced)
	forcedBatch.add(mtproto.Peer{}, media, "", 0)
	if err := forcedBatch.commit(db); err != nil {
		t.Fatal(err)
	}
	if len(forced.Created) != 1 {
		t.Fatalf("强制时结果 = %+v，期望创建 1 个任务", forced)
	}
	task, err := db.GetDownloadTask(forced.Created[0])
	if err != nil {
		t.Fatal(err)
	}
	if !task.AllowOverLimit {
		t.Error("任务没有落库 allow_over_limit 标记")
	}
	if task.FileSize != media.Size {
		t.Errorf("file_size = %d，期望 %d", task.FileSize, media.Size)
	}
}

// 模拟 worker 收到取消信号后仍在落盘，恢复必须等旧 worker 完全退出。
func TestPauseAndImmediateResume(t *testing.T) {
	t.Setenv("TG_DOWN_HOME", t.TempDir())
	db, err := utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task := database.DownloadTask{Link: "https://t.me/a/42", Status: database.DownloadStatusRunning, Overwrite: true, SavePath: "video.mp4"}
	if created, err := db.CreateDownloadTask(&task); err != nil || !created {
		t.Fatalf("create: %v", err)
	}
	m := New(Config{Workers: 1})
	defer m.Stop(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := &downloadRun{cancel: cancel, done: make(chan struct{})}
	m.runs[task.ID] = run
	paused, resumed := make(chan error, 1), make(chan error, 1)
	go func() { _, err := m.pause(task.ID); paused <- err }()
	select {
	case <-ctx.Done():
	case err := <-paused:
		t.Fatalf("pause returned before cancellation: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("cancel timeout")
	}
	go func() { _, err := m.resume(task.ID, false); resumed <- err }()
	select {
	case err := <-resumed:
		t.Fatalf("premature resume: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	m.mu.Lock()
	delete(m.runs, task.ID)
	m.mu.Unlock()
	close(run.done)
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	if err := <-resumed; err != nil {
		t.Fatal(err)
	}
	got, err := db.GetDownloadTask(task.ID)
	if err != nil || got.Status != database.DownloadStatusPending || got.SavePath != task.SavePath || !got.Overwrite || got.QueueOrder <= task.QueueOrder {
		t.Fatalf("resume: %+v %v", got, err)
	}
}
