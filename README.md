# @go/log

## v1.5.28

最低要求 Go 1.25.0。golang.org/x/sys v0.47.0, golang.org/x/crypto v0.55.0.


采集器拆分后，基础模块保留控制台渲染、归档查询和命令接口，不再依赖 shell 或 Bleve。仅采集器使用 Bleve。

使用采集功能的项目执行 `go get github.com/api-go/log@v1.5.27 github.com/api-go/log/collector@v1.5.27`，原 import 路径不变。只写日志或查询本地文件无需安装采集器。

`collector.Client.LatestTopology(ctx, apps)` 一次读取指定来源应用最近五分钟的调用拓扑，应用范围不能为空。与 `StreamTopology` 共用快照，重启后窗口不完整时检查 `Partial`。旧采集器按请求中的时间范围查询归档。

`collector.Client.CallTopology` 和 `StreamTopology` 通过 `CallEdge.Canceled` 单独统计取消。取消计入请求速率，不改变成功数、失败数或最后一次有效调用的健康状态。旧日志中的 `context canceled` 也能识别。旧快照仅保留取消结果时，健康状态为未知。

> **Maintainer Statement:** 本项目完全由 AI 维护。任何改动均遵循代码质量与性能的最佳实践。

## 🎯 设计哲学

`@go/log` 旨在提供高性能、零摩擦的异步日志系统。其核心目标是：

*   **极致高性能**：采用 **Meta-Driven Positional Array (元数据驱动定长数组)** 架构。日志以单行 JSON 数组 (`[...]`) 形式落盘，消除 Key 冗余与装箱开销，性能提升数倍。
*   **架构解耦**：元数据外置于 `.log.meta.json`。日志包仅负责高速序列化，可视化由外部工具或 `Viewable` 接口根据元数据动态渲染。
*   **零摩擦入口**：自动识别环境上下文（应用名、IP等），无需手动构建。
*   **语义脱敏**：内置敏感信息（如手机号、密钥）的自动脱敏。
*   **高度可扩展**：支持多种写入渠道（文件切分、Elasticsearch批量传输）。

## 📦 安装

```bash
go get github.com/api-go/log
```

## 💡 快速开始

```go
import "github.com/api-go/log"

// 默认 logger (通过 log.json 或环境变量配置)
func main() {
	// 应用内置预设；log.json/log.yml、env 配置和环境变量仍可覆盖
	log.SetDefaultConfig(log.Config{
		File:     "logs/app.log",
		SplitTag: ".2006-01-02",
	})

	// 在微服务场景下动态设置应用名称
	log.SetDefaultName("my-microservice")

	log.Info("服务启动", "port", 8080)
	log.Error("数据库连接失败", "db", "mysql")

	// 创建带 traceId 的新 logger 实例
	logger := log.New("trace-xyz-123")
}
```

## ⚙️ 配置 (Configuration)

本包深度集成 `@go/config`，支持多种灵活的配置方式，优先级从高到低：

1.  **环境变量** (最高优先级)
2.  **环境特定文件** (`env.json` / `env.yml`，需增加层级 `log:`)
3.  **基础配置文件** (`log.json` / `log.yml`)

### 1. 配置文件 (`log.json`)

在项目根目录创建 `log.json` 或 `log.yml`：

```json
{
  "name": "my-cool-app",
  "level": "info",
  "file": "logs/app.log",
  "splitTag": ".2006-01-02",
  "sensitive": "phone,password,secret,token,accessToken,authorization"
}
```

### 2. 环境变量 (最高优先级)

任何配置都可以通过环境变量覆盖，变量名规则为 `LOG_` + `字段名`。

```bash
# 覆盖日志级别和输出文件
export LOG_LEVEL=debug
export LOG_FILE=console

```

### 配置项说明

*   `name`: 应用名称 (默认通过 `debug.ReadBuildInfo()` 或 `os.Args[0]` 自动识别)。
*   `level`: 日志级别 (`debug`, `info`, `warning`, `error`)。
*   `file`: 输出目标。
    *   `console`: 直接输出到控制台（默认）。
    *   `path/to/file.log`: 输出到指定文件。
    *   `es://...` 或 `ess://...`: 输出到 Elasticsearch。
*   `splitTag`: 文件切分格式，仅当 `file` 为文件路径时有效。
    *   语法遵循 Go 标准的 `time.Format` 布局，如 `".2006-01-02"` (按天切分)，`".2006-01-02-15"` (按小时切分)。
*   `truncations`: 堆栈信息截断前缀（多个以逗号分隔，默认截断 `github.com/`, `golang.org/`, `/apigo.cc/`）。
*   `sensitive`: 需要自动脱敏的字段名（多个以逗号分隔，不区分大小写，并忽略 `_`、`-`），默认处理 `phone,password,secret,token,accessToken,authorization`。该规则递归应用于嵌套对象和数组，例如 `accessToken`、`ACCESS_TOKEN` 与 `access-token` 等价。

文件输出默认实时分块压缩，产生 `file[.split].gz` 与同名去除 `.gz` 后缀的 `.dict`。两者必须一起复制、归档和删除；每份文件的独立有界字典在重复字符串第二次出现时建立引用。字典携带身份校验和创建时的日志模型元数据。使用本包工具读取，不支持 zcat。设置 `NoCompress: true`（配置键 `noCompress`）保留原有明文 JSONL 输出及文件名。

默认每累计 64 KiB 原始日志或每 200ms 刷新一次（单条写入默认最多 16 MiB），启动前/停止后同步写入。字典更新先同步落盘再追加引用它的压缩块；日志刷新不等于 fsync。重启修复不完整尾块，完整块校验失败则报错。单个文件只允许一个进程写入。动态注册日志类型应在首次写入文件前完成；模型布局变化请换新文件。

```sh
logv logs/app.log.20261112.gz
logv -json logs/app.log.20261112.gz
cat logs/app.log.20261112.gz | logv -dict logs/app.log.20261112.dict
server log                          # 当前配置文件，-tail 100 -f
server log -tail 100 | grep timeout
server log -cat logs/app.log.20261112.gz
```

应用可调用 `RunCommand(ctx, "log", args, stdin, stdout)`；`logv` 无文件名时格式化 stdin。参数采用单横线且可出现在文件名前后。`-tail N`、`-head N`、`-cat` 互斥；显式范围默认读完退出，添加 `-f` 跟随；`-json` 输出对象 JSON，`-raw` 输出还原后的原始 JSONL，`-color` 显式启用颜色。默认输出无 ANSI，可接原生 grep/awk。无文件的 log 命令按配置日期跨分割跟随。索引在块头中，tail 跳过历史块的解压，首次定位仍需扫描块头。

### 查询 API

- `QueryOptions`：Head、Tail、Follow、JSON、Raw、Color。
- `LogPath(Config, time.Time) (string, error)`：解析当前物理日志路径。
- `DefaultConfig() Config`：当前默认 logger 的有效配置。
- `Query(context.Context, Config, io.Writer, QueryOptions) error`：读取配置日志，支持跨日期跟随。
- `QueryFile(context.Context, string, io.Writer, QueryOptions) error`：读取指定压缩文件与自动匹配的字典，兼容历史明文。
- `FormatStream(context.Context, io.Reader, io.Writer, QueryOptions) error`：格式化明文 stdin。
- `FormatArchiveStream(context.Context, io.Reader, io.Writer, string, QueryOptions) error`：使用显式字典读取压缩 stdin。
- `RunCommand(context.Context, string, []string, io.Reader, io.Writer) error`：无进程退出、无全局 flags、无应用服务启动的 log/logv 命令入口。
- `FileWriter.Err() error`：最近一次文件输出错误；WriterService.Stop 汇总文件错误并关闭文件。

## 🛠 API 指南

### API 索引

- 配置与实例：`Config`, `Logger`, `DefaultLogger`, `NewLogger`, `New`, `SetDefaultConfig`, `SetDefaultName`；实例支持 `SetName`, `SetLevel`, `CheckLevel`, `GetTraceId`, `New`。
- 记录与填充：`Debug`, `Info`, `Warning`, `Error`, `As`；实例另支持 `Log`, `FillBase`, `FillDebug`, `FillInfo`, `FillWarning`, `FillError`, `GetCallStacks`。
- 日志模型：`LogEntry`, `BaseLog`, `DebugLog`, `InfoLog`, `WarningLog`, `ErrorLog`；模型支持 `Reset`，基础模型提供 `IsLogEntry`, `GetBaseLog`。`LevelType` 对应 `DEBUG`, `INFO`, `WARNING`, `ERROR`, `CLOSE`；`LogType*`、`LogEnv*` 与 `LogDefaultSensitive` 为类型、环境变量及默认脱敏常量。
- 模型与元数据：`RegisterType`, `GetEntry`, `WithEntry`, `PoolManager`, `MetaField`, `GetMeta`, `LoadMeta`, `SetMetaFilePath`, `Marshal`。
- 查看与转换：`Viewable`, `ToJSON`。
- 写入扩展：`Writer`（`Log`, `Run`）, `RegisterWriterMaker`, `ConsoleWriter`（`Log`, `Run`）, `FileWriter`（`Write`, `Run`, `Close`）。文件 Writer 由 `NewLogger` 配置和共享，不应复制。
- 生命周期：`WriterService.Start`, `WriterService.Stop`, `WriterService.Status`, `GetDroppedLogs`。异步队列过载时可能丢弃日志，计数可查询。
- 标准日志接入：`Logger.RedirectStdLog`, `AddStdLogFilter`, `SetStdLogOutput`。

### 核心功能

1.  **应用默认配置**
    * `SetDefaultConfig(Config)` —— 设置应用内置预设，然后加载配置文件与环境变量覆盖；最终有效配置未变化时复用当前默认 logger。

2.  **分级记录**
    * `Debug`, `Info`, `Warning`, `Error` —— 标准日志方法，支持 `message` + 变长 `extra` 参数。

3.  **摩擦消除 (`As`)**
    * `As(v, err)` —— 仿照 `cast.As`，忽略错误并返回零值，但会自动将错误记录到日志中。支持全局调用 (`log.As`) 或实例调用 (`logger.As`)。
    * **优势**: 在类型转换或快速赋值场景下，无需繁琐的 `if err != nil` 判断，同时确保异常被记录。

4.  **通用记录 (`Log`)**
    * `Log(LogEntry)` —— 记录自定义结构的日志。

5.  **独立可视化工具 (`logv`)**
    *   **安装**: `go install github.com/api-go/log/logv@latest`
    *   **使用**: `tail -f app.log | logv` 或 `tail -f app.log | logv -json`。
    *   `logv` 从当前目录加载 `.log.meta.json`；基础 Meta 会与应用已有业务 Meta 合并，不会覆盖业务日志类型。
    *   单条日志读取最大支持 30 MiB；超过限制时会返回非零退出码并报告读取错误。

### 自定义日志扩展 (规范)

为保证高性能与内存安全，扩展自定义日志类型必须遵循以下规范：

1.  **定义结构体**
    *   必须嵌入 `log.BaseLog` (或其子类，如 `log.ErrorLog`)。
    *   **索引 (`pos`) 规范**:
        *   `0`-`6` 由 `BaseLog`。
        *   业务字段从 `6` 开始紧凑递增编号 (`pos:6`, `pos:7`, ...)，如果删除了某个字段请留空 pos 以实现向前兼容。
		*   如果继承自 `ErrorLog` 等，则业务字段应从 `7` 开始（查询父类最大值 + 1）。
        *   `Extra` 固定使用 `pos:1000`，`CallStacks` 固定使用 `pos:1001` (它们会被自动平移到数组末尾)。

2.  **实现 `Reset()` 方法 (强制)**
    *   **必须**重写 `Reset()` 方法以初始化/清空数据避免对象池复用时产生脏数据。
    *   `Reset()` 方法中必须首先调用父级的 `Reset()` (如 `l.BaseLog.Reset()`)。
    *   **安全保障**: 若未重写 `Reset`，`RegisterType` 将在启动时 **Panic**，以防止对象池复用时产生脏数据。
	*   **建议**: map / slice 类型建第一次初始化一个容量，之后使用 clear() 方法清空数据避免内存重复分配。

3.  **注册模型**
    *   在 `init()` 中调用 `log.RegisterType("my-type", MyLog{})` 完成注册。

#### 示例: `DBErrorLog`

```go
package main

import "github.com/api-go/log"

// 1. 定义结构体 (字段从 pos:6 开始)
type DBErrorLog struct {
	log.ErrorLog // 嵌入 ErrorLog，自动获得 Error 和 CallStacks 字段
	DB       string  `log:"pos:7,color:blue"`
	SQL      string  `log:"pos:8"`
	Args     []any   `log:"pos:9"`
	UsedTime float32 `log:"pos:10,color:cyan"`
}

// 2. 实现 Reset() 方法 (强制)
func (l *DBErrorLog) Reset() {
	l.ErrorLog.Reset() // 必须先调用父级 Reset
	l.DB = ""
	l.SQL = ""
	if l.Args == nil {
		l.Args = make([]any, 0, 10)
	} else {
		clear(l.Args) // 清空内容
		l.Args = l.Args[:0] // 清空长度
	}
	l.UsedTime = 0
}

// 3. 注册
func init() {
	log.RegisterType("dbError", &DBErrorLog{})
}

// 4. 使用示例
func LogDBError(logger *log.Logger, db, sql string, args []any, err error, usedTime float32) {
	entry := log.GetEntry[DBErrorLog]()

	// 自动填充基础字段和 ErrorLog 字段
	logger.FillError(&entry.ErrorLog, err.Error())
	
	// 填充自定义字段
	entry.DB = db
	entry.SQL = sql
	entry.Args = append(entry.Args, args...)
	entry.UsedTime = usedTime

	logger.Log(entry)
}
```


## 🧪 验证状态
测试全部通过，异步写入与性能达标。

详见：[TEST.md](./TEST.md)

### 实时压缩日志（v1.5.19）

正式依赖已按顺序发布，go.mod 不保留本地开发 replace。文件日志默认采用 `.gz` + 同文件级 `.dict`，两份文件须一起管理；通过 logv 或内置 log/logv 读取，NoCompress=true 可保留明文。

字典与候选字符串分别限制为 8 MiB，最多 16384 条；超过限制时保留原始字符串。follow 在新分割文件出现后排空旧文件，再从新文件第一条开始，初始 tail 限制只应用一次。历史明文/标准输入继续使用当前 .log.meta.json，压缩文件使用字典内的历史模型快照。


### Release v1.5.19 — 2026-11-12

Released GitHub dependencies; no local development replacements. Full tests and benchmarks validated with GOWORK=off.


Default human-readable log/logv output preserves ANSI colors; JSON/raw output remains structured. Existing archives retain field indices while matching fields use current presentation metadata.


## v1.5.20 — 2026-11-13

Human-readable output is always colored; -json emits ANSI-free JSONL for collection (-raw remains unformatted JSONL). `./server log -tail -f -json` means the latest 100 records followed by new records; use -tail 0 is unsupported. Compression applies only to configured file output, not console or other writers.

v1.5.21: dependency alignment with safe v1.5.6 / crypto v1.5.11. Development uses explicit local replacements; remove before release. Public API unchanged.

Release v1.5.21: verified with published dependencies and GOWORK=off; all temporary replacements have been removed. Earlier development-validation notes describe historical local checks.

## 压缩归档采集

`github.com/api-go/log/collector` 提供 HTTP 发送器和接收 handler。发送原有 gzip 块和各归档的字典增量，接收端持久化后推进游标。监控按分钟保存警告与错误计数和记录，可用整分钟周期查询。写入和查询使用不同的 Bearer Token。

### 调用拓扑 SSE

`collector.Client.StreamTopology(ctx, apps)` 订阅指定应用的调用拓扑。首次连接和重连返回当前快照，后续在快照变化时发送 `topology` 事件。采集器重启后的首个五分钟窗口标为部分统计。

### 共享队列与过载处理

```yaml
log:
  workers: 0  # 自动选择，最多 4 个
  queueSize: 10000
  overflow: drop
  flushInterval: 200ms
  flushSize: 65536
  maxLineSize: 16777216
```

WriterService 启动时读取全局配置。QueueSize 的单位为条，FlushSize 和 MaxLineSize 的单位为字节。两个字节上限最高为 30 MiB，写入超过 16 MiB 的单条记录前须先升级读取端。NewLogger 不创建队列或后台任务，忽略实例上的容量、刷新及单条限制。服务未启动时文件同步写入。

```go
events := log.NewLogger(log.Config{File: "logs/events", Overflow: "block"})
events.AddSensitive("customerKey")
events.Info("update", "data", record)
```

- Overflow 留空继承全局策略。drop 满时立即丢弃并累计到 log.GetDroppedLogs()。block 满时等待入队，可能增加业务延迟，不保证故障时持久化。同一 worker 上的慢文件会使其他文件等待。自定义 Writer 不得递归向阻塞队列写入。
- 每个 Logger 可通过 AddSensitive 追加字段，已派生的 Trace Logger 同步生效。log.AddSensitive 用于默认 Logger。仅影响后续序列化，替换 Logger 后需重新注册。请传入结构化对象，字符串由调用方脱敏。自定义 Writer 应使用脱敏后的 data，原始 entry 仅在回调期间有效。

### 多文件并发写入

- `workers` 仅由 WriterService 启动时读取。默认 0 表示取 4、GOMAXPROCS、queueSize 三者的最小值。可指定 1–256，实际数量不会超过 queueSize。设为 1 使用单协程通道。
- 所有 worker 共用 queueSize 个排队位置，空位可由任一文件使用。正在处理的批次、每个文件的压缩缓冲和字典单独占用内存。容量耗尽时仍会影响所有文件。
- 文件按首次注册顺序轮流分配给 worker。相同目标和轮转配置复用写入器，按成功入队顺序写入。并发请求的开始时间不决定入队顺序，不承诺跨文件全局顺序。同一文件请使用一致的格式、路径和轮转配置。自定义 Writer 和控制台由第一个 worker 串行处理。
- Worker 各自刷新所负责的文件。Stop 等待全部队列排空后关闭文件。通过 `WriterService.Status()` 查看排队条数、全局容量、worker 数和累计丢弃量。旧的 LogChannel 字段只在单 worker 下有效。

v1.5.26 起，使用 WriterService.Status 查看共享队列状态。
