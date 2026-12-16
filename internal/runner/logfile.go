package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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
// TPM, which write to a pipe. Its reader only queues what they write, and a
// writer of its own writes the log, so that a child never waits for the
// log, even a stuck one: beyond processLogQueue chunks, the oldest output
// waiting is dropped, so that the latest is kept, and the log says how much.
type processLog struct {
	*logFile
	// w is the pipe the children write to.
	w, r *os.File
	// written closes when the writer is done.
	written chan struct{}
}

// processLogQueue bounds the output waiting for the log, in reads of up to
// 32 KiB.
const processLogQueue = 64

// processLogNotice starts a rotated process log.
const processLogNotice = "[ogvm: this log reached its size limit and started again; the output before this was moved to %s, replacing older output there]\n"

// startProcessLog creates the process log at path; failed is called, once,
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
	p := &processLog{logFile: log, w: w, r: r, written: make(chan struct{})}
	queue := make(chan []byte, processLogQueue)
	var dropped atomic.Int64
	go func() {
		defer close(queue)
		for {
			buf := make([]byte, 32*1024)
			n, err := r.Read(buf)
			for n > 0 {
				select {
				case queue <- buf[:n]:
					n = 0
				default:
					select {
					case old := <-queue:
						dropped.Add(int64(len(old)))
					default:
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(p.written)
		defer func() { _ = log.Close() }()
		broken := false
		write := func(data []byte) {
			if _, err := log.Write(data); err != nil && !broken {
				broken = true
				failed(err)
			}
		}
		for data := range queue {
			if !broken {
				write(data)
			}
		}
		if n := dropped.Load(); n > 0 && !broken {
			write(fmt.Appendf(nil, "[ogvm: %d bytes of output were dropped: the log was not keeping up]\n", n))
		}
	}()
	return p, nil
}

// Close ends the log once its writers, which have exited, are done: it
// waits at most wait for the rest of their output to be written, and then
// not for a log that is stuck. It reports whether the log was finished.
func (p *processLog) Close(wait time.Duration) bool {
	_ = p.w.Close()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	finished := true
	select {
	case <-p.written:
	case <-timer.C:
		finished = false
	}
	_ = p.r.Close()
	return finished
}
