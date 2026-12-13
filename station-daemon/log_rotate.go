package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
)

const (
	// Strict <= 1 MB total log footprint in Station tmpfs RAM (512 KB active + 512 KB .1 backup).
	stationLogMaxBytes = 512 * 1024
)

var (
	logOutMu sync.Mutex
	logOut   io.Writer = os.Stderr
)

func setLogOutput(w io.Writer) {
	logOutMu.Lock()
	if w != nil {
		logOut = w
	} else {
		logOut = os.Stderr
	}
	logOutMu.Unlock()
}

func logf(format string, args ...any) {
	logOutMu.Lock()
	w := logOut
	logOutMu.Unlock()
	_, _ = fmt.Fprintf(w, format, args...)
}

// RotatingLog is a thread-safe, size-bounded file writer that keeps at most
// one rotated backup (<path>.1) so /tmp/station-rx.log can never exhaust tmpfs RAM.
type RotatingLog struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	f        *os.File
	written  int64
}

func NewRotatingLog(path string, maxBytes int64) (*RotatingLog, error) {
	if maxBytes < 4096 {
		maxBytes = 4096
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}
	return &RotatingLog{
		path:     path,
		maxBytes: maxBytes,
		f:        f,
	}, nil
}

func (rl *RotatingLog) Write(p []byte) (int, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.f == nil {
		return 0, os.ErrClosed
	}
	if rl.written > 0 && rl.written+int64(len(p)) > rl.maxBytes {
		_ = rl.f.Close()
		_ = os.Rename(rl.path, rl.path+".1")
		nf, err := os.OpenFile(rl.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			rl.f = nil
			return 0, err
		}
		rl.f = nf
		rl.written = 0
	}
	n, err := rl.f.Write(p)
	rl.written += int64(n)
	return n, err
}

func (rl *RotatingLog) Close() error {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.f == nil {
		return nil
	}
	err := rl.f.Close()
	rl.f = nil
	return err
}

// delayStore persists calibrated delay_ms to NAND flash ONLY when the integer value
// actually changes, using atomic temp+rename to prevent torn writes and avoid flash wear.
type delayStore struct {
	mu        sync.Mutex
	path      string
	lastSaved int
	hasSaved  bool
}

func newDelayStore(path string, initial int, existsOnDisk bool) *delayStore {
	return &delayStore{
		path:      path,
		lastSaved: initial,
		hasSaved:  existsOnDisk,
	}
}

func (ds *delayStore) SaveIfChanged(delayMs int) bool {
	if delayMs < defaultMinStationMs || delayMs > maxStationMs {
		return false
	}
	ds.mu.Lock()
	defer ds.mu.Unlock()
	if ds.hasSaved && ds.lastSaved == delayMs {
		return false
	}
	tmp := ds.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(delayMs)), 0644); err != nil {
		return false
	}
	if err := os.Rename(tmp, ds.path); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	ds.lastSaved = delayMs
	ds.hasSaved = true
	return true
}
