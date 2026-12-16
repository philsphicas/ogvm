package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// maxSerialLog bounds a serial log file, and maxProcessLog QEMU's and the
// software TPM's log file; a longer log is rotated to NAME.1, replacing
// the previous one, so a boot keeps at most twice as much, its latest.
const (
	maxSerialLog  = 16 << 20
	maxProcessLog = 4 << 20
)

// logFile is a boot's log, rotated when it is full.
type logFile struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
	max  int64
	// notice, if set, starts a rotated file, saying output was moved.
	notice string
}

func newLogFile(path string, max int64, notice string) (*logFile, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &logFile{path: path, file: f, size: info.Size(), max: max, notice: notice}, nil
}

// Write appends p, rotating the file whenever it is full. It reports a
// failure (the caller then stops logging this boot and says so); it never
// truncates the log unless the rotation moved it aside.
func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	written := 0
	for len(p) > 0 {
		if l.file == nil {
			return written, os.ErrClosed
		}
		if l.size >= l.max {
			if err := l.rotate(); err != nil {
				return written, err
			}
		}
		n, err := l.file.Write(p[:min(int64(len(p)), l.max-l.size)])
		l.size += int64(n)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// rotate moves the log aside to NAME.1 and starts it again. l.mu is held.
func (l *logFile) rotate() error {
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return fmt.Errorf("rotating %s: %w", l.path, err)
	}
	l.file.Close()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		l.file = nil
		return fmt.Errorf("starting %s again after moving it to %s.1: %w", l.path, l.path, err)
	}
	l.file, l.size = f, 0
	if l.notice != "" {
		n, err := fmt.Fprintf(f, l.notice, filepath.Base(l.path)+".1")
		l.size += int64(n)
		return err
	}
	return nil
}

// Close closes the log.
func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// processLog is the log of a boot's child processes, QEMU and the software
// TPM, which write to a pipe that it reads. It keeps reading whatever
// happens to the log, so that a child never waits for it. Its reader owns
// the log file, which it closes as it ends.
type processLog struct {
	*logFile
	// w is the pipe the children write to.
	w      *os.File
	r      *os.File
	copied chan struct{}
}

// processLogNotice starts a rotated process log.
const processLogNotice = "[ogvm: this log reached its size limit; the output before this is in %s, and anything older was dropped]\n"

// startProcessLog creates the process log at path; failed is called once
// if writing it fails.
func startProcessLog(path string, max int64, failed func(error)) (*processLog, error) {
	log, err := newLogFile(path, max, processLogNotice)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	p := &processLog{logFile: log, w: w, r: r, copied: make(chan struct{})}
	go func() {
		defer close(p.copied)
		defer func() { _ = log.Close() }()
		buf := make([]byte, 32*1024)
		broken := false
		for {
			n, err := r.Read(buf)
			if n > 0 && !broken {
				if _, werr := log.Write(buf[:n]); werr != nil {
					broken = true
					// Not to hold up the reading.
					go failed(werr)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return p, nil
}

// Close ends the log once its writers, which have exited, are done: it
// waits at most wait for the rest of their output, and then not for the
// reader, which may be stuck writing the log.
func (p *processLog) Close(wait time.Duration) {
	_ = p.w.Close()
	select {
	case <-p.copied:
	case <-time.After(wait):
		// Something holds the pipe open, or the log is stuck.
	}
	_ = p.r.Close()
}
