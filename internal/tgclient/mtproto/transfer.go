package mtproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/downloader"
)

// gotd 的写入循环串行调用 WriteAt，但各块可能乱序到达。
// pending 只保存块的结束位置，避免首块慢时在内存堆积媒体内容。
type prefixWriter struct {
	file                *os.File
	identity            string
	prefix, saved, size int64
	pending             map[int64]int64
}

func (w *prefixWriter) WriteAt(data []byte, off int64) (int, error) {
	end := off + int64(len(data))
	if off < w.prefix || off%downloadPartSize != 0 || (w.size > 0 && end > w.size) {
		return 0, fmt.Errorf("分块位置异常: %d..%d", off, end)
	}
	n, err := w.file.WriteAt(data, off)
	if err != nil {
		return n, err
	}
	if n != len(data) {
		return n, io.ErrShortWrite
	}
	w.pending[off] = end
	for {
		next, ok := w.pending[w.prefix]
		if !ok {
			break
		}
		delete(w.pending, w.prefix)
		w.prefix = next
	}
	if w.prefix-w.saved >= 32*downloadPartSize && w.prefix != w.size {
		return n, w.checkpoint()
	}
	return n, nil
}

func (w *prefixWriter) checkpoint() error {
	off := w.prefix - w.prefix%downloadPartSize
	if off <= w.saved {
		return nil
	}
	if err := w.file.Sync(); err != nil {
		return err
	}
	path := w.file.Name() + ".resume"
	tmp := path + ".tmp"
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%s %d\n", w.identity, off)), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	w.saved = off
	return nil
}

func resumeOffset(path, identity string, size int64) int64 {
	b, err := os.ReadFile(path + ".resume")
	if err != nil || !strings.HasPrefix(string(b), identity+" ") {
		return 0
	}
	off, err := strconv.ParseInt(strings.TrimSpace(string(b[len(identity)+1:])), 10, 64)
	if err != nil || off <= 0 || off%downloadPartSize != 0 || (size > 0 && off > size) {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() < off {
		return 0
	}
	return off
}

func transfer(ctx context.Context, b *downloader.Builder, path, identity string, size, offset int64) (err error) {
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	flags := os.O_RDWR
	if offset == 0 {
		// 先废弃旧检查点，避免重下过程中断后误用旧记录。
		if e := os.Remove(path + ".resume"); e != nil && !os.IsNotExist(e) {
			return e
		}
		flags |= os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if offset > 0 {
		if resumeOffset(path, identity, size) != offset {
			return errors.New("续传检查点已变化")
		}
		if err = f.Truncate(offset); err != nil {
			return err
		}
		b = b.WithOffset(offset)
	}
	w := &prefixWriter{file: f, identity: identity, size: size, prefix: offset, saved: offset, pending: make(map[int64]int64)}
	_, err = b.Parallel(ctx, w)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && (len(w.pending) != 0 || (size > 0 && w.prefix != size)) {
		err = fmt.Errorf("下载不完整，连续写入 %d 字节，预期 %d: %w", w.prefix, size, io.ErrUnexpectedEOF)
	}
	if err != nil {
		return errors.Join(err, w.checkpoint())
	}
	return f.Sync()
}
