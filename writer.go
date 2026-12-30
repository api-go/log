package log

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Writer 日志写入接口
type Writer interface {
	Log(LogEntry, []byte)
	Run()
}

// logPayload 包含路由信息的包裹
type logPayload struct {
	entry  LogEntry
	buf    []byte
	writer Writer      // 目标自定义 Writer
	file   *FileWriter // 目标文件 Writer
}

// writerService manages the background writing of log entries.
type writerService struct {
	lifecycle  sync.Mutex
	submitMu   sync.RWMutex
	interval   time.Duration
	block      bool
	limits     atomic.Pointer[Config]
	Running    atomic.Bool
	StopChan   chan struct{}
	LogChannel chan logPayload // Single-worker fast path.
	pool       *workerQueue
	count      int
	workers    sync.WaitGroup
	Dropped    atomic.Uint64
	Writers    atomic.Value // []Writer
	WriterLock sync.Mutex

	Files        map[string]*FileWriter
	destinations map[string]*FileWriter
	ordered      []*FileWriter
	FilesLock    sync.RWMutex
}

var (
	// WriterService is the global instance of defaultService.
	WriterService = newWriterService()
)

func newWriterService() *writerService {
	service := &writerService{
		Files:        make(map[string]*FileWriter),
		destinations: make(map[string]*FileWriter),
	}
	service.Writers.Store([]Writer{})
	return service
}

// ConsoleWriter 控制台写入器
type ConsoleWriter struct {
}

func (w *ConsoleWriter) Log(entry LogEntry, data []byte) {
	fmt.Println(Viewable(string(data)))
}

func (w *ConsoleWriter) Run() {
}

func init() {
	RegisterWriterMaker("console", func(conf *Config) Writer {
		return &ConsoleWriter{}
	})
}

func (s *writerService) submit(p logPayload, overflow string) {
	s.submitMu.RLock()
	if s.Running.Load() {
		block := overflow == "block" || overflow != "drop" && s.block
		var accepted bool
		if s.pool != nil {
			accepted = s.pool.push(p, block)
		} else if block {
			s.LogChannel <- p
			accepted = true
		} else {
			select {
			case s.LogChannel <- p:
				accepted = true
			default:
			}
		}
		if accepted {
			s.submitMu.RUnlock()
			return
		}
	} else {
		if p.file != nil {
			if drain := s.StopChan; drain != nil {
				s.submitMu.RUnlock()
				<-drain
				s.submit(p, overflow)
				return
			}
			p.file.writeSync(time.Now(), p.buf)
			s.submitMu.RUnlock()
			return
		}
		s.submitMu.RUnlock()
		s.processLog(p)
		return
	}
	s.submitMu.RUnlock()
	if p.entry != nil {
		putEntry(p.entry)
	}
	if n := s.Dropped.Add(1); n%1000 == 1 {
		fmt.Fprintln(os.Stderr, "log queue unavailable, dropped", n)
	}
}

// GetDroppedLogs 获取被丢弃的日志数量
func GetDroppedLogs() uint64 {
	return WriterService.Dropped.Load()
}

// Start implements starter.Service interface.
func (s *writerService) Start(_ context.Context, _ *Logger) error {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if s.Running.Load() {
		return nil
	}
	conf := DefaultConfig()
	if e := conf.validateWriter(); e != nil {
		return e
	}
	s.block = conf.Overflow == "block"
	s.limits.Store(&conf)
	size := conf.QueueSize
	if size == 0 {
		size = 10000
	}
	s.interval = time.Duration(conf.FlushInterval)
	if s.interval == 0 {
		s.interval = 200 * time.Millisecond
	}
	count := conf.Workers
	if count == 0 {
		count = min(4, runtime.GOMAXPROCS(0))
	}
	count = min(size, count)
	s.count = count
	if count == 1 {
		s.LogChannel = make(chan logPayload, size)
	} else {
		s.LogChannel = nil
		s.pool = newWorkerQueue(count, size)
	}
	s.StopChan = make(chan struct{})
	s.Running.Store(true)
	for i := range count {
		s.workers.Go(func() { s.writerRunner(i) })
	}
	return nil
}

func (s *writerService) Stop(_ context.Context) error {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.submitMu.Lock()
	running := s.Running.Swap(false)
	if running {
		if s.pool == nil {
			close(s.LogChannel)
		} else {
			s.pool.stop()
		}
	}
	s.submitMu.Unlock()
	if running {
		s.workers.Wait()
		defer func() {
			s.submitMu.Lock()
			close(s.StopChan)
			s.StopChan = nil
			s.pool = nil
			s.submitMu.Unlock()
		}()
	}
	s.FilesLock.Lock()
	defer s.FilesLock.Unlock()
	var failures []error
	for _, f := range s.ordered {
		if err := f.closeAndReport(); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Status implements starter.Service interface.
func (s *writerService) Status() (string, error) {
	s.submitMu.RLock()
	defer s.submitMu.RUnlock()
	if s.Running.Load() {
		pending, capacity := len(s.LogChannel), cap(s.LogChannel)
		if s.pool != nil {
			pending, capacity = s.pool.pending(), s.pool.capacity
		}
		return fmt.Sprintf("queue: %d/%d, workers: %d, dropped: %d", pending, capacity, s.count, s.Dropped.Load()), nil
	}
	return "stopped", nil
}
func (s *writerService) writerRunner(index int) {
	q := s.LogChannel
	tick := time.NewTicker(s.interval)
	defer tick.Stop()
	defer s.flushWriters(index)
	if s.pool != nil {
		var batch [64]logPayload
		for {
			select {
			case <-s.pool.lanes[index].ready:
				n, done := s.pool.take(index, batch[:])
				for i := range n {
					s.processLog(batch[i])
					batch[i] = logPayload{}
				}
				if done {
					return
				}
			case <-tick.C:
				s.flushWriters(index)
			}
		}
	}
	for {
		select {
		case p, ok := <-q:
			if !ok {
				return
			}
			s.processLog(p)
			for range min(100, len(q)) {
				s.processLog(<-q)
			}
		case <-tick.C:
			s.flushWriters(index)
		}
	}
}

func (s *writerService) processLog(payload logPayload) {
	// 精准路由：根据包裹信息决定写入目标
	if payload.writer != nil {
		payload.writer.Log(payload.entry, payload.buf)
		putEntry(payload.entry)
	} else if payload.file != nil {
		payload.file.Write(time.Now(), payload.buf)
	} else {
		// 默认回退到控制台打印
		fmt.Println(Viewable(string(payload.buf)))
	}
}

func (s *writerService) flushWriters(index int) {
	// Non-file sinks retain serial Run/Log semantics.
	if index == 0 {
		for _, w := range s.Writers.Load().([]Writer) {
			w.Run()
		}
	}
	// Destinations are append-only. Snapshot the slice, never hold the
	// registry lock across compression or disk I/O.
	s.FilesLock.RLock()
	files := s.ordered
	s.FilesLock.RUnlock()
	for i := index; i < len(files); i += s.count {
		files[i].Run()
	}
}
