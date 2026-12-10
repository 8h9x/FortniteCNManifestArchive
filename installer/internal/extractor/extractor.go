package extractor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/bodgit/sevenzip"
)

type Progress struct {
	ArchiveName    string
	ExtractedFiles int
	TotalFiles     int
	ExtractedBytes uint64
	TotalBytes     uint64
	CurrentFile    string
}

// ExtractArchive extracts a 7z archive, which may be split across several ordered volumes, into destDir.
func ExtractArchive(ctx context.Context, archiveName string, partPaths []string, destDir string, onProgress func(Progress)) error {
	parts := make([]io.ReaderAt, 0, len(partPaths))
	var size int64
	var ends []int64
	for _, p := range partPaths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			return err
		}
		size += info.Size()
		ends = append(ends, size)
		parts = append(parts, f)
	}

	zr, err := sevenzip.NewReader(&multiReaderAt{parts: parts, ends: ends}, size)
	if err != nil {
		return fmt.Errorf("open %s: %w", archiveName, err)
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}

	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()

	var totalBytes, extractedBytes uint64
	for _, f := range zr.File {
		totalBytes += f.UncompressedSize
	}

	for i, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if f.FileInfo().IsDir() {
			err = root.MkdirAll(name, 0o755)
		} else {
			err = extractFile(ctx, root, name, f)
		}
		if err != nil {
			return fmt.Errorf("extract %s: %w", f.Name, err)
		}

		extractedBytes += f.UncompressedSize
		if onProgress != nil {
			onProgress(Progress{
				ArchiveName:    archiveName,
				ExtractedFiles: i + 1,
				TotalFiles:     len(zr.File),
				ExtractedBytes: extractedBytes,
				TotalBytes:     totalBytes,
				CurrentFile:    f.Name,
			})
		}
	}
	return nil
}

func extractFile(ctx context.Context, root *os.Root, name string, f *sevenzip.File) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, &ctxReader{ctx, rc}); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}

	if !f.Modified.IsZero() {
		_ = root.Chtimes(name, f.Modified, f.Modified)
	}
	return nil
}

// ctxReader stops a long copy as soon as the context is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// multiReaderAt presents consecutive volumes as one contiguous io.ReaderAt.
type multiReaderAt struct {
	parts []io.ReaderAt
	ends  []int64
}

func (m *multiReaderAt) ReadAt(p []byte, off int64) (n int, err error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	for len(p) > 0 {
		i := sort.Search(len(m.ends), func(i int) bool { return m.ends[i] > off })
		if i == len(m.ends) {
			return n, io.EOF
		}

		var start int64
		if i > 0 {
			start = m.ends[i-1]
		}
		chunk := p[:min(int64(len(p)), m.ends[i]-off)]

		read, err := m.parts[i].ReadAt(chunk, off-start)
		n += read
		off += int64(read)
		p = p[read:]
		if err != nil && err != io.EOF {
			return n, err
		}
		if read == 0 {
			return n, io.EOF
		}
	}
	return n, nil
}
