package log_test

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/api-go/file"
	"github.com/api-go/log"
)

func TestWorkerOrder(t *testing.T) {
	for _, count := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			withWriter(t, log.Config{QueueSize: 19, Workers: count, Overflow: "block", FlushSize: 2048})
			status, _ := log.WriterService.Status()
			if !strings.Contains(status, fmt.Sprintf("0/19, workers: %d,", count)) {
				t.Fatal(status)
			}
			dir := t.TempDir()
			const total = 320
			var wg sync.WaitGroup
			for id := range 8 {
				wg.Go(func() {
					cfg := log.Config{File: filepath.Join(dir, fmt.Sprint(id))}
					l := log.NewLogger(cfg)
					cfg.File += ".gz"
					writers := []*log.Logger{l, l.New("trace"), log.NewLogger(cfg)}
					for n := range total {
						writers[n%3].Info(fmt.Sprintf("file-%d-row-%04d", id, n))
					}
				})
			}
			wg.Wait()
			if e := log.WriterService.Stop(nil); e != nil {
				t.Fatal(e)
			}
			for id := range 8 {
				var b bytes.Buffer
				if e := log.QueryFile(context.Background(), filepath.Join(dir, fmt.Sprint(id)+".gz"), &b, log.QueryOptions{Raw: true}); e != nil {
					t.Fatal(e)
				}
				lines := strings.Split(strings.TrimSpace(b.String()), "\n")
				if len(lines) != total {
					t.Fatal(id, len(lines))
				}
				for n, line := range lines {
					if !strings.Contains(line, fmt.Sprintf("file-%d-row-%04d", id, n)) {
						t.Fatalf("file %d out of order at %d", id, n)
					}
				}
			}
		})
	}
}

func TestWorkerIsolation(t *testing.T) {
	withWriter(t, log.Config{QueueSize: 23, Workers: 2, Overflow: "block", FlushSize: 1})
	h := &heldWriter{started: make(chan struct{}), release: make(chan struct{})}
	log.RegisterWriterMaker("paused", func(*log.Config) log.Writer { return h })
	slow := log.NewLogger(log.Config{File: "paused://writer"})
	dir := t.TempDir()
	var outputs []string
	for i := range 2 {
		outputs = append(outputs, filepath.Join(dir, fmt.Sprint(i)))
	}
	slow.Info("stall")
	<-h.started
	defer close(h.release)
	for _, p := range outputs {
		log.NewLogger(log.Config{File: p, NoCompress: true}).Info("progress")
	}
	// The console/custom destination is on worker zero. One of the two
	// consecutive file destinations must be able to progress without it.
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case <-tick.C:
			for _, p := range outputs {
				if v, e := file.Read(p); e == nil && strings.Contains(v, "progress") {
					return
				}
			}
		case <-timeout:
			t.Fatal("an unrelated file stalled")
		}
	}
}

// One saturated lane must be able to consume the entire queue budget.
func TestWorkerGlobalCapacity(t *testing.T) {
	const size = 17
	withWriter(t, log.Config{QueueSize: size, Workers: 8, Overflow: "drop"})
	h := &heldWriter{started: make(chan struct{}), release: make(chan struct{})}
	log.RegisterWriterMaker("busy", func(*log.Config) log.Writer { return h })
	w := log.NewLogger(log.Config{File: "busy://writer"})
	before := log.GetDroppedLogs()
	w.Info("first")
	<-h.started
	for i := range size {
		w.Info(fmt.Sprint(i))
	}
	w.Info("overflow")
	status, _ := log.WriterService.Status()
	close(h.release)
	if err := log.WriterService.Stop(nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "17/17, workers: 8") || log.GetDroppedLogs() != before+1 || len(h.messages) != size+1 {
		t.Fatal(status, h.messages)
	}
	for i := range size {
		if h.messages[i+1] != fmt.Sprint(i) {
			t.Fatal("lost ordering", h.messages)
		}
	}
}

func TestWorkerRepeatedDrain(t *testing.T) {
	withWriter(t, log.Config{Workers: 4, QueueSize: 101, Overflow: "block"})
	dir := t.TempDir()
	var writers [8]*log.Logger
	for i := range writers {
		writers[i] = log.NewLogger(log.Config{File: filepath.Join(dir, fmt.Sprint(i)), NoCompress: true})
	}
	for j := range 5 {
		if err := log.WriterService.Start(nil, nil); err != nil {
			t.Fatal(err)
		}
		for k := range 155 {
			for _, w := range writers {
				w.Info(fmt.Sprintf("row-%d-%d", j, k))
			}
		}
		if e := log.WriterService.Stop(nil); e != nil {
			t.Fatal(e)
		}
	}
	for i := range writers {
		data, e := file.Read(filepath.Join(dir, fmt.Sprint(i)))
		if e != nil || strings.Count(data, "\n") != 5*155 {
			t.Fatal(e, i)
		}
		for offset, line := range strings.Split(strings.TrimSpace(data), "\n") {
			if !strings.Contains(line, fmt.Sprintf("row-%d-%d\"", offset/155, offset%155)) {
				t.Fatal(i, offset)
			}
		}
	}
}

func TestWorkerDefaultAndLimits(t *testing.T) {
	for _, tc := range []struct{ workers, size, want int }{{0, 10000, min(4, runtime.GOMAXPROCS(0))}, {8, 3, 3}, {1, 10000, 1}} {
		t.Run(fmt.Sprint(tc.workers), func(t *testing.T) {
			withWriter(t, log.Config{Workers: tc.workers, QueueSize: tc.size})
			status, _ := log.WriterService.Status()
			if !strings.Contains(status, fmt.Sprintf("0/%d, workers: %d,", tc.size, tc.want)) {
				t.Fatal(status)
			}
		})
	}
}
