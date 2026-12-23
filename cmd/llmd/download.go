package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	chunkSize            = 64 << 20
	connections          = 32
	multiFileConnections = 20
	maxConcurrentFiles   = 3
	chunkTries           = 8
)

type downloadJob struct {
	URL  string
	Path string
	File File
}

// newDownloadClient returns an HTTP/1.1 client tuned for saturating 2-10 Gbps links
// across many parallel Range requests without HTTP/2 single-stream head-of-line blocking
// or DefaultTransport's 2-idle-connections-per-host cap.
func newDownloadClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     false,
			TLSNextProto:          make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
			MaxIdleConns:          96,
			MaxIdleConnsPerHost:   64,
			MaxConnsPerHost:       64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ReadBufferSize:        256 << 10,
			WriteBufferSize:       64 << 10,
		},
	}
}

type urlCache struct {
	orig   string
	client *http.Client
	mu     sync.Mutex
	direct string
}

func newURLCache(client *http.Client, orig string) *urlCache {
	return &urlCache{orig: orig, client: client}
}

func (u *urlCache) get() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.direct != "" {
		return u.direct
	}
	return u.orig
}

// resolve caches the final CDN/Xet URL after following Hugging Face redirects once
// so thousands of 64 MiB Range chunks skip repeating hub redirects.
func (u *urlCache) resolve(ctx context.Context, prev string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.direct != "" && u.direct != prev {
		return u.direct
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u.orig, nil)
	if err != nil {
		return u.orig
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := u.client.Do(req)
	if err != nil {
		u.direct = ""
		return u.orig
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 64)
	resp.Body.Close()
	if resp.Request != nil && resp.Request.URL != nil && (resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK) {
		u.direct = resp.Request.URL.String()
		return u.direct
	}
	u.direct = ""
	return u.orig
}

// downloadAll fetches multiple pinned files concurrently (largest-first, up to maxConcurrentFiles)
// so large multi-shard models saturate high-bandwidth datacenter links without tail stalls.
func downloadAll(ctx context.Context, client *http.Client, jobs []downloadJob, got *atomic.Int64) error {
	if len(jobs) == 0 {
		return nil
	}
	if len(jobs) == 1 {
		j := jobs[0]
		if err := downloadWithConns(ctx, client, j.URL, j.Path, j.File, got, connections); err != nil {
			return fmt.Errorf("скачивание %s: %w", filepath.Base(j.File.Name), err)
		}
		return nil
	}
	ordered := slices.Clone(jobs)
	slices.SortStableFunc(ordered, func(a, b downloadJob) int {
		return cmp.Compare(b.File.Size, a.File.Size)
	})
	workers := min(maxConcurrentFiles, len(ordered))
	perFile := multiFileConnections
	if workers == 1 {
		perFile = connections
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan downloadJob)
	go func() {
		defer close(ch)
		for _, j := range ordered {
			select {
			case ch <- j:
			case <-ctx.Done():
				return
			}
		}
	}()
	var wg sync.WaitGroup
	var once sync.Once
	var failed error
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if err := downloadWithConns(ctx, client, j.URL, j.Path, j.File, got, perFile); err != nil {
					once.Do(func() {
						failed = fmt.Errorf("скачивание %s: %w", filepath.Base(j.File.Name), err)
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return failed
}

// download fetches url into path over parallel ranged requests while streaming SHA256
// over contiguous completed chunks so verification finishes immediately after the last byte lands.
// A file that is already there passed that check before (it is renamed into place only after it) and is kept.
func download(ctx context.Context, client *http.Client, url, path string, f File, got *atomic.Int64) error {
	return downloadWithConns(ctx, client, url, path, f, got, connections)
}

func downloadWithConns(ctx context.Context, client *http.Client, url, path string, f File, got *atomic.Int64, conns int) error {
	if info, err := os.Stat(path); err == nil && info.Size() == f.Size {
		got.Add(f.Size)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	part := path + ".part"
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	if err := out.Truncate(f.Size); err != nil {
		out.Close()
		os.Remove(part)
		return err
	}

	nChunks := int((f.Size + chunkSize - 1) / chunkSize)
	if conns < 1 {
		conns = 1
	}
	if nChunks > 0 && conns > nChunks {
		conns = nChunks
	}

	uc := newURLCache(client, url)
	if nChunks > 1 {
		uc.resolve(ctx, "")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Pipelined SHA256 hasher: hashes chunks 0, 1, 2, ... sequentially as soon as each
	// contiguous chunk completes, while those 64 MiB are still hot in Linux OS page cache.
	var hashMu sync.Mutex
	hashCond := sync.NewCond(&hashMu)
	doneChunks := make([]bool, nChunks)
	hashStop := false
	sum := sha256.New()
	var hashErr error
	hashDone := make(chan struct{})
	go func() {
		defer close(hashDone)
		buf := make([]byte, 1<<20)
		next := 0
		for next < nChunks {
			hashMu.Lock()
			for !doneChunks[next] && !hashStop {
				hashCond.Wait()
			}
			stop := hashStop
			ready := doneChunks[next]
			hashMu.Unlock()
			if !ready && stop {
				return
			}
			off := int64(next) * chunkSize
			size := min(chunkSize, f.Size-off)
			if _, err := io.CopyBuffer(sum, io.NewSectionReader(out, off, size), buf); err != nil {
				hashErr = err
				return
			}
			next++
		}
	}()

	chunkIndices := make(chan int)
	go func() {
		defer close(chunkIndices)
		for i := range nChunks {
			select {
			case chunkIndices <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	var once sync.Once
	var failed error
	for range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range chunkIndices {
				from := int64(idx) * chunkSize
				to := min(from+chunkSize, f.Size)
				if err := chunk(ctx, client, uc, out, from, to, f.Size, got); err != nil {
					once.Do(func() { failed = err; cancel() })
					return
				}
				hashMu.Lock()
				doneChunks[idx] = true
				hashCond.Signal()
				hashMu.Unlock()
			}
		}()
	}
	wg.Wait()

	hashMu.Lock()
	hashStop = true
	hashCond.Broadcast()
	hashMu.Unlock()
	<-hashDone

	if failed != nil {
		out.Close()
		return failed
	}
	if hashErr != nil {
		out.Close()
		return hashErr
	}
	if have := hex.EncodeToString(sum.Sum(nil)); have != f.SHA256 {
		out.Close()
		os.Remove(part)
		return fmt.Errorf("SHA256 не совпал: %s вместо %s", have, f.SHA256)
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(part, path)
}

var errURLRefresh = errors.New("signed download URL expired")

// chunk downloads bytes [from, to) and retries a failed or stalled request from where it stopped.
func chunk(ctx context.Context, client *http.Client, uc *urlCache, out io.WriterAt, from, to, totalSize int64, got *atomic.Int64) error {
	var last error
	for try := 0; try < chunkTries && from < to; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		targetURL := uc.get()
		n, err := func() (int64, error) {
			// a chunk slower than ~100 KB/s is a stalled connection
			ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
			if err != nil {
				return 0, err
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone) && targetURL != uc.orig {
				return 0, errURLRefresh
			}
			fullOK := resp.StatusCode == http.StatusOK && from == 0 && to == totalSize
			if resp.StatusCode != http.StatusPartialContent && !fullOK {
				return 0, fmt.Errorf("HTTP %d на запрос диапазона", resp.StatusCode)
			}
			return io.Copy(io.NewOffsetWriter(out, from), io.TeeReader(io.LimitReader(resp.Body, to-from), counter{got}))
		}()
		if errors.Is(err, errURLRefresh) {
			uc.resolve(ctx, targetURL)
			last = err
			continue
		}
		from += n
		if last = err; n > 0 {
			try = 0 // progress: this connection works, the count of attempts starts over
		}
	}
	switch {
	case from >= to:
		return nil
	case last == nil:
		return fmt.Errorf("сервер закрывает соединение раньше конца диапазона")
	}
	return last
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return len(p), nil
}
