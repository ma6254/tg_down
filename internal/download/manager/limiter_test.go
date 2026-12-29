package manager

import (
	"testing"

	"github.com/ma6254/tg_down/internal/config"
	"github.com/ma6254/tg_down/internal/utils"
)

// TestClampValues 确认并发数收敛到合法区间。
func TestClampValues(t *testing.T) {
	if got := clampWorkers(0); got != 1 {
		t.Errorf("clampWorkers(0) = %d", got)
	}
	if got := clampWorkers(99); got != MaxWorkers {
		t.Errorf("clampWorkers(99) = %d", got)
	}
	if got := clampThreads(0); got != 1 {
		t.Errorf("clampThreads(0) = %d", got)
	}
	if got := clampThreads(99); got != 8 {
		t.Errorf("clampThreads(99) = %d", got)
	}
}

// TestDownloadLimits 确认从 settings 读取并行文件数与线程数，读不到时退回启动参数。
func TestDownloadLimits(t *testing.T) {
	t.Setenv("TG_DOWN_HOME", t.TempDir())

	db, err := utils.OpenDatabase()
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	settings := config.NewStore(db)
	if err := settings.Set(config.KeyDownloadWorkers, "3"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(config.KeyDownloadThreads, "6"); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	manager := New(Config{RootDir: t.TempDir(), Workers: 2})
	workers, threads := manager.downloadLimits(db)
	if workers != 3 || threads != 6 {
		t.Errorf("downloadLimits = %d/%d，期望 3/6", workers, threads)
	}

	// 配置读不到（空库）时用配置项的默认值（1 个文件 / 4 个线程）。
	t.Setenv("TG_DOWN_HOME", t.TempDir())
	manager = New(Config{RootDir: t.TempDir(), Workers: 2})
	empty, err := utils.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	workers, threads = manager.downloadLimits(empty)
	if workers != 1 || threads != DefaultThreads {
		t.Errorf("空库 downloadLimits = %d/%d，期望 1/%d", workers, threads, DefaultThreads)
	}
}
