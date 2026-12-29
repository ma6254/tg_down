package mtproto

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	downloadsvc "github.com/ma6254/tg_down/internal/download"
)

// downloadPartSize 是单次 upload.getFile 的字节数。Telegram 上限 1 MiB；
// 比 gotd 默认的 512 KiB 大一倍，可减少高延迟线路上的请求次数。
const downloadPartSize = 1024 * 1024

// maxDownloadAttempts 是单个文件的最大尝试次数（首次 + 3 次重试）。
// 代理偶尔会重置长连接，从 .part 继续即可。
const maxDownloadAttempts = 4

// MediaJob 是一个待下载的媒体文件。
type MediaJob struct {
	// 已开始的任务恢复时，同名同大小的文件可能是另一任务刚刚完成的。
	Started   bool
	TaskID    uint
	ChatTitle string
	FileName  string
	Size      int64
	Media     *Media
}

// DownloadOptions 控制下载行为；回调用于 CLI 输出进度。
type DownloadOptions struct {
	RootDir     string
	Concurrency int
	Threads     int
	// PoolSize 是每个文件所在 DC 的连接池大小；多条 TCP 连接可突破
	// 单连接在高延迟代理下的吞吐上限。
	PoolSize int
	Force    bool
	Flat     bool
	// Overwrite 为 true 时直接覆盖同名文件，而不是改用 " (1)" 后缀；
	// 与 Force 配合时从零开始重新下载。
	Overwrite bool

	// OnStart 在真正开始传输前调用；plan.Offset > 0 表示续传。
	OnStart func(job MediaJob, plan downloadsvc.Plan)
	// OnProgress 在每块数据写完后调用；callback 可能并发触发。
	OnProgress func(job MediaJob, done, total int64)
	// OnRetry 在单文件传输失败、即将重试时调用。
	OnRetry func(job MediaJob, attempt int, err error)
	// OnDone 在每个文件结束时调用（成功、跳过或失败都算），
	// 进度条实现据此完成或中止对应的条。
	OnDone func(result DownloadResult)
}

// DownloadResult 是单个文件的下载结果。
type DownloadResult struct {
	ChatTitle string
	FileName  string
	Path      string
	Size      int64
	Skipped   bool
	Resumed   bool
	Bytes     int64
	Err       error
}

// DownloadMedia 用多连接池并发下载多个媒体文件，支持 .part 断点续传。
//
// 单文件重试耗尽时取消本批次。
func (s Session) DownloadMedia(ctx context.Context, jobs []MediaJob, opts DownloadOptions) ([]DownloadResult, error) {
	opts = normalizeDownloadOptions(opts)

	results := make([]DownloadResult, len(jobs))
	err := s.runWithClient(ctx, func(ctx context.Context, client *telegram.Client, _ *tg.User) error {
		pools, release := sharePools(client, int64(opts.PoolSize))
		defer release()
		// 任一文件在重试后仍失败时停止整个队列，避免跳过它继续下后面的文件。
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			stopOnce sync.Once
			stopErr  error
		)

		work := make(chan int, len(jobs))
		for i := range jobs {
			work <- i
		}
		close(work)

		var wg sync.WaitGroup
		wg.Add(opts.Concurrency)
		for worker := 0; worker < opts.Concurrency; worker++ {
			go func() {
				defer wg.Done()
				for index := range work {
					if runCtx.Err() != nil {
						return
					}
					result := downloadOne(runCtx, pools, jobs[index], opts)
					results[index] = result
					if result.Err != nil && !errors.Is(result.Err, context.Canceled) {
						stopOnce.Do(func() {
							stopErr = result.Err
							cancel()
						})
						return
					}
				}
			}()
		}
		wg.Wait()
		if stopErr != nil {
			return stopErr
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// downloadPools 按 DC 懒创建多连接 invoker，所有文件共享。
//
// 单条 TCP 连接在高延迟代理下会被窗口/丢包限制，tdl 等工具默认用 8 条
// 连接（--pool）才跑满线路；这里用 gotd 的 Pool/DC 实现同样效果。
type downloadPools struct {
	users  int // guarded by shared.Mutex
	client *telegram.Client
	size   int64

	mu    sync.Mutex
	pools map[int]telegram.CloseInvoker
}

func newDownloadPools(client *telegram.Client, size int64) *downloadPools {
	return &downloadPools{
		client: client,
		size:   size,
		pools:  make(map[int]telegram.CloseInvoker),
	}
}

func (p *downloadPools) invoker(ctx context.Context, dc int) (tg.Invoker, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	current := p.client.Config().ThisDC
	if dc <= 0 {
		dc = current
	}
	if inv, ok := p.pools[dc]; ok {
		return inv, nil
	}

	var (
		inv telegram.CloseInvoker
		err error
	)
	if dc == current {
		inv, err = p.client.Pool(p.size)
	} else {
		inv, err = p.client.DC(ctx, dc, p.size)
	}
	if err != nil {
		return nil, fmt.Errorf("连接 DC %d: %w", dc, err)
	}
	p.pools[dc] = inv
	return inv, nil
}

func (p *downloadPools) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, inv := range p.pools {
		_ = inv.Close()
	}
}

// 同一登录连接和池容量下的并发批次共享 DC 池，最后一个批次退出时关闭。
type poolGroup struct {
	client *telegram.Client
	size   int64
}

var shared = struct {
	sync.Mutex
	groups map[poolGroup]*downloadPools
}{groups: make(map[poolGroup]*downloadPools)}

func sharePools(c *telegram.Client, size int64) (*downloadPools, func()) {
	key := poolGroup{c, size}
	shared.Lock()
	p := shared.groups[key]
	if p == nil {
		p = newDownloadPools(c, size)
		shared.groups[key] = p
	}
	p.users++
	shared.Unlock()
	return p, func() {
		shared.Lock()
		p.users--
		last := p.users == 0
		if last {
			delete(shared.groups, key)
		}
		shared.Unlock()
		if last {
			p.close()
		}
	}
}

// 在各文件的分块并发限制之外，限制整个进程同时执行的下载 RPC。
var rpcSlots = make(chan struct{}, 16)

func (r retryInvoker) invokeOnce(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	select {
	case rpcSlots <- struct{}{}:
		defer func() { <-rpcSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	inv, err := r.pools.invoker(ctx, r.dc)
	if err != nil {
		return err
	}
	return inv.Invoke(ctx, input, output)
}

func retryable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if rpc, ok := tgerr.As(err); ok {
		return rpc.Code >= 500 && rpc.Code < 600
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

// retryInvoker 在每个 upload.getFile RPC 上做透明重试：
// 代理重置单条连接时，换连接池里的其它连接重发当前分块，
// 而不是让整份文件失败。tdl 默认也带 retry 中间件。
type retryInvoker struct {
	pools    *downloadPools
	dc       int
	attempts int
}

func (r retryInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	var lastErr error
	for attempt := 1; attempt <= r.attempts; attempt++ {
		err := r.invokeOnce(ctx, input, output)
		if err == nil || !retryable(err) {
			return err
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == r.attempts {
			break
		}
		// 不在这里关闭整个连接池，避免影响其它并发分块；
		// 连接池内部会剔除失效连接，避免中断其他任务。
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
		}
	}
	return lastErr
}

// downloadOne 完成单个文件：规划路径、续传偏移、传输与重命名。
//
// 代理偶尔会重置 TCP 连接（wsasend: connection aborted）。此时从 .part 续传重试，而不是直接跳过文件。
func downloadOne(ctx context.Context, pools *downloadPools, job MediaJob, opts DownloadOptions) (result DownloadResult) {
	result = DownloadResult{ChatTitle: job.ChatTitle, FileName: job.FileName}
	defer func() {
		if opts.OnDone != nil {
			opts.OnDone(result)
		}
	}()

	if job.Media == nil {
		result.Err = errors.New("没有可下载的媒体")
		return result
	}

	size := job.Size
	if size <= 0 {
		size = job.Media.Size
	}
	result.Size = size
	location, err := job.Media.fileLocation()
	if err != nil {
		result.Err = err
		return result
	}

	plan, release, err := downloadsvc.ReservePlan(opts.RootDir, job.ChatTitle, job.FileName, size, opts.Flat, opts.Force || job.Started, opts.Overwrite)
	if err != nil {
		result.Err = err
		return result
	}
	defer release()
	if plan.Skip {
		result.Skipped = true
		result.Path = plan.FinalPath
		return result
	}
	identity := fmt.Sprintf("v1:%s:%d:%s:%d", job.Media.Kind, job.Media.FileID, job.Media.PhotoSizeType, size)
	if job.TaskID != 0 {
		plan.PartPath = downloadsvc.TaskPartPath(plan.FinalPath, job.TaskID)
	} else {
		key := sha256.Sum256([]byte(plan.FinalPath + identity))
		plan.PartPath = filepath.Join(filepath.Dir(plan.FinalPath), ".tg-down", fmt.Sprintf("%x.part", key[:16]))
	}
	if opts.Force {
		if err := os.Remove(plan.PartPath + ".resume"); err != nil && !os.IsNotExist(err) {
			result.Err = err
			return result
		}
	}
	for attempt := 1; attempt <= maxDownloadAttempts; attempt++ {
		if ctx.Err() != nil {
			result.Err = ctx.Err()
			return result
		}
		if !opts.Force || attempt > 1 {
			plan.Offset = resumeOffset(plan.PartPath, identity, size)
		}
		if attempt == 1 {
			result.Resumed = plan.Offset > 0
			if opts.OnStart != nil {
				opts.OnStart(job, plan)
			}
		}
		invoker := retryInvoker{
			pools:    pools,
			dc:       job.Media.DCID,
			attempts: 5,
		}

		builder := downloader.NewDownloader().
			WithPartSize(downloadPartSize).
			Download(tg.NewClient(invoker), location).
			WithSize(size).
			WithThreads(opts.Threads)
		if opts.OnProgress != nil {
			builder = builder.WithProgress(func(done, total int64) {
				opts.OnProgress(job, done, total)
			})
		}

		transferErr := transfer(ctx, builder, plan.PartPath, identity, size, plan.Offset)
		if transferErr == nil {
			if renameErr := os.Rename(plan.PartPath, plan.FinalPath); renameErr != nil {
				transferErr = fmt.Errorf("重命名到最终文件: %w", renameErr)
			} else {
				result.Path = plan.FinalPath
				_ = os.Remove(plan.PartPath + ".resume")
				result.Bytes = size
				return result
			}
		}

		// 并发写入的总字节数可能大于可恢复的连续前缀。
		if opts.OnProgress != nil {
			opts.OnProgress(job, resumeOffset(plan.PartPath, identity, size), size)
		}
		if ctx.Err() != nil {
			result.Err = ctx.Err()
			return result
		}
		if attempt < maxDownloadAttempts && retryable(transferErr) {
			if opts.OnRetry != nil {
				opts.OnRetry(job, attempt, transferErr)
			}
			if waitErr := waitRetry(ctx); waitErr != nil {
				result.Err = waitErr
				return result
			}
			continue
		}

		result.Err = fmt.Errorf("下载 %s（已尝试 %d 次）: %w",
			job.FileName, attempt, friendlyError(transferErr))
		return result
	}
	return result
}

// waitRetry 在重试前短暂等待，给本地代理释放旧连接的时间。
func waitRetry(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(500 * time.Millisecond):
		return nil
	}
}

// normalizeDownloadOptions 收敛并发与线程数，避免非法值。
func normalizeDownloadOptions(opts DownloadOptions) DownloadOptions {
	if opts.Concurrency < 1 {
		opts.Concurrency = 1
	}
	if opts.Concurrency > 8 {
		opts.Concurrency = 8
	}
	if opts.Threads < 1 {
		opts.Threads = 1
	}
	if opts.Threads > 8 {
		opts.Threads = 8
	}
	if opts.PoolSize < 1 {
		opts.PoolSize = 8
	}
	if opts.PoolSize > 8 {
		opts.PoolSize = 8
	}
	if opts.RootDir == "" {
		opts.RootDir = "downloads"
	}
	return opts
}
