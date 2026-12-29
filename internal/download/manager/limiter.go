package manager

import "github.com/ma6254/tg_down/internal/download/runner"

// clampWorkers 把并行文件数收敛到 1..MaxWorkers。
func clampWorkers(value int) int {
	if value < 1 {
		return 1
	}
	if value > MaxWorkers {
		return MaxWorkers
	}
	return value
}

// clampThreads 把单文件线程数收敛到 1..runner.MaxThreads。
func clampThreads(value int) int {
	if value < 1 {
		return 1
	}
	if value > runner.MaxThreads {
		return runner.MaxThreads
	}
	return value
}
