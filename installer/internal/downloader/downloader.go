package downloader

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/8h9x/FortniteCNManifestArchive/installer/internal/manifest"
)

const (
	maxAttempts     = 3
	progressRefresh = 150 * time.Millisecond
)

type Options struct {
	CacheDir    string
	MirrorHost  string
	Concurrency int
	SkipVerify  bool
	OnProgress  func(Progress)
}

type Progress struct {
	DownloadedBytes int64
	TotalBytes      int64
	CompletedFiles  int
	TotalFiles      int
}

// DownloadPackages fetches every package into opts.CacheDir, checking size and MD5.
// Files already in the cache that pass the same checks are reused.
func DownloadPackages(ctx context.Context, packages []manifest.Package, opts Options) error {
	if err := os.MkdirAll(opts.CacheDir, 0o755); err != nil {
		return err
	}

	workers := opts.Concurrency
	if workers <= 0 {
		workers = 4
	}
	workers = min(workers, len(packages))

	var totalBytes int64
	for _, pkg := range packages {
		totalBytes += pkg.SizeBytes
	}

	var downloaded atomic.Int64
	var completed atomic.Int32
	report := func() {
		if opts.OnProgress != nil {
			opts.OnProgress(Progress{
				DownloadedBytes: downloaded.Load(),
				TotalBytes:      totalBytes,
				CompletedFiles:  int(completed.Load()),
				TotalFiles:      len(packages),
			})
		}
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var ticker sync.WaitGroup
	stopTicker := make(chan struct{})
	if opts.OnProgress != nil {
		ticker.Go(func() {
			t := time.NewTicker(progressRefresh)
			defer t.Stop()
			for {
				select {
				case <-stopTicker:
					return
				case <-t.C:
					report()
				}
			}
		})
	}

	jobs := make(chan manifest.Package, len(packages))
	for _, pkg := range packages {
		jobs <- pkg
	}
	close(jobs)

	var workersWG sync.WaitGroup
	for range workers {
		workersWG.Go(func() {
			for pkg := range jobs {
				if ctx.Err() != nil {
					return
				}
				if err := downloadPackage(ctx, pkg, opts, &downloaded); err != nil {
					cancel(err)
					return
				}
				completed.Add(1)
				report()
			}
		})
	}
	workersWG.Wait()

	close(stopTicker)
	ticker.Wait()

	if err := context.Cause(ctx); err != nil {
		return err
	}
	report()
	return nil
}

func downloadPackage(ctx context.Context, pkg manifest.Package, opts Options, downloaded *atomic.Int64) error {
	dest := filepath.Join(opts.CacheDir, pkg.Filename)

	if isCached(dest, pkg, opts.SkipVerify) {
		downloaded.Add(pkg.SizeBytes)
		return nil
	}

	url, err := manifest.RewriteHost(pkg.URL, opts.MirrorHost)
	if err != nil {
		return fmt.Errorf("%s: %w", pkg.Filename, err)
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		written, err := fetch(ctx, url, dest, pkg, opts.SkipVerify, downloaded)
		if err == nil {
			return nil
		}
		downloaded.Add(-written) // don't count a failed attempt towards progress
		lastErr = err

		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
	}
	return fmt.Errorf("download %s failed after %d attempts: %w", pkg.Filename, maxAttempts, lastErr)
}

func isCached(path string, pkg manifest.Package, skipVerify bool) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() != pkg.SizeBytes {
		return false
	}
	if skipVerify {
		return true
	}
	sum, err := md5File(path)
	return err == nil && sum == pkg.Hash
}

func md5File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// countingWriter tallies bytes into both its own total and the shared download counter.
type countingWriter struct {
	n     int64
	total *atomic.Int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	w.total.Add(int64(len(p)))
	return len(p), nil
}

// fetch downloads url to dest through a .part file, which is only renamed into place once it
// passes the size and MD5 checks. It returns the number of bytes counted towards progress.
func fetch(ctx context.Context, url, dest string, pkg manifest.Package, skipVerify bool, downloaded *atomic.Int64) (written int64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("http %s from %s", resp.Status, url)
	}

	partPath := dest + ".part"
	out, err := os.Create(partPath)
	if err != nil {
		return 0, err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(partPath)
		}
	}()

	hash := md5.New()
	counter := &countingWriter{total: downloaded}
	_, err = io.Copy(io.MultiWriter(out, hash, counter), resp.Body)
	written = counter.n
	if err != nil {
		return written, err
	}
	if err = out.Close(); err != nil {
		return written, err
	}

	if written != pkg.SizeBytes {
		return written, fmt.Errorf("size mismatch: got %d bytes, want %d", written, pkg.SizeBytes)
	}
	if sum := hex.EncodeToString(hash.Sum(nil)); !skipVerify && sum != pkg.Hash {
		return written, fmt.Errorf("md5 mismatch: got %s, want %s", sum, pkg.Hash)
	}
	return written, os.Rename(partPath, dest)
}
