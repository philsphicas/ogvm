package runner

import (
	"fmt"
	"os"
	"sync"
)

// maxSerialLog bounds a serial log file; a longer log is rotated to
// NAME.1, replacing the previous one.
const maxSerialLog = 16 << 20

// logFile is a boot's serial log, written by the console broker.
type logFile struct {
	mu   sync.Mutex
	path string
	file *os.File
	size int64
}

func newLogFile(path string) (*logFile, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &logFile{path: path, file: f, size: info.Size()}, nil
}

// Write appends p, rotating the file when it is full. It reports a failure
// (the broker then stops logging this boot and says so); it never truncates
// the log unless the rotation moved it aside.
func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	if l.size+int64(len(p)) > maxSerialLog {
		if err := os.Rename(l.path, l.path+".1"); err != nil {
			return 0, fmt.Errorf("rotating the serial log: %w", err)
		}
		l.file.Close()
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			l.file = nil
			return 0, err
		}
		l.file, l.size = f, 0
	}
	n, err := l.file.Write(p)
	l.size += int64(n)
	return n, err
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
