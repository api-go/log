package log

import (
	"fmt"
	"io"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/file"
	"github.com/api-go/id"
)

var (
	stdLogFilters     []func(string) bool
	stdLogFiltersLock sync.RWMutex
)

// AddStdLogFilter 注册一个标准库日志过滤器。
// 如果返回 true，则该条日志将被静默丢弃。
func AddStdLogFilter(f func(string) bool) {
	stdLogFiltersLock.Lock()
	defer stdLogFiltersLock.Unlock()
	stdLogFilters = append(stdLogFilters, f)
}

// logRedirectWriter 捕获标准 log 包的输出并转发到 structured logger
type logRedirectWriter struct {
	logger *Logger
}

func (w *logRedirectWriter) Write(p []byte) (n int, err error) {
	msg := strings.TrimSpace(string(p))
	if msg == "" {
		return len(p), nil
	}

	stdLogFiltersLock.RLock()
	filters := stdLogFilters
	stdLogFiltersLock.RUnlock()

	for _, f := range filters {
		if f(msg) {
			return len(p), nil
		}
	}

	w.logger.Info(msg)
	return len(p), nil
}

// RedirectStdLog 将标准 log 包的输出重定向到当前 Logger。
// 注意：这会全局修改标准 log 包的配置。
func (logger *Logger) RedirectStdLog() {
	log.SetOutput(&logRedirectWriter{logger: logger})
	log.SetFlags(0) // 禁用标准 log 的时间前缀，由我们的 logger 统一处理
}

// SetStdLogOutput 仅设置输出目标而不修改 Flags
func SetStdLogOutput(w io.Writer) {
	log.SetOutput(w)
}

type Logger struct {
	config      *Config
	level       LevelType
	file        *FileWriter
	writer      Writer
	truncations []string
	keys        *atomic.Pointer[[]string]
	traceId     string
}

var (
	writerMakers = make(map[string]func(*Config) Writer)
)

func RegisterWriterMaker(name string, f func(*Config) Writer) {
	writerMakers[name] = f
}

func normalizeConfig(conf Config) Config {
	if conf.Level == "" {
		conf.Level = "info"
	}
	if conf.Truncations == "" {
		conf.Truncations = "github.com/, golang.org/, /apigo.cc/"
	}
	if conf.Sensitive == "" {
		conf.Sensitive = LogDefaultSensitive
	}

	if conf.Name == "" {
		conf.Name = getDefaultName()
	}
	return conf
}

// AddSensitive extends the field set for this logger and all its trace copies.
func (logger *Logger) AddSensitive(fields ...string) {
	for {
		prev := logger.keys.Load()
		next := slices.Clone(*prev)
		for _, v := range fields {
			k := fixField(strings.TrimSpace(v))
			if k != "" && !slices.Contains(next, k) {
				next = append(next, k)
			}
		}
		if len(next) == len(*prev) || logger.keys.CompareAndSwap(prev, &next) {
			return
		}
	}
}
func AddSensitive(fields ...string) { DefaultLogger.AddSensitive(fields...) }

// NewLogger reuses the process-wide writer and its file destinations.
func NewLogger(conf Config) *Logger {
	service := WriterService
	conf = normalizeConfig(conf)
	logger := Logger{keys: new(atomic.Pointer[[]string]), truncations: cast.Split(conf.Truncations, ","), traceId: id.Get10Bytes14MPerSecond()}
	logger.keys.Store(new([]string))
	logger.AddSensitive(cast.Split(conf.Sensitive, ",")...)
	switch strings.ToLower(conf.Level) {
	case "debug":
		logger.level = DEBUG
	case "warning":
		logger.level = WARNING
	case "error":
		logger.level = ERROR
	default:
		logger.level = INFO
	}

	if conf.File != "" && conf.File != "console" {
		if strings.Contains(conf.File, "://") {
			writerName := strings.SplitN(conf.File, "://", 2)[0]
			if m, ok := writerMakers[writerName]; ok {
				if w := m(&conf); w != nil {
					logger.writer = w

					service.WriterLock.Lock()
					cur := service.Writers.Load().([]Writer)
					newW := append(cur, w)
					service.Writers.Store(newW)
					service.WriterLock.Unlock()
				}
			}
		} else {
			file.EnsureParentDir(conf.File)
			service.FilesLock.Lock()
			key := fmt.Sprintf("%s\x00%s\x00%t", conf.File, conf.SplitTag, conf.NoCompress)
			logger.file = service.Files[key]
			if logger.file == nil {
				// Keep original registry keys, but share the queue and handle for
				// relative/absolute names and the optional compressed suffix.
				path, err := filepath.Abs(conf.File)
				if err != nil {
					path = filepath.Clean(conf.File)
				}
				if conf.SplitTag == "" && !conf.NoCompress && !strings.HasSuffix(path, ".gz") {
					path += ".gz"
				}
				target := fmt.Sprintf("%s\x00%s\x00%t", path, conf.SplitTag, conf.NoCompress)
				logger.file = service.destinations[target]
				if logger.file == nil {
					logger.file = &FileWriter{slot: len(service.ordered), fileName: conf.File, splitTag: conf.SplitTag, noCompress: conf.NoCompress}
					service.destinations[target] = logger.file
					service.ordered = append(service.ordered, logger.file)
				}
				service.Files[key] = logger.file
			}
			service.FilesLock.Unlock()
		}
	}
	logger.config = &conf
	return &logger
}

func (logger *Logger) Log(entry LogEntry) {
	logger.asyncWrite(entry)
}

func (logger *Logger) asyncWrite(entry LogEntry) {
	var buf []byte
	keys := *logger.keys.Load()
	if _, ok := logger.writer.(*esWriter); ok {
		buf, _ = marshalObject(entry, keys)
	} else {
		buf = Marshal(entry, keys)
	}
	payload := logPayload{buf: buf, writer: logger.writer, file: logger.file}
	if _, es := logger.writer.(*esWriter); logger.writer != nil && !es {
		payload.entry = entry
	} else {
		putEntry(entry)
	}
	WriterService.submit(payload, logger.config.Overflow)
}

func (logger *Logger) FillBase(base *BaseLog, logType string) {
	if base == nil {
		return
	}

	base.LogName = logger.config.Name
	if logType != "" {
		base.LogType = logType
	}
	base.LogTime = time.Now().UnixNano()
	base.TraceId = logger.traceId
	if dockerImageTag != "" {
		base.Image = dockerImageName + ":" + dockerImageTag
	} else {
		base.Image = dockerImageName
	}
	if serverIp != "" {
		base.Server = serverName + ":" + serverIp
	} else {
		base.Server = serverName
	}
}

func (logger *Logger) FillDebug(entry *DebugLog, message string) {
	logger.FillBase(&entry.BaseLog, LogTypeDebug)
	entry.Debug = message
}

func (logger *Logger) FillInfo(entry *InfoLog, message string) {
	logger.FillBase(&entry.BaseLog, LogTypeInfo)
	entry.Info = message
}

func (logger *Logger) FillWarning(entry *WarningLog, message string) {
	logger.FillBase(&entry.BaseLog, LogTypeWarning)
	entry.Warning = message
}

func (logger *Logger) FillError(entry *ErrorLog, message string) {
	logger.FillBase(&entry.BaseLog, LogTypeError)
	entry.Error = message
	entry.CallStacks = getCallStacks(logger.truncations)
}

func (logger *Logger) GetCallStacks() []string {
	return getCallStacks(logger.truncations)
}

func (logger *Logger) Debug(message string, extra ...any) {
	if logger.CheckLevel(DEBUG) {
		entry := GetEntry[DebugLog]()
		logger.FillDebug(entry, message)
		if len(extra) > 0 {
			cast.FillMap(&entry.Extra, extra)
		}
		logger.Log(entry)
	}
}

func (logger *Logger) Info(message string, extra ...any) {
	if logger.CheckLevel(INFO) {
		entry := GetEntry[InfoLog]()
		logger.FillInfo(entry, message)
		if len(extra) > 0 {
			cast.FillMap(&entry.Extra, extra)
		}
		logger.Log(entry)
	}
}

func (logger *Logger) Warning(message string, extra ...any) {
	if logger.CheckLevel(WARNING) {
		entry := GetEntry[WarningLog]()
		logger.FillWarning(entry, message)
		if len(extra) > 0 {
			cast.FillMap(&entry.Extra, extra)
		}
		logger.Log(entry)
	}
}

func (logger *Logger) Error(message string, extra ...any) {
	if logger.CheckLevel(ERROR) {
		entry := GetEntry[ErrorLog]()
		logger.FillError(entry, message)
		if len(extra) > 0 {
			cast.FillMap(&entry.Extra, extra)
			// Merge extra callStacks into the structured CallStacks field
			if stacks, ok := entry.Extra["callStacks"]; ok {
				if s, ok := stacks.([]string); ok && len(s) > 0 {
					entry.CallStacks = append(s, entry.CallStacks...)
				}
				delete(entry.Extra, "callStacks")
			}
		}
		logger.Log(entry)
	}
}

func (logger *Logger) SetName(name string) {
	conf := *logger.config
	conf.Name = name
	logger.config = &conf
}

func (logger *Logger) SetLevel(level LevelType) {
	logger.level = level
}

func (logger *Logger) New(traceId string) *Logger {
	newLogger := *logger
	newLogger.traceId = traceId
	return &newLogger
}

func (logger *Logger) GetTraceId() string {
	return logger.traceId
}

// As 仿照 cast.As，忽略错误并返回零值，但会将错误记录到日志中 (消除摩擦)
func (logger *Logger) As(v any, err error) any {
	if err != nil {
		logger.Error(err.Error())
	}
	return v
}

func (logger *Logger) CheckLevel(logLevel LevelType) bool {
	settedLevel := logger.level
	if settedLevel == 0 {
		settedLevel = INFO
	}
	return logLevel >= settedLevel
}
