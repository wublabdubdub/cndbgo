package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/wublabdubdub/cndbgo/internal/testutil"
	"github.com/wublabdubdub/cndbgo/internal/ui"
)

func testDownloader(options DownloadOptions) *downloader {
	d := newDownloader(options)
	d.delay = func(error, int) time.Duration { return 0 }
	return d
}

func rangedResponse(t *testing.T, r *http.Request, data []byte) (*http.Response, int64) {
	t.Helper()
	value := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
	left, right, ok := strings.Cut(value, "-")
	start, err := strconv.ParseInt(left, 10, 64)
	if !ok || err != nil || start < 0 || start >= int64(len(data)) {
		t.Errorf("bad Range %q", value)
		return response(r, http.StatusBadRequest, nil, strings.NewReader("")), 0
	}
	end := int64(len(data)) - 1
	if right != "" {
		end, err = strconv.ParseInt(right, 10, 64)
		if err != nil || end < start || end >= int64(len(data)) {
			t.Errorf("bad Range %q", value)
			return response(r, http.StatusBadRequest, nil, strings.NewReader("")), 0
		}
	}
	header := make(http.Header)
	header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	header.Set("Accept-Ranges", "bytes")
	return response(r, http.StatusPartialContent, header, bytes.NewReader(data[start:end+1])), start
}

type gatedBody struct {
	io.ReadCloser
	gate <-chan struct{}
	ctx  context.Context
}

func (b gatedBody) Read(p []byte) (int, error) {
	select {
	case <-b.gate:
		return b.ReadCloser.Read(p)
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func mediaBytes(size int) []byte {
	data := make([]byte, size)
	for first, index := 0, 0; first < size; first, index = first+DownloadChunkSize, index+1 {
		segment := data[first:min(first+DownloadChunkSize, size)]
		for i := range segment {
			segment[i] = byte((i*7 + index*17) % 251)
		}
	}
	return data
}

func TestPlanMediaSpaceCountsAllocatedPartialBytes(t *testing.T) {
	root := t.TempDir()
	data := mediaBytes(2 * DownloadChunkSize)
	entry := pkgFromBytes("pkgs/media.bin", data)
	plan, err := PlanMediaSpace(entry, root, "")
	if err != nil || plan.CacheBytes != *entry.Size {
		t.Fatalf("uncached plan %+v: %v", plan, err)
	}
	if err := os.MkdirAll(filepath.Dir(plan.CachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	partial := plan.CachePath + ".part"
	if err := os.WriteFile(partial, data[:DownloadChunkSize], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(partial, *entry.Size); err != nil {
		t.Fatal(err)
	}
	if sparse, err := PlanMediaSpace(entry, root, ""); err != nil || sparse.CacheBytes != DownloadChunkSize {
		t.Fatalf("sparse partial plan %+v: %v", sparse, err)
	}
	if err := os.WriteFile(plan.CachePath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if hit, err := PlanMediaSpace(entry, root, ""); err != nil || hit.CacheBytes != 0 {
		t.Fatalf("cache hit plan %+v: %v", hit, err)
	}
}

func TestDefaultDownloaderTransport(t *testing.T) {
	t.Setenv("CNDBGO_DOWNLOAD_THREADS", "")
	d := newDownloader(DownloadOptions{})
	if DefaultDownloadWorkers != 24 || d.workers != 24 || DownloadChunkSize != 4*MiB ||
		d.rangeTimeout != 15*time.Second || d.minWindowBytes != 64*1024 {
		t.Fatal("unexpected default range settings")
	}
	transport, ok := d.client.Transport.(*http.Transport)
	if !ok || transport != d.ownedTransport || transport == http.DefaultTransport {
		t.Fatalf("expected a dedicated transport, got %T", d.client.Transport)
	}
	if transport.ForceAttemptHTTP2 || transport.TLSNextProto == nil || len(transport.TLSNextProto) != 0 ||
		transport.Protocols == nil || !transport.Protocols.HTTP1() || transport.Protocols.HTTP2() || transport.Protocols.UnencryptedHTTP2() ||
		transport.TLSClientConfig == nil || !slices.Equal(transport.TLSClientConfig.NextProtos, []string{"http/1.1"}) {
		t.Fatal("default download must negotiate HTTP/1.1 only")
	}
	if transport.MaxIdleConns != 64 || transport.MaxIdleConnsPerHost != 32 || transport.MaxConnsPerHost != 0 ||
		transport.ReadBufferSize != 64*1024 || !transport.DisableCompression || transport.Proxy == nil || transport.DialContext == nil {
		t.Fatalf("unexpected default download transport settings: %#v", transport)
	}
	larger := newDownloadTransport(40)
	if larger.MaxIdleConns != 80 || larger.MaxIdleConnsPerHost != 40 {
		t.Fatal("transport idle pool must scale with its worker count")
	}
}

func TestParallelTLSDownloadUsesIndependentHTTP1Connections(t *testing.T) {
	const workers = 24
	data := mediaBytes(workers*DownloadChunkSize + 17)
	entry := pkgFromBytes("pkgs/media.bin", data)
	var requests, dials, reused, closed atomic.Int32
	ready, allClosed := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" || r.TLS == nil || r.TLS.NegotiatedProtocol != "http/1.1" {
			t.Errorf("unexpected HTTP and TLS protocol: HTTP %q, TLS %#v", r.Proto, r.TLS)
		}
		part, start := rangedResponse(t, r, data)
		defer part.Body.Close()
		if part.StatusCode != http.StatusPartialContent {
			w.WriteHeader(part.StatusCode)
			return
		}
		_, end := chunkBounds(start/DownloadChunkSize, int64(len(data)))
		w.Header().Set("Content-Range", part.Header.Get("Content-Range"))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		// The first range must return its headers before the other workers start.
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush range headers: %v", err)
			return
		}
		if requests.Add(1) == workers {
			close(ready)
		}
		select {
		case <-ready:
			if _, err := io.Copy(w, part.Body); err != nil {
				t.Errorf("send range: %v", err)
			}
		case <-r.Context().Done():
		}
	})
	listener := testutil.NewPipeListener()
	server := &httptest.Server{
		Listener: listener, EnableHTTP2: true, TLS: &tls.Config{NextProtos: []string{"h2", "http/1.1"}},
		Config: &http.Server{Handler: handler, ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed && closed.Add(1) == workers {
				close(allClosed)
			}
		}},
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	d := testDownloader(DownloadOptions{Workers: workers})
	transport := d.ownedTransport
	transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := listener.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		dials.Add(1)
		return conn, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if info.Reused {
			reused.Add(1)
		}
	}})
	pending := filepath.Join(t.TempDir(), "media.part")
	if err := d.download(ctx, server.URL+"/media.bin", pending, entry); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != workers+1 || dials.Load() != workers || reused.Load() != 1 {
		t.Fatalf("requests=%d, connections=%d, reused=%d", requests.Load(), dials.Load(), reused.Load())
	}
	select {
	case <-allClosed:
	case <-ctx.Done():
		t.Fatalf("download released %d of %d connections", closed.Load(), workers)
	}
	assertDownloaded(t, pending, entry)
}

type externalDownloadTransport struct {
	roundTripFunc
	closed bool
}

func (t *externalDownloadTransport) CloseIdleConnections() { t.closed = true }

func TestDownloaderLeavesCallerTransportOpen(t *testing.T) {
	data := []byte("external transport fixture")
	entry := pkgFromBytes("pkgs/media.bin", data)
	transport := &externalDownloadTransport{roundTripFunc: func(r *http.Request) (*http.Response, error) {
		return response(r, http.StatusOK, nil, bytes.NewReader(data)), nil
	}}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	d := testDownloader(DownloadOptions{Client: client, Workers: 24})
	if d.client.Transport != transport || d.ownedTransport != nil || d.client.Timeout != client.Timeout {
		t.Fatal("caller-supplied client settings changed")
	}
	pending := filepath.Join(t.TempDir(), "media.part")
	if err := d.download(context.Background(), "https://example.com/media.bin", pending, entry); err != nil {
		t.Fatal(err)
	}
	if transport.closed {
		t.Fatal("download closed the caller's pool")
	}
	assertDownloaded(t, pending, entry)
}

func TestDefault24RangesUseRedirectTarget(t *testing.T) {
	t.Setenv("CNDBGO_DOWNLOAD_THREADS", "")
	const requests = 26
	data := mediaBytes((requests-1)*DownloadChunkSize + 123)
	entry := pkgFromBytes("pkgs/media.bin", data)
	var mirror, concurrent atomic.Int32
	var mu sync.Mutex
	indices := make(map[int64]int)
	gate := make(chan struct{})
	var open sync.Once
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.UserAgent() != UserAgent || r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("bad headers %v", r.Header)
		}
		if r.URL.Host == "mirror.example" {
			mirror.Add(1)
			return response(r, http.StatusTemporaryRedirect, http.Header{"Location": []string{"https://dl.example/media.bin"}}, strings.NewReader("")), nil
		}
		if r.URL.Host != "dl.example" {
			t.Errorf("bad redirected URL %s", r.URL)
		}
		part, start := rangedResponse(t, r, data)
		mu.Lock()
		indices[start/DownloadChunkSize]++
		mu.Unlock()
		if concurrent.Add(1) >= DefaultDownloadWorkers {
			open.Do(func() { close(gate) })
		}
		part.Body = gatedBody{part.Body, gate, r.Context()}
		return part, nil
	})}
	dir := t.TempDir()
	pending := filepath.Join(dir, "media.part")
	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := DownloadFile(ctx, "https://mirror.example/media.bin", pending, entry, DownloadOptions{Client: client, Terminal: ui.NewTerminal(&output)})
	if err != nil {
		t.Fatal(err)
	}
	if mirror.Load() != 1 || concurrent.Load() != requests || len(indices) != requests {
		t.Fatalf("requests mirror %d, ranges %d, indices %v", mirror.Load(), concurrent.Load(), indices)
	}
	if !strings.Contains(output.String(), "24 路并发") {
		t.Fatal(output.String())
	}
	assertDownloaded(t, pending, entry)
}

func TestParallelSecondChanceCacheBypassRecovers206(t *testing.T) {
	t.Setenv("CNDBGO_DOWNLOAD_THREADS", "")
	data := mediaBytes(24 * DownloadChunkSize)
	entry := pkgFromBytes("pkgs/media.bin", data)
	var output bytes.Buffer
	var origin, ignored, bypassed, interruptions atomic.Int32
	gate := make(chan struct{})
	var first context.Context
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/origin" {
			origin.Add(1)
			return response(r, http.StatusFound, http.Header{"Location": {"/cdn"}}, strings.NewReader("")), nil
		}
		if r.Header.Get("Cache-Control") == "" && ignored.Add(1) == 1 {
			first = r.Context()
			return response(r, http.StatusOK, http.Header{"Content-Encoding": {"gzip"}}, strings.NewReader("cached")), nil
		}
		if r.Header.Get("Cache-Control") != "no-cache, no-store" || r.Header.Get("Pragma") != "no-cache" {
			t.Errorf("missing bypass headers: %v", r.Header)
			return response(r, http.StatusOK, nil, bytes.NewReader(data)), nil
		}
		if first.Err() == nil {
			t.Error("initial 200 was still open when re-probing")
		}
		if interruptions.CompareAndSwap(0, 1) {
			return nil, io.ErrUnexpectedEOF
		}
		part, _ := rangedResponse(t, r, data)
		if bypassed.Add(1) == 24 {
			close(gate)
		}
		part.Body = gatedBody{part.Body, gate, r.Context()}
		return part, nil
	})}
	d := testDownloader(DownloadOptions{Client: client, Terminal: ui.NewTerminal(&output)})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pending := filepath.Join(t.TempDir(), "media.part")
	if err := d.download(ctx, "http://127.0.0.1/origin", pending, entry); err != nil {
		t.Fatal(err)
	}
	if origin.Load() != 1 || ignored.Load() != 1 || bypassed.Load() != 24 ||
		!strings.Contains(output.String(), "24 路并发") || strings.Contains(output.String(), "已降级") {
		t.Fatalf("origin=%d, ignored=%d, bypassed=%d\n%s", origin.Load(), ignored.Load(), bypassed.Load(), output.String())
	}
	assertDownloaded(t, pending, entry)
}

func TestParallelRecoversTrickleStalledChunk(t *testing.T) {
	data := mediaBytes(2 * DownloadChunkSize)
	entry := pkgFromBytes("pkgs/media.bin", data)
	var attempts, sent atomic.Int32
	closed := make(chan struct{})
	d := testDownloader(DownloadOptions{Workers: 2})
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Logf("loopback listen unavailable, using in-process pipes: %v", err)
		pipe := testutil.NewPipeListener()
		listener = pipe
		d.ownedTransport.DialContext = pipe.DialContext
	} else if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		part, start := rangedResponse(t, r, data)
		defer part.Body.Close()
		_, end := chunkBounds(start/DownloadChunkSize, *entry.Size)
		w.Header().Set("Content-Range", part.Header.Get("Content-Range"))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(part.StatusCode)
		if start == DownloadChunkSize {
			if attempts.Add(1) == 1 {
				defer close(closed)
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				flusher := http.NewResponseController(w)
				for offset := start; offset <= end; offset += 256 {
					if _, err := w.Write(data[offset : offset+256]); err != nil || flusher.Flush() != nil {
						return
					}
					sent.Add(256)
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
					}
				}
				return
			}
			if r.Header.Get("Cache-Control") != "no-cache, no-store" || r.Header.Get("Pragma") != "no-cache" {
				t.Errorf("missing bypass headers on retry: %v", r.Header)
			}
		}
		_, _ = io.Copy(w, part.Body)
	})
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	defer server.Close()
	d.rangeTimeout = 40 * time.Millisecond
	d.minWindowBytes = 64 * 1024
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pending := filepath.Join(t.TempDir(), "media.part")
	if err := d.download(ctx, server.URL+"/media.bin", pending, entry); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("slow connection was not closed")
	}
	if attempts.Load() != 2 || sent.Load() <= 256 || int64(sent.Load()) >= d.minWindowBytes {
		t.Fatalf("slow chunk attempts=%d, drip bytes=%d", attempts.Load(), sent.Load())
	}
	assertDownloaded(t, pending, entry)
}

func TestParallelDownloadFinishesProgressBeforeMediaSuccess(t *testing.T) {
	data := mediaBytes(2*DownloadChunkSize + 17)
	entry := pkgFromBytes("pkgs/vastbase-linux-arm64.tar.gz", data)
	entry.Engine = "vastbase"
	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("tty=%t", tty), func(t *testing.T) {
			var output bytes.Buffer
			var ranges atomic.Int32
			terminal := ui.NewTerminal(&output)
			terminal.TTY = tty
			options := AcquireOptions{CacheDir: t.TempDir(), Mirror: "https://mirror.example", Download: DownloadOptions{
				Workers:  3,
				Terminal: terminal,
				Progress: ui.NewDownloadProgress(terminal, filepath.Base(entry.Path)),
				Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					ranges.Add(1)
					part, _ := rangedResponse(t, r, data)
					return part, nil
				})},
			}}
			filename, err := Acquire(context.Background(), entry, options)
			if err != nil || ranges.Load() != 3 {
				t.Fatalf("acquire: %v, ranges: %d", err, ranges.Load())
			}
			assertDownloaded(t, filename, entry)
			terminal.Write("初始化与启动")
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			if len(lines) < 4 || strings.Count(output.String(), "100.0%") != 1 ||
				!strings.Contains(lines[len(lines)-3], "100.0%") ||
				!strings.Contains(lines[len(lines)-2], "拉取并校验完成") || lines[len(lines)-1] != "初始化与启动" {
				t.Fatalf("progress output order:\n%s", output.String())
			}
		})
	}
}

func assertDownloaded(t *testing.T, filename string, entry Package) {
	t.Helper()
	if err := Verify(filename, entry); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode() != 0o644 {
		t.Fatalf("permissions %v %v", info, err)
	}
	if _, err := os.Lstat(filename + DownloadStateSuffix); !os.IsNotExist(err) {
		t.Fatalf("completed checkpoint %v", err)
	}
}

func TestRangeRetryAndResumeCommittedChunks(t *testing.T) {
	data := mediaBytes(4*DownloadChunkSize + 17)
	entry := pkgFromBytes("pkgs/media.bin", data)
	pending := filepath.Join(t.TempDir(), "media.part")
	var requested []int64
	failure := true
	retries := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		part, start := rangedResponse(t, r, data)
		requested = append(requested, start)
		if start == 2*DownloadChunkSize && failure {
			return response(r, http.StatusForbidden, nil, strings.NewReader("")), nil
		}
		if start == 2*DownloadChunkSize && retries == 0 {
			retries++
			return response(r, http.StatusServiceUnavailable, nil, strings.NewReader("")), nil
		}
		if start == 2*DownloadChunkSize && retries == 1 {
			retries++
			part.Body = io.NopCloser(bytes.NewReader(data[start : start+512]))
		}
		return part, nil
	})}
	d := testDownloader(DownloadOptions{Client: client, Workers: 2})
	// Checkpoint two previously synced chunks, including a discontinuous one.
	if err := os.WriteFile(pending, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveChunks(pending, entry, map[int64]bool{0: true, 1: true, 3: true}); err != nil {
		t.Fatal(err)
	}
	// The first missing chunk is probed before any workers start.
	if err := d.download(context.Background(), "https://mirror.example/media.bin", pending, entry); err == nil {
		t.Fatal("download should stop after 403")
	}
	if len(requested) != 1 || requested[0] != 2*DownloadChunkSize {
		t.Fatalf("failed request sequence %v", requested)
	}
	completed, sparse, err := loadChunks(pending, entry)
	if err != nil || !sparse || len(completed) != 3 {
		t.Fatalf("checkpoint %v %v %v", completed, sparse, err)
	}
	requested = nil
	failure = false
	// Keep this part of the fixture synchronized while two workers retry.
	var mu sync.Mutex
	underlying := client.Transport
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		return underlying.RoundTrip(r)
	})
	if err := d.download(context.Background(), "https://mirror.example/media.bin", pending, entry); err != nil {
		t.Fatal(err)
	}
	if retries != 2 || len(requested) != 4 || requested[0] != 2*DownloadChunkSize {
		t.Fatalf("resume/retry sequence %v retries %d", requested, retries)
	}
	for _, start := range requested {
		if start != 2*DownloadChunkSize && start != 4*DownloadChunkSize {
			t.Fatalf("re-downloaded %d", start)
		}
	}
	assertDownloaded(t, pending, entry)
}

func TestParallelResumeFromUncheckpointedPartial(t *testing.T) {
	const workers = 8
	data := mediaBytes((workers+1)*DownloadChunkSize + 17)
	entry := pkgFromBytes("pkgs/media.bin", data)
	for _, tc := range []struct {
		name       string
		prefix     int
		firstChunk int64
	}{
		{"sequential-prefix", 51 * MiB / 10, 1},
		{"oversized", len(data) + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := filepath.Join(t.TempDir(), "media.part")
			if err := os.WriteFile(pending, data[:min(tc.prefix, len(data))], 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.prefix > len(data) {
				if err := os.Truncate(pending, int64(tc.prefix)); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			var mu sync.Mutex
			var requested []int64
			ready := make(chan struct{})
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				part, start := rangedResponse(t, r, data)
				index := start / DownloadChunkSize
				_, end := chunkBounds(index, *entry.Size)
				wantRange := fmt.Sprintf("bytes=%d-%d", index*DownloadChunkSize, end)
				if part.StatusCode != http.StatusPartialContent || index < tc.firstChunk || r.Header.Get("Range") != wantRange {
					part.Body.Close()
					t.Errorf("unexpected range %q", r.Header.Get("Range"))
					return response(r, http.StatusBadRequest, nil, strings.NewReader("")), nil
				}
				mu.Lock()
				if len(requested) == 0 && tc.prefix > len(data) {
					if _, err := os.Lstat(pending); !os.IsNotExist(err) {
						t.Errorf("oversized partial still present at the probe: %v", err)
					}
				}
				requested = append(requested, index)
				if len(requested) == workers {
					close(ready)
				}
				mu.Unlock()
				part.Body = gatedBody{part.Body, ready, r.Context()}
				return part, nil
			})}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := DownloadFile(ctx, "https://mirror.example/media.bin", pending, entry,
				DownloadOptions{Client: client, Workers: workers, Terminal: ui.NewTerminal(&output)}); err != nil {
				t.Fatal(err)
			}
			if len(requested) != int(chunkCount(*entry.Size)-tc.firstChunk) || requested[0] != tc.firstChunk ||
				!strings.Contains(output.String(), "8 路并发") {
				t.Fatalf("unexpected requests %v or progress:\n%s", requested, output.String())
			}
			slices.Sort(requested)
			for i, index := range requested {
				if want := tc.firstChunk + int64(i); index != want {
					t.Fatalf("requested chunks %v, want chunk %d at position %d", requested, want, i)
				}
			}
			assertDownloaded(t, pending, entry)
		})
	}
}

func TestSequentialFallbackAndResume(t *testing.T) {
	for _, mode := range []string{"small", "range-ignored", "sequential-no-range", "sparse-no-range", "sparse-single-worker"} {
		t.Run(mode, func(t *testing.T) {
			size := 2 * MiB
			if mode != "small" {
				size = 2*DownloadChunkSize + 44
			}
			data := mediaBytes(size)
			entry := pkgFromBytes("pkgs/blob.bin", data)
			pending := filepath.Join(t.TempDir(), "blob.part")
			var requests []string
			var output bytes.Buffer
			workers := 24
			if strings.HasPrefix(mode, "sparse") {
				if err := os.WriteFile(pending, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := saveChunks(pending, entry, map[int64]bool{0: true, 2: true}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "sequential-no-range" {
				if err := os.WriteFile(pending, data[:51*MiB/10], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "sparse-single-worker" {
				workers = 1
			}
			d := testDownloader(DownloadOptions{Workers: workers, Terminal: ui.NewTerminal(&output), Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				reqRange := r.Header.Get("Range")
				requests = append(requests, reqRange)
				if workers > 1 && mode != "small" && len(requests) == 2 &&
					(r.Header.Get("Cache-Control") != "no-cache, no-store" || r.Header.Get("Pragma") != "no-cache") {
					t.Errorf("second probe headers: %v", r.Header)
				}
				if mode == "small" && len(requests) == 1 {
					return response(r, http.StatusOK, nil, bytes.NewReader(data[:12345])), nil
				}
				if mode == "small" || mode == "sparse-single-worker" {
					part, _ := rangedResponse(t, r, data)
					return part, nil
				}
				return response(r, http.StatusOK, nil, bytes.NewReader(data)), nil
			})}})
			if err := d.download(context.Background(), "https://mirror.example/blob", pending, entry); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "small":
				if len(requests) != 2 || requests[0] != "" || requests[1] != "bytes=12345-" {
					t.Fatalf("sequential ranges %v", requests)
				}
			case "sparse-single-worker":
				if len(requests) != 1 || requests[0] != fmt.Sprintf("bytes=%d-", DownloadChunkSize) {
					t.Fatalf("sparse single range %v", requests)
				}
			case "sequential-no-range":
				want := fmt.Sprintf("bytes=%d-%d", DownloadChunkSize, 2*DownloadChunkSize-1)
				if len(requests) != 2 || requests[0] != want || requests[1] != want {
					t.Fatalf("did not reuse the probe response: %v", requests)
				}
			default:
				if len(requests) != 2 || !strings.HasPrefix(requests[0], "bytes=") || requests[0] != requests[1] {
					t.Fatalf("did not reuse probe: %v", requests)
				}
			}
			warned := strings.Contains(output.String(), "▲") && strings.Contains(output.String(), "已降级为单连接下载")
			if warned != (workers > 1 && mode != "small") {
				t.Fatalf("unexpected fallback warning state: %s", output.String())
			}
			assertDownloaded(t, pending, entry)
		})
	}
}

func TestDownloadRejectsCorruptionAndDowngrade(t *testing.T) {
	data := mediaBytes(2 * DownloadChunkSize)
	entry := pkgFromBytes("pkgs/media", data)
	pending := filepath.Join(t.TempDir(), "media.part")
	var requests atomic.Int32
	d := testDownloader(DownloadOptions{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		return response(r, http.StatusFound, http.Header{"Location": []string{"http://insecure.example/blob"}}, strings.NewReader("")), nil
	})}})
	if err := d.download(context.Background(), "https://fixture.example/media", pending, entry); err == nil || requests.Load() != 1 {
		t.Fatalf("allowed downgrade %v requests %d", err, requests.Load())
	}
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		part, _ := rangedResponse(t, r, data)
		part.Header.Set("Content-Range", fmt.Sprintf("bytes 1-%d/%d", DownloadChunkSize-1, len(data)))
		return part, nil
	})
	if err := d.download(context.Background(), "https://fixture.example/media", pending, entry); err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatalf("bad content range %v", err)
	}
	if err := os.WriteFile(pending, make([]byte, len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pending+DownloadStateSuffix, []byte(`{"size":8388608,"chunk_size":4194304,"completed":[3]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(r, http.StatusOK, nil, bytes.NewReader(data)), nil
	})
	if err := d.download(context.Background(), "https://fixture.example/media", pending, entry); err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, pending, entry)
	if err := os.WriteFile(pending, make([]byte, len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	var invalid *integrityError
	if err := d.download(context.Background(), "https://fixture.example/media", pending, entry); !errors.As(err, &invalid) {
		t.Fatalf("checksum error %v", err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("corrupt partial kept %v", err)
	}
}

func TestAcquireRepairsExistingMediaAndUsesLocal(t *testing.T) {
	data := []byte("offline media")
	dir, cache := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pkgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	locator := "pkgs/media.bin"
	if err := os.WriteFile(filepath.Join(dir, locator), data, 0o600); err != nil {
		t.Fatal(err)
	}
	options := AcquireOptions{CacheDir: cache, LocalDir: dir}
	entry := Package{Engine: "highgo", Path: locator}
	path, err := Acquire(context.Background(), entry, options)
	if err != nil {
		t.Fatal(err)
	}
	published := pkgFromBytes(locator, data)
	assertDownloaded(t, path, published)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, locator)); err != nil {
		t.Fatal(err)
	}
	path, err = Acquire(context.Background(), published, options)
	if err != nil {
		t.Fatal(err)
	}
	assertDownloaded(t, path, published)
}

func TestDownloadWorkerBounds(t *testing.T) {
	for value, want := range map[string]int{"1": 1, "32": 32, "003": 3, "0": 24, "33": 24, "+8": 24, " 5 ": 5, "": 24} {
		t.Setenv("CNDBGO_DOWNLOAD_THREADS", value)
		if n := DownloadWorkers(); n != want {
			t.Errorf("%q -> %d, want %d", value, n, want)
		}
	}
}
