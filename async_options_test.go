package log_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/api-go/config"
	"github.com/api-go/file"
	"github.com/api-go/log"
)

func withWriter(t testing.TB, c log.Config) {
	t.Helper()
	old := log.DefaultConfig()
	running := log.WriterService.Running.Load()
	if e := log.WriterService.Stop(nil); e != nil {
		t.Fatal(e)
	}
	log.SetDefaultConfig(c)
	t.Cleanup(func() {
		log.WriterService.Stop(nil)
		log.SetDefaultConfig(old)
		if running {
			if e := log.WriterService.Start(nil, nil); e != nil {
				t.Error(e)
			}
		}
	})
	if e := log.WriterService.Start(nil, nil); e != nil {
		t.Fatal(e)
	}
}

func TestSharedWriter(t *testing.T) {
	dir := t.TempDir()
	withWriter(t, log.Config{QueueSize: 1, Overflow: "block", FlushInterval: config.Duration(time.Hour), FlushSize: 128})
	cfg := log.Config{File: filepath.Join(dir, "events"), QueueSize: 999}
	w := log.NewLogger(cfg)
	if cap(log.WriterService.LogChannel) != 1 {
		t.Fatal("logger changed queue")
	}
	before := log.GetDroppedLogs()
	child := w.New("trace")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			w.AddSensitive("client_key")
			for j := range 100 {
				child.Info("test", "details", []map[string]any{{"Client-Key": "canary", "token": "builtin", "seq": i*100 + j}})
			}
		})
	}
	wg.Wait()
	if e := log.WriterService.Stop(nil); e != nil || log.GetDroppedLogs() != before {
		t.Fatal(e, log.GetDroppedLogs()-before)
	}
	path, e := log.LogPath(cfg, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	var buf bytes.Buffer
	if e := log.QueryFile(context.Background(), path, &buf, log.QueryOptions{Raw: true}); e != nil {
		t.Fatal(e)
	}
	if bytes.Count(buf.Bytes(), []byte("\n")) != 800 || strings.Contains(buf.String(), "canary") || strings.Contains(buf.String(), "builtin") {
		t.Fatal("lost rows or unmasked field")
	}
	plain := filepath.Join(dir, "plain")
	log.NewLogger(log.Config{File: plain, NoCompress: true}).Info("test", "Client-Key", "canary")
	b, e := file.Read(plain)
	if e != nil || !strings.Contains(b, "canary") {
		t.Fatal("sensitive keys escaped scope", e)
	}
}
func TestLineOptions(t *testing.T) {
	withWriter(t, log.Config{MaxLineSize: 18 << 20})
	cfg := log.Config{File: filepath.Join(t.TempDir(), "large"), MaxLineSize: 1}
	w := log.NewLogger(cfg)
	w.Info(strings.Repeat("a", 17<<20))
	if e := log.WriterService.Stop(nil); e != nil {
		t.Fatal(e)
	}
	path, _ := log.LogPath(cfg, time.Now())
	var out bytes.Buffer
	if e := log.QueryFile(context.Background(), path, &out, log.QueryOptions{Raw: true}); e != nil || out.Len() < 17<<20 {
		t.Fatal(out.Len(), e)
	}
	log.SetDefaultConfig(log.Config{MaxLineSize: 100})
	if e := log.WriterService.Start(nil, nil); e != nil {
		t.Fatal(e)
	}
	w.Info(strings.Repeat("a", 101))
	if log.WriterService.Stop(nil) == nil {
		t.Fatal("oversized record accepted")
	}
}

type heldWriter struct {
	started, release chan struct{}
	messages         []string
}

func (h *heldWriter) Run() {}
func (h *heldWriter) Log(entry log.LogEntry, data []byte) {
	if len(h.messages) == 0 {
		close(h.started)
		<-h.release
	}
	h.messages = append(h.messages, entry.(*log.InfoLog).Info)
}
func TestOverflowPolicies(t *testing.T) {
	for _, global := range []string{"block", "drop"} {
		t.Run(global, func(t *testing.T) {
			withWriter(t, log.Config{QueueSize: 1, Overflow: global})
			before := log.GetDroppedLogs()
			h := &heldWriter{started: make(chan struct{}), release: make(chan struct{})}
			log.RegisterWriterMaker("held-"+global, func(*log.Config) log.Writer { return h })
			cfg := log.Config{File: "held-" + global + "://events"}
			inherited := log.NewLogger(cfg)
			cfg.Overflow = "drop"
			if global == "drop" {
				cfg.Overflow = "block"
			}
			override := log.NewLogger(cfg)
			block, drop := inherited, override
			if global == "drop" {
				block, drop = override, inherited
			}
			block.Info("one")
			<-h.started
			block.Info("two")
			done := make(chan struct{})
			go func() { drop.Info("discard"); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				close(h.release)
				t.Fatal("drop blocked")
			}
			if log.GetDroppedLogs() != before+1 {
				close(h.release)
				t.Fatal("missing drop count")
			}
			go func() { close(h.release) }()
			block.Info("three")
			if e := log.WriterService.Stop(nil); e != nil {
				t.Fatal(e)
			}
			if strings.Join(h.messages, ",") != "one,two,three" || log.GetDroppedLogs() != before+1 {
				t.Fatal(h.messages, log.GetDroppedLogs()-before)
			}
		})
	}
}
func TestWriterConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	if e := file.Write("env.yaml", "log:\n  workers: 3\n  flushInterval: 45ms\n  queueSize: 4\n  overflow: block\n  maxLineSize: 1024\n  flushSize: 52\n"); e != nil {
		t.Fatal(e)
	}
	var v log.Config
	if e := config.Load(&v, "log"); e != nil || v.Workers != 3 || time.Duration(v.FlushInterval) != 45*time.Millisecond || v.QueueSize != 4 || v.MaxLineSize != 1024 || v.FlushSize != 52 || v.Overflow != "block" {
		t.Fatal(e, v)
	}
}

func TestStructuredSinkMask(t *testing.T) {
	var received bytes.Buffer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(&received, r.Body)
		io.WriteString(w, `{"errors":false}`)
	}))
	w := log.NewLogger(log.Config{File: "es" + strings.TrimPrefix(srv.URL, "http")})
	withWriter(t, log.Config{})
	w.AddSensitive("customId")
	w.Info("audit", "details", map[string]any{"Custom-ID": "canary", "password": "builtin", "visible": "keep"})
	e := log.WriterService.Stop(nil)
	srv.Close()
	if e != nil || strings.Contains(received.String(), "canary") || strings.Contains(received.String(), "builtin") || !strings.Contains(received.String(), "keep") {
		t.Fatal("structured sink field masking", e)
	}
}

func BenchmarkSharedFiles(b *testing.B) {
	for _, count := range []int{1, 8} {
		for _, n := range []int{1, 2, 4, 8} {
			b.Run(fmt.Sprintf("files-%d/workers-%d", count, n), func(b *testing.B) {
				dir := b.TempDir()
				writers := make([]*log.Logger, count)
				for i := range writers {
					writers[i] = log.NewLogger(log.Config{File: filepath.Join(dir, fmt.Sprintf("events-%d", i)), Overflow: "block"})
				}
				withWriter(b, log.Config{Workers: n})
				before := log.GetDroppedLogs()
				b.ReportAllocs()
				b.SetParallelism(max(1, 32/runtime.GOMAXPROCS(0)))
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					i := 0
					for pb.Next() {
						writers[i%count].Info("event", "worker_seq", i, "token", "hidden")
						i++
					}
				})
				if e := log.WriterService.Stop(nil); e != nil {
					b.Fatal(e)
				}
				b.StopTimer()
				if log.GetDroppedLogs() != before {
					b.Fatal("dropped rows")
				}
			})
		}
	}
}
