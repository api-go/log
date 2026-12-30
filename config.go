package log

import (
	"errors"

	"github.com/api-go/config"
)

// Config 日志配置
type Config struct {
	NoCompress             bool // Keep legacy plaintext file output instead of gzip + dictionary.
	Name                   string
	Level                  string
	File                   string
	SplitTag               string
	Truncations            string
	Sensitive              string
	Workers                int    // Zero uses min(4, GOMAXPROCS). Never exceeds QueueSize.
	QueueSize              int    // Shared WriterService capacity.
	Overflow               string // Per-logger drop or block. Empty inherits the service setting.
	FlushInterval          config.Duration
	FlushSize, MaxLineSize int
}

type LevelType int

const (
	DEBUG   LevelType = 1
	INFO    LevelType = 2
	WARNING LevelType = 3
	ERROR   LevelType = 4
	CLOSE   LevelType = 5
)

// MaxLineBytes is the reader ceiling. The default write limit remains 16 MiB.
const MaxLineBytes = 30 << 20

func (c Config) validateWriter() error {
	if c.Workers < 0 || c.Workers > 256 {
		return errors.New("log workers must be between 0 and 256")
	}
	if c.QueueSize < 0 || c.FlushInterval < 0 || c.FlushSize < 0 || c.FlushSize > MaxLineBytes || c.MaxLineSize < 0 || c.MaxLineSize > MaxLineBytes {
		return errors.New("invalid log queue, flush or line limit")
	}
	if c.Overflow != "" && c.Overflow != "block" && c.Overflow != "drop" {
		return errors.New("log overflow must be drop or block")
	}
	return nil
}
