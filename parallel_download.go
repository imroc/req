package req

import (
	"context"
	"fmt"
	"io"
	urlpkg "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type ParallelDownload struct {
	url         string
	client      *Client
	concurrency int
	output      io.Writer
	filename    string
	segmentSize int64
	perm        os.FileMode
	tempRootDir string
	tempDir     string
}

func (pd *ParallelDownload) ensure() error {
	if pd.concurrency <= 0 {
		pd.concurrency = 5
	}
	if pd.segmentSize <= 0 {
		pd.segmentSize = 1073741824 // 10MB
	}
	if pd.perm == 0 {
		pd.perm = 0777
	}
	if pd.tempRootDir == "" {
		pd.tempRootDir = os.TempDir()
	}
	if err := os.MkdirAll(pd.tempRootDir, os.ModePerm); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(pd.tempRootDir, "req-download-*")
	if err != nil {
		return err
	}
	pd.tempDir = dir
	if pd.client.DebugLog {
		pd.client.log.Debugf("use temporary directory %s", pd.tempDir)
		pd.client.log.Debugf("download with %d concurrency and %d bytes segment size", pd.concurrency, pd.segmentSize)
	}
	return nil
}

func (pd *ParallelDownload) SetSegmentSize(segmentSize int64) *ParallelDownload {
	pd.segmentSize = segmentSize
	return pd
}

func (pd *ParallelDownload) SetTempRootDir(tempRootDir string) *ParallelDownload {
	pd.tempRootDir = tempRootDir
	return pd
}

func (pd *ParallelDownload) SetFileMode(perm os.FileMode) *ParallelDownload {
	pd.perm = perm
	return pd
}

func (pd *ParallelDownload) SetConcurrency(concurrency int) *ParallelDownload {
	pd.concurrency = concurrency
	return pd
}

func (pd *ParallelDownload) SetOutput(output io.Writer) *ParallelDownload {
	if output != nil {
		pd.output = output
	}
	return pd
}

func (pd *ParallelDownload) SetOutputFile(filename string) *ParallelDownload {
	pd.filename = filename
	return pd
}

func getRangeTempFile(rangeStart, rangeEnd int64, workerDir string) string {
	return filepath.Join(workerDir, fmt.Sprintf("temp-%d-%d", rangeStart, rangeEnd))
}

type downloadTask struct {
	index                int
	rangeStart, rangeEnd int64
	tempFilename         string
}

func (pd *ParallelDownload) handleTask(ctx context.Context, t *downloadTask) error {
	t.tempFilename = getRangeTempFile(t.rangeStart, t.rangeEnd, pd.tempDir)
	if pd.client.DebugLog {
		pd.client.log.Debugf("downloading segment %d-%d", t.rangeStart, t.rangeEnd)
	}
	file, err := os.OpenFile(t.tempFilename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
	if err != nil {
		return err
	}
	// Keep ownership of the file even if the request fails before handleDownload.
	defer file.Close()
	return pd.client.Get(pd.url).
		SetHeader("Range", fmt.Sprintf("bytes=%d-%d", t.rangeStart, t.rangeEnd)).
		SetOutput(struct{ io.Writer }{file}).
		Do(ctx).Err
}

func (pd *ParallelDownload) mergeFile(ctx context.Context, completed <-chan *downloadTask, count int) error {
	file := pd.output
	if file == nil {
		output, err := pd.getOutputFile()
		if err != nil {
			return err
		}
		defer output.Close()
		file = output
	}
	// Only the merger owns the out-of-order results.
	pending := make(map[int]*downloadTask)
	for i := 0; i < count; i++ {
		for pending[i] == nil {
			select {
			case task := <-completed:
				pending[task.index] = task
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		tempFile, err := os.Open(pending[i].tempFilename)
		delete(pending, i)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, tempFile)
		tempFile.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (pd *ParallelDownload) Do(ctx ...context.Context) (err error) {
	if err := pd.ensure(); err != nil {
		return err
	}
	defer func() {
		if cleanupErr := os.RemoveAll(pd.tempDir); err == nil {
			err = cleanupErr
		}
	}()
	resp := pd.client.Head(pd.url).Do(ctx...)
	if resp.Err != nil {
		return resp.Err
	}
	if resp.ContentLength <= 0 {
		return fmt.Errorf("bad content length: %d", resp.ContentLength)
	}

	parent := context.Background()
	if len(ctx) > 0 && ctx[0] != nil {
		parent = ctx[0]
	}
	run, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	count := int((resp.ContentLength-1)/pd.segmentSize + 1)
	tasks := make(chan *downloadTask)
	completed := make(chan *downloadTask)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := pd.mergeFile(run, completed, count); err != nil {
			cancel(err)
		}
	})
	for range min(pd.concurrency, count) {
		wg.Go(func() {
			for task := range tasks {
				if run.Err() != nil {
					return
				}
				if err := pd.handleTask(run, task); err != nil {
					cancel(err)
					return
				}
				select {
				case completed <- task:
				case <-run.Done():
					return
				}
			}
		})
	}

dispatch:
	for i := range count {
		start := int64(i) * pd.segmentSize
		end := start + min(pd.segmentSize, resp.ContentLength-start) - 1
		select {
		case tasks <- &downloadTask{index: i, rangeStart: start, rangeEnd: end}:
		case <-run.Done():
			break dispatch
		}
	}
	close(tasks)
	wg.Wait()
	if err := context.Cause(run); err != nil {
		return err
	}
	if pd.client.DebugLog {
		if pd.filename != "" {
			pd.client.log.Debugf("download completed from %s to %s", pd.url, pd.filename)
		} else {
			pd.client.log.Debugf("download completed for %s", pd.url)
		}
	}
	return nil
}

func (pd *ParallelDownload) getOutputFile() (*os.File, error) {
	if pd.filename == "" {
		u, err := urlpkg.Parse(pd.url)
		if err != nil {
			panic(err)
		}
		paths := strings.Split(u.Path, "/")
		for i := len(paths) - 1; i > 0; i-- {
			if paths[i] != "" {
				pd.filename = paths[i]
				break
			}
		}
		if pd.filename == "" {
			pd.filename = "download"
		}
	}
	filename := pd.filename
	if pd.client.outputDirectory != "" && !filepath.IsAbs(filename) {
		filename = filepath.Join(pd.client.outputDirectory, filename)
	}
	return os.OpenFile(filename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, pd.perm)
}
