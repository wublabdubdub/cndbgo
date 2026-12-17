package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/ui"
)

const (
	DefaultDownloadWorkers = 24
	DownloadChunkSize      = 4 * MiB
	DownloadStateSuffix    = ".chunks"
	DownloadRangeTimeout   = 15 * time.Second
)

var (
	workersPattern = regexp.MustCompile(`^[0-9]+$`)
	contentRange   = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)
)

func DownloadWorkers() int {
	value := strings.TrimSpace(os.Getenv("CNDBGO_DOWNLOAD_THREADS"))
	if workersPattern.MatchString(value) {
		if workers, err := strconv.Atoi(strings.TrimLeft(value, "0")); err == nil && workers >= 1 && workers <= 32 {
			return workers
		}
	}
	return DefaultDownloadWorkers
}

type DownloadOptions struct {
	Client   *http.Client
	Terminal *ui.Terminal
	Progress *ui.DownloadProgress
	// Workers overrides CNDBGO_DOWNLOAD_THREADS when between 1 and 32.
	Workers int
}

type downloader struct {
	client         *http.Client
	ownedTransport *http.Transport
	terminal       *ui.Terminal
	progress       *ui.DownloadProgress
	workers        int
	delay          func(error, int) time.Duration
	rangeTimeout   time.Duration
	minWindowBytes int64
}

func newDownloader(options DownloadOptions) *downloader {
	workers := options.Workers
	if workers < 1 || workers > 32 {
		workers = DownloadWorkers()
	}
	d := &downloader{client: newHTTPClient(options.Client), terminal: options.Terminal,
		progress: options.Progress, workers: workers, delay: retryDelay,
		rangeTimeout: DownloadRangeTimeout, minWindowBytes: 64 * 1024}
	if options.Client == nil {
		d.ownedTransport = newDownloadTransport(workers)
		d.client.Transport = d.ownedTransport
	}
	return d
}

// DownloadFile resumes into pending and returns after size and SHA256 verification.
func DownloadFile(ctx context.Context, locator, pending string, p Package, options DownloadOptions) error {
	dir := filepath.Dir(pending)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := lockDirectory(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	return newDownloader(options).download(ctx, locator, pending, p)
}

type chunkState struct {
	Size      int64   `json:"size"`
	ChunkSize int64   `json:"chunk_size"`
	SHA256    string  `json:"sha256,omitempty"`
	Completed []int64 `json:"completed"`
}

func (s *chunkState) UnmarshalJSON(data []byte) error {
	type plainState chunkState
	decoded := struct {
		*plainState
		Completed []*int64 `json:"completed"`
	}{plainState: (*plainState)(s)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Completed == nil {
		return Error("分片缓存缺少已完成分片")
	}
	s.Completed = make([]int64, 0, len(decoded.Completed))
	for _, index := range decoded.Completed {
		if index == nil {
			return Error("分片缓存索引无效")
		}
		s.Completed = append(s.Completed, *index)
	}
	return nil
}

func loadChunks(pending string, p Package) (map[int64]bool, bool, error) {
	filename := pending + DownloadStateSuffix
	data, err := readLimited(filename, ManifestCacheLimit)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[int64]bool), false, nil
	}
	var state chunkState
	onDisk, statErr := regularSize(pending)
	if err == nil && statErr == nil && json.Unmarshal(data, &state) == nil &&
		state.Size == *p.Size && onDisk == *p.Size && state.ChunkSize == DownloadChunkSize &&
		(state.SHA256 == "" || state.SHA256 == *p.SHA256) && state.Completed != nil {
		completed := make(map[int64]bool, len(state.Completed))
		count := chunkCount(*p.Size)
		valid := true
		for _, index := range state.Completed {
			if index < 0 || index >= count {
				valid = false
				break
			}
			completed[index] = true
		}
		if valid {
			return completed, true, nil
		}
	}
	// Reject invalid sparse state before sequential download can treat it as complete.
	return make(map[int64]bool), false, errors.Join(removeIfPresent(pending), removeIfPresent(filename))
}

func saveChunks(pending string, p Package, completed map[int64]bool) error {
	indices := slices.Sorted(maps.Keys(completed))
	if indices == nil {
		indices = []int64{}
	}
	data, err := json.Marshal(chunkState{*p.Size, DownloadChunkSize, *p.SHA256, indices})
	if err != nil {
		return err
	}
	return AtomicWrite(pending+DownloadStateSuffix, append(data, '\n'), 0o600)
}

func chunkCount(size int64) int64 { return (size-1)/DownloadChunkSize + 1 }
func chunkBounds(index, size int64) (int64, int64) {
	start := index * DownloadChunkSize
	return start, start + min(size-start, DownloadChunkSize) - 1
}

func discardChunks(pending string, prefix int64) error {
	f, err := openRegular(pending, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(prefix), f.Sync(), f.Close()); err != nil {
		return err
	}
	return removeIfPresent(pending + DownloadStateSuffix)
}

func checkContentRange(response *http.Response, start, end, size int64) error {
	match := contentRange.FindStringSubmatch(response.Header.Get("Content-Range"))
	if len(match) == 4 {
		valid := true
		for i, expected := range []int64{start, end, size} {
			n, err := strconv.ParseInt(match[i+1], 10, 64)
			valid = valid && err == nil && n == expected
		}
		if valid {
			return nil
		}
	}
	return Error("分发站返回了不匹配的 Content-Range")
}

func (d *downloader) download(ctx context.Context, locator, pending string, p Package) error {
	if d.ownedTransport != nil {
		defer d.ownedTransport.CloseIdleConnections()
	}
	if !p.Published() || *p.Size < 1 || !digestPattern.MatchString(*p.SHA256) {
		return Error("介质缺少有效的大小或 SHA256")
	}
	parsed, err := url.Parse(locator)
	if err != nil || !httpScheme(parsed.Scheme) || parsed.Hostname() == "" {
		return Error("介质地址必须使用 HTTP 或 HTTPS")
	}
	filename := path.Base(p.Path)
	if p.Path == "" {
		filename = path.Base(parsed.Path)
	}
	completed, sparse, err := loadChunks(pending, p)
	if err != nil {
		return err
	}
	offset, err := regularSize(pending)
	exists := err == nil
	if !exists && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	size := *p.Size
	progress := &transferProgress{progress: d.progress, size: size}
	progress.reset(0)
	verified := false
	defer func() { progress.finish(verified) }()
	switch {
	case sparse && int64(len(completed)) == chunkCount(size):
		// The last process completed all writes before verification.
	case size >= 8*MiB && d.workers > 1 && (sparse || offset != size):
		if offset > size {
			if err := removeIfPresent(pending); err != nil {
				return err
			}
		} else if !sparse {
			// A sequential partial contains a contiguous prefix. Only reuse whole chunks.
			for index := range offset / DownloadChunkSize {
				completed[index] = true
			}
		}
		err = d.parallel(ctx, locator, pending, filename, p, completed, sparse, progress)
	case sparse:
		var first int64
		for completed[first] {
			first++
		}
		offset, _ = chunkBounds(first, size)
		if err := discardChunks(pending, offset); err != nil {
			return err
		}
		err = d.sequential(ctx, locator, pending, filename, p, progress, nil)
	case !exists || offset != size:
		err = d.sequential(ctx, locator, pending, filename, p, progress, nil)
	}
	if err != nil {
		return err
	}
	if err := Verify(pending, p); err != nil {
		var invalid *integrityError
		if errors.As(err, &invalid) {
			return errors.Join(err, removeIfPresent(pending), removeIfPresent(pending+DownloadStateSuffix))
		}
		return err
	}
	if err := ensureMediaReadable(pending); err != nil {
		return err
	}
	if err := removeIfPresent(pending + DownloadStateSuffix); err != nil {
		return err
	}
	verified = true
	return nil
}

type transferProgress struct {
	mu                               sync.Mutex
	progress                         *ui.DownloadProgress
	size, received, total, lastBytes int64
	started, last                    time.Time
	reported                         bool
}

func (p *transferProgress) reset(offset int64) {
	p.received, p.lastBytes, p.total = offset, offset, 0
	p.started = time.Now()
	p.last, p.reported = p.started, false
}

func (p *transferProgress) report(n int64, done bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.received += n
	p.total += max(n, 0)
	if p.progress == nil {
		return
	}
	now := time.Now()
	elapsed := now.Sub(p.last)
	show := !p.reported || elapsed >= time.Second ||
		5*float64(p.received)/float64(p.size) >= float64(int(5*float64(p.lastBytes)/float64(p.size))+1)
	if p.progress.Terminal != nil && p.progress.Terminal.TTY {
		show = elapsed >= 200*time.Millisecond
	}
	if done || (show && n >= 0 && p.received < p.size) {
		percent := min(99.9, 100*float64(p.received)/float64(p.size))
		offset := p.received
		if done {
			percent, offset = 100, p.size
		}
		p.progress.Update(percent, float64(offset)/MiB, float64(p.size)/MiB,
			float64(p.total)/MiB/max(now.Sub(p.started).Seconds(), .001))
		p.reported, p.last, p.lastBytes = true, now, offset
	}
}

func (p *transferProgress) finish(verified bool) {
	if p.progress == nil {
		return
	}
	if verified {
		p.report(0, true)
	}
	p.progress.Finish()
}

type downloadResponse struct {
	*http.Response
	cancel    context.CancelCauseFunc
	closeOnce sync.Once
}

func (r *downloadResponse) close() {
	r.closeOnce.Do(func() {
		r.cancel(nil)
		_ = r.Body.Close()
	})
}

func checkDownloadEncoding(response *http.Response) error {
	if encoding := response.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return Error("分发站返回了非 identity 的介质编码")
	}
	return nil
}

func checkPartialResponse(response *http.Response, start, end, size int64) error {
	if err := checkContentRange(response, start, end, size); err != nil {
		return err
	}
	return checkDownloadEncoding(response)
}

type idleBody struct {
	io.ReadCloser
	ctx            context.Context
	cancel         context.CancelCauseFunc
	timeout        time.Duration
	minWindowBytes int64
	windowStart    time.Time
	windowBytes    int64
}

func (b *idleBody) Read(p []byte) (int, error) {
	if b.minWindowBytes > 0 && b.windowStart.IsZero() {
		b.windowStart = time.Now()
	}
	timer := time.AfterFunc(b.timeout, func() { b.cancel(context.DeadlineExceeded) })
	n, err := b.ReadCloser.Read(p)
	timer.Stop()
	if b.ctx.Err() != nil {
		return n, context.Cause(b.ctx)
	}
	if b.minWindowBytes > 0 {
		b.windowBytes += int64(n)
		now := time.Now()
		if err == nil && now.Sub(b.windowStart) >= b.timeout {
			if b.windowBytes < b.minWindowBytes {
				b.cancel(context.DeadlineExceeded)
				return n, context.DeadlineExceeded
			}
			b.windowStart, b.windowBytes = now, 0
		}
	}
	return n, err
}

func (d *downloader) open(ctx context.Context, locator, byteRange string, timeout time.Duration, noCache bool) (*downloadResponse, error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	// Bound waiting for the response headers, then bound each body read.
	// Large media can take much longer than a single socket read.
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	response, err := request(reqCtx, d.client, http.MethodGet, locator, byteRange, noCache)
	timer.Stop()
	if err != nil {
		if reqCtx.Err() != nil {
			err = context.Cause(reqCtx)
		}
		cancel(nil)
		return nil, err
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		err := responseError(response)
		cancel(nil)
		return nil, err
	}
	response.Body = &idleBody{ReadCloser: response.Body, ctx: reqCtx, cancel: cancel, timeout: timeout}
	return &downloadResponse{Response: response, cancel: cancel}, nil
}

func writeResponse(body io.Reader, limit int64, write func([]byte) (int, error), progress *transferProgress) (int64, error) {
	buffer := make([]byte, MiB)
	var received int64
	for {
		n, err := body.Read(buffer)
		if int64(n) > limit-received {
			return received, Error("分发站返回的数据超过预期大小")
		}
		if n > 0 {
			written, err := write(buffer[:n])
			received += int64(written)
			progress.report(int64(written), false)
			if err != nil {
				return received, Error("写入介质失败：" + err.Error())
			}
			if written != n {
				return received, Error("写入介质不完整")
			}
		}
		if err == io.EOF {
			if received != limit {
				err = io.ErrUnexpectedEOF
			} else {
				err = nil
			}
			return received, err
		}
		if err != nil {
			return received, err
		}
	}
}

func (d *downloader) sequential(ctx context.Context, locator, pending, filename string, p Package, progress *transferProgress, first *downloadResponse) error {
	size := *p.Size
	noCache := first != nil
	for attempt := 0; ; attempt++ {
		offset, err := regularSize(pending)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if offset == size {
			return nil
		}
		if offset > size {
			if err := os.Remove(pending); err != nil {
				return err
			}
			offset = 0
		}
		byteRange := ""
		title := fmt.Sprintf("拉取 %s（%s）", filename, ui.FormatSize(p.Size))
		if offset > 0 {
			byteRange = fmt.Sprintf("bytes=%d-", offset)
			title = fmt.Sprintf("继续拉取 %s（已有 %.1f / %.1f MiB）", filename, float64(offset)/MiB, float64(size)/MiB)
		}
		mediaEvent(d.terminal, "progress", title, p.Engine)
		response := first
		first = nil
		err = nil
		if response == nil {
			response, err = d.open(ctx, locator, byteRange, 60*time.Second, noCache)
		}
		if err == nil {
			locator = response.Request.URL.String()
			if response.StatusCode == http.StatusOK {
				offset = 0
				err = checkDownloadEncoding(response.Response)
			} else {
				err = checkPartialResponse(response.Response, offset, size-1, size)
			}
			if err == nil {
				progress.reset(offset)
				err = writeSequential(response.Body, pending, offset, size, progress)
			}
			response.close()
		}
		if err == nil {
			return nil
		}
		if d.progress != nil {
			d.progress.Finish()
		}
		if attempt >= HTTPRetries || !retryable(err) || ctx.Err() != nil {
			return err
		}
		if err := waitRetry(ctx, d.delay(err, attempt)); err != nil {
			return err
		}
	}
}

func writeSequential(body io.Reader, pending string, offset, size int64, progress *transferProgress) error {
	flags := os.O_WRONLY | os.O_CREATE
	if offset == 0 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := openRegular(pending, flags, 0o644)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	_, readErr := writeResponse(body, size-offset, f.Write, progress)
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	var invalid Error
	if errors.As(readErr, &invalid) && invalid == Error("分发站返回的数据超过预期大小") {
		return errors.Join(readErr, removeIfPresent(pending))
	}
	return readErr
}

func (d *downloader) parallel(ctx context.Context, locator, pending, filename string, p Package,
	completed map[int64]bool, sparse bool, progress *transferProgress) error {
	size := *p.Size
	var first int64
	for completed[first] {
		first++
	}
	start, end := chunkBounds(first, size)
	byteRange := fmt.Sprintf("bytes=%d-%d", start, end)
	var response *downloadResponse
	var err error
	probeAttempt := 0
	noCache := false
	for {
		response, err = d.open(ctx, locator, byteRange, d.rangeTimeout, noCache)
		if err == nil {
			locator = response.Request.URL.String()
			if response.StatusCode == http.StatusOK && !noCache {
				response.close()
				noCache, probeAttempt = true, 0
				continue
			}
			break
		}
		if probeAttempt >= HTTPRetries || !retryable(err) || ctx.Err() != nil {
			return chunkError(first, start, end, err)
		}
		if err := waitRetry(ctx, d.delay(err, probeAttempt)); err != nil {
			return err
		}
		probeAttempt++
	}
	defer response.close()
	if response.StatusCode == http.StatusOK {
		response.Body.(*idleBody).timeout = 60 * time.Second
		if sparse {
			if err := discardChunks(pending, 0); err != nil {
				return err
			}
		}
		mediaEvent(d.terminal, "warn", "分发源未返回 HTTP 206 分片响应，已降级为单连接下载", p.Engine)
		return d.sequential(ctx, locator, pending, filename, p, progress, response)
	}
	if err := checkPartialResponse(response.Response, start, end, size); err != nil {
		return chunkError(first, start, end, err)
	}
	var saved int64
	for index := range completed {
		start, end := chunkBounds(index, size)
		saved += end - start + 1
	}
	progress.reset(saved)
	concurrency := min(int64(d.workers), chunkCount(size)-int64(len(completed)))
	title := fmt.Sprintf("分片拉取 %s（%s）", filename, ui.FormatSize(p.Size))
	if saved > 0 {
		title = fmt.Sprintf("继续分片拉取 %s（已保存 %.1f / %.1f MiB）", filename, float64(saved)/MiB, float64(size)/MiB)
	}
	mediaEvent(d.terminal, "progress", fmt.Sprintf("%s · %d 路并发", title, concurrency), p.Engine)
	f, err := openRegular(pending, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o644); err != nil {
		return err
	}
	if !sparse && len(completed) != 0 {
		// Sync the adopted prefix before recording those chunks as complete.
		if err := f.Sync(); err != nil {
			return err
		}
	}
	// A checkpoint must exist before making a file look complete by length.
	if err := saveChunks(pending, p, completed); err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		return err
	}
	workerCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopProbe := context.AfterFunc(workerCtx, func() { response.cancel(context.Cause(workerCtx)) })
	defer stopProbe()
	var workers sync.WaitGroup
	var checkpoint sync.Mutex
	var next atomic.Int64
	next.Store(first + 1)
	savedChunks := maps.Clone(completed)
	for worker := int64(0); worker < concurrency; worker++ {
		workers.Go(func() {
			index := first
			initial, attempt := response, probeAttempt
			if worker != 0 {
				index, initial, attempt = next.Add(1)-1, nil, 0
			}
			for index < chunkCount(size) && workerCtx.Err() == nil {
				if !savedChunks[index] {
					err := d.chunk(workerCtx, locator, f, size, index, initial, attempt, noCache, progress)
					if err != nil {
						cancel(err)
						return
					}
					if err := f.Sync(); err != nil {
						cancel(err)
						return
					}
					checkpoint.Lock()
					completed[index] = true
					err = saveChunks(pending, p, completed)
					checkpoint.Unlock()
					if err != nil {
						cancel(err)
						return
					}
				}
				index, initial, attempt = next.Add(1)-1, nil, 0
			}
		})
	}
	// Workers report progress inline. Join them before download finalizes the display.
	workers.Wait()
	return context.Cause(workerCtx)
}

func chunkError(index, start, end int64, err error) error {
	return fmt.Errorf("分片 %d（字节 %d-%d）下载失败：%w", index+1, start, end, err)
}

func (d *downloader) chunk(ctx context.Context, locator string, f *os.File, size, index int64,
	initial *downloadResponse, attempt int, noCache bool, progress *transferProgress) error {
	start, end := chunkBounds(index, size)
	byteRange := fmt.Sprintf("bytes=%d-%d", start, end)
	for {
		response := initial
		initial = nil
		var err error
		if response == nil {
			response, err = d.open(ctx, locator, byteRange, d.rangeTimeout, noCache || attempt > 0)
		}
		var received int64
		if err == nil {
			if response.StatusCode != http.StatusPartialContent {
				err = Error("分发站未返回预期的 HTTP 206")
			} else {
				err = checkPartialResponse(response.Response, start, end, size)
			}
			if err == nil {
				response.Body.(*idleBody).minWindowBytes = d.minWindowBytes
				offset := start
				received, err = writeResponse(response.Body, end-start+1, func(data []byte) (int, error) {
					n, err := f.WriteAt(data, offset)
					offset += int64(n)
					return n, err
				}, progress)
			}
			response.close()
		}
		if err == nil {
			return nil
		}
		if attempt >= HTTPRetries || !retryable(err) || ctx.Err() != nil {
			return chunkError(index, start, end, err)
		}
		progress.report(-received, false)
		if err := waitRetry(ctx, d.delay(err, attempt)); err != nil {
			return err
		}
		attempt++
	}
}
