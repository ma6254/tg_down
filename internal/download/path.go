// Package download 负责下载文件的落盘规划：目录、文件名清洗、断点续传位置。
//
// 这里只做纯本地计算，不访问网络；实际传输在 internal/tgclient/mtproto。
package download

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// PartSize 是断点续传的对齐粒度，与 Telegram 单次 upload.getFile 上限一致（1 MiB）。
const PartSize = 1024 * 1024

// Plan 描述一个文件最终写到哪里、从哪里续传。
type Plan struct {
	FinalPath string // 下载完成后的路径
	PartPath  string // 下载中的 .part 路径
	Offset    int64  // 已下载字节数，按 PartSize 对齐
	Skip      bool   // 目标文件已存在且大小一致
}

// NewPlan 计算落盘位置。
//
// 规则：
//   - 目录为 <root>/<会话标题>（flat 时直接用 <root>）；
//   - 文件名清洗非法字符并限制长度；
//   - 已存在同名且大小一致的文件视为完成（force 或 overwrite 时忽略）；
//   - 同名但大小不同时追加 " (1)" 等后缀，避免覆盖；
//   - overwrite 时保留原文件名，完成后直接覆盖已有文件；
//   - force 时从零开始（忽略已有 .part），续传位置由传输层根据检查点设置。
func NewPlan(root, chatTitle, fileName string, size int64, flat, force, overwrite bool) (Plan, error) {
	return newPlan(root, chatTitle, fileName, size, flat, force, overwrite, nil)
}

var destinations = struct {
	sync.Mutex
	active map[string]bool
}{active: make(map[string]bool)}

func pathKey(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return strings.ToLower(filepath.Clean(path))
}

// ReservePlan 在整个传输期间占用目标路径。不同 Runner 也共享同一份登记表。
func ReservePlan(root, chatTitle, fileName string, size int64, flat, force, overwrite bool) (Plan, func(), error) {
	destinations.Lock()
	defer destinations.Unlock()
	plan, err := newPlan(root, chatTitle, fileName, size, flat, force, overwrite, destinations.active)
	if err != nil || plan.Skip {
		return plan, func() {}, err
	}
	key := pathKey(plan.FinalPath)
	destinations.active[key] = true
	return plan, func() {
		destinations.Lock()
		delete(destinations.active, key)
		destinations.Unlock()
	}, nil
}

func newPlan(root, chatTitle, fileName string, size int64, flat, force, overwrite bool, active map[string]bool) (Plan, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		root = "downloads"
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Plan{}, fmt.Errorf("创建下载目录 %s: %w", root, err)
	}

	name := SafeName(fileName, 180)
	if name == "" {
		name = "file"
	}

	dir := root
	if !flat {
		dir = filepath.Join(root, SafeName(chatTitle, 80))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Plan{}, fmt.Errorf("创建下载目录 %s: %w", dir, err)
	}

	final := filepath.Join(dir, name)
	ext := filepath.Ext(final)
	stem := strings.TrimSuffix(final, ext)
	for i := 0; i < 1000; i++ {
		candidate := final
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		if active[pathKey(candidate)] {
			if overwrite {
				return Plan{}, fmt.Errorf("目标正在下载: %s", candidate)
			}
			continue
		}
		info, err := os.Stat(candidate)
		if err != nil && !os.IsNotExist(err) {
			return Plan{}, err
		}
		if err == nil && !overwrite {
			if i == 0 && !force && !info.IsDir() && size > 0 && info.Size() == size {
				return Plan{FinalPath: candidate, Skip: true}, nil
			}
			continue
		}
		return Plan{FinalPath: candidate, PartPath: candidate + ".part"}, nil
	}
	return Plan{}, fmt.Errorf("没有可用的目标路径: %s", final)
}

// TaskPartPath 与最终文件的序号无关，暂停恢复时仍可定位到同一份数据。
func TaskPartPath(final string, id uint) string {
	return filepath.Join(filepath.Dir(final), ".tg-down", fmt.Sprintf("task-%d.part", id))
}

// SafeName 清洗文件名：替换 Windows 非法字符与控制字符、去掉首尾空格和点，
// 处理保留设备名，并按字符（而非字节）截断到 max 个字符。
func SafeName(raw string, max int) string {
	const invalid = `<>:"/\|?*`

	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r < 32 || strings.ContainsRune(invalid, r) {
			b.WriteRune('_')
			continue
		}
		b.WriteRune(r)
	}

	name := strings.Trim(b.String(), " .")
	if name == "" {
		return ""
	}

	base := strings.TrimSuffix(name, filepath.Ext(name))
	if isReservedName(base) {
		name = "_" + name
	}

	if max > 0 {
		runes := []rune(name)
		if len(runes) > max {
			name = string(runes[:max])
			name = strings.TrimRight(name, " .")
		}
	}
	return name
}

// isReservedName 判断 Windows 保留设备名（CON、NUL、COM1 等）。
func isReservedName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 {
		prefix := upper[:3]
		digit := upper[3]
		if (prefix == "COM" || prefix == "LPT") && digit >= '1' && digit <= '9' {
			return true
		}
	}
	return false
}
