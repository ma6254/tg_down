package mtproto

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type partSource struct {
	downloader.Client
	data  []byte
	stall int64
}

func (s partSource) UploadGetFile(ctx context.Context, r *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	if r.Offset == s.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start := min(int(r.Offset), len(s.data))
	return &tg.UploadFile{Bytes: s.data[start:min(start+r.Limit, len(s.data))], Type: &tg.StorageFileUnknown{}}, nil
}
func (s partSource) builder(size int64) *downloader.Builder {
	return downloader.NewDownloader().WithPartSize(downloadPartSize).Download(s, &tg.InputDocumentFileLocation{}).WithSize(size).WithThreads(4)
}

func TestInterruptedParallelResume(t *testing.T) {
	const size = 4 * downloadPartSize
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(1 + i/downloadPartSize)
	}
	for _, stall := range []int64{0, downloadPartSize} {
		path := filepath.Join(t.TempDir(), "file.part")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		b := partSource{data: data, stall: stall}.builder(size).WithProgress(func(done, total int64) {
			if done == 3*downloadPartSize {
				cancel()
			}
		})
		err := transfer(ctx, b, path, "media", size, 0)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected interruption, got %v", err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Size() != size {
			t.Fatalf("expected full length sparse file: %v %v", info, err)
		}
		off := resumeOffset(path, "media", size)
		if off != stall || resumeOffset(path, "other", size) != 0 {
			t.Fatalf("unsafe offset %d, expected %d", off, stall)
		}
		err = transfer(context.Background(), partSource{data: data, stall: -1}.builder(size), path, "media", size, off)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("resumed content mismatch: %v", err)
		}
	}
}

func TestShortDownloadRejected(t *testing.T) {
	b := partSource{data: []byte("short"), stall: -1}.builder(100)
	err := transfer(context.Background(), b, filepath.Join(t.TempDir(), "short.part"), "short", 100, 0)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short file accepted: %v", err)
	}
}
func TestPoolLifetime(t *testing.T) {
	c := new(telegram.Client)
	a, releaseA := sharePools(c, 4)
	b, releaseB := sharePools(c, 4)
	if a != b {
		t.Fatal("pool not shared")
	}
	releaseA()
	d, releaseD := sharePools(c, 4)
	if d != b {
		t.Fatal("pool closed too soon")
	}
	releaseB()
	releaseD()
	e, releaseE := sharePools(c, 4)
	defer releaseE()
	if e == a {
		t.Fatal("closed pool reused")
	}
}
func TestRetryPolicy(t *testing.T) {
	if retryable(context.Canceled) || retryable(tgerr.New(400, "FILE_REFERENCE_EXPIRED")) || retryable(tgerr.New(420, "FLOOD_WAIT_3")) || retryable(os.ErrPermission) {
		t.Fatal("unexpected retry")
	}
	if !retryable(io.ErrUnexpectedEOF) || !retryable(tgerr.New(500, "INTERNAL")) {
		t.Fatal("missing transient retry")
	}
}
