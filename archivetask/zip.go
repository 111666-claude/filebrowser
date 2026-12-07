package archivetask

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"io/fs"

	"github.com/spf13/afero"
)

// ProgressFunc is called after each entry is fully written with the number
// of completed entries and the summed source bytes of completed files.
type ProgressFunc func(done int, processedBytes int64)

// buildZip writes the frozen manifest entries into zw. Every entry is opened
// from the user's live filesystem in manifest order. A missing or unreadable
// entry, an unsafe archive name, or a context cancellation aborts the build
// with an error; the caller discards the temporary file so no partial ZIP can
// ever be published.
//
// onEntry, when non-nil, is invoked before each entry is written. It exists
// for deterministic tests (synchronization points); production leaves it nil.
func buildZip(ctx context.Context, fsys afero.Fs, t *Task, zw *zip.Writer, onEntry EntryHook, onProgress ProgressFunc) error {
	var processedBytes int64
	for i, e := range t.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if onEntry != nil {
			if err := onEntry(ctx, t, i, e); err != nil {
				return err
			}
		}
		if err := writeEntry(ctx, zw, fsys, e); err != nil {
			return fmt.Errorf("条目 %q (源路径 %s) 归档失败: %w", e.Name, e.Source, err)
		}
		if !e.IsDir {
			processedBytes += e.Size
		}
		if onProgress != nil {
			onProgress(i+1, processedBytes)
		}
	}
	return nil
}

func writeEntry(ctx context.Context, zw *zip.Writer, fsys afero.Fs, e Entry) error {
	name := e.Name
	if !SafeArchiveName(name) {
		return fmt.Errorf("refusing unsafe archive entry name: %q", name)
	}
	if e.IsDir {
		// zip directory entries conventionally end with a slash.
		name += "/"
	}

	header := &zip.FileHeader{
		Name:     name,
		Method:   zip.Deflate,
		Modified: e.ModTime,
	}
	if e.IsDir {
		header.SetMode(fs.ModeDir | 0o755)
	} else if e.Mode != 0 {
		header.SetMode(fs.FileMode(e.Mode) & fs.ModePerm)
	} else {
		header.SetMode(0o644)
	}

	w, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}

	if e.IsDir {
		_, err = w.Write(nil)
		return err
	}

	f, err := fsys.Open(e.Source)
	if err != nil {
		// The frozen manifest referenced a path that no longer exists or is
		// no longer accessible. This is the explicit task-failure path: the
		// partial archive is discarded by the caller.
		return err
	}
	defer f.Close()

	// Context-aware copy so cancel/timeout interrupts even a multi-GB entry
	// instead of waiting for the whole file to be compressed.
	if _, err := io.Copy(w, &contextReader{ctx: ctx, r: f}); err != nil {
		return err
	}
	return nil
}

// contextReader aborts reads as soon as the context is canceled.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr *contextReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := cr.r.Read(p)
	if err == nil {
		if cerr := cr.ctx.Err(); cerr != nil {
			return n, cerr
		}
	}
	return n, err
}
