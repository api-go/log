## v1.5.27 模块拆分验证

## v1.5.28

GOWORK=off · go test -v ./... · go test -bench=. ./... -benchtime=100ms · PASS

BenchmarkLoggerInfo-16 · 1530 ns/op

API review via go doc -all and exported declarations (getExports unavailable).


- GOWORK=off 下 go test -v ./...、go test -bench=. ./... 和 go vet ./... 通过。BenchmarkArchiveWrite 为 7878 ns/op，2826 B/op。异步压测触发队列丢弃提示，吞吐量不代表持久化速度。
- getExports 不可用，以 go doc -all 和导出源码交叉核对，查询与渲染签名保持兼容。

- 在包含两个模块的工作区，从 log 目录运行 `go test -count=1 -v ./... ./collector/...` 和 `go vet ./... ./collector/...`。根模块的 `./...` 不包含嵌套模块。
- TestQueryPresentation 覆盖纯文本去色、彩色源码位置、Windows 回退及 Raw 原样输出。
- `GOWORK=off go list -deps ./...` 和根模块 go.mod 均不应包含 github.com/api-go/shell 或 github.com/blevesearch。

## v1.5.26 验证

- go mod verify、go vet、go test -count=1 -v ./...、go test -bench=. ./...、go test -race ./... 通过。8 文件、4 worker 为 984.8 ns/op。导出工具不可用，使用 GOWORK=off go doc -all 与导出源码交叉核对。

- TestSharedWriter、TestOverflowPolicies 验证共享队列、运行时脱敏、两种全局默认值及相反的 Logger 覆盖。TestLineOptions 验证全局单条上限、超限错误以及 17 MiB 回读。TestStructuredSinkMask 核对远端结构化脱敏。
- TestWorkerOrder 验证 1、2、4、8 个 worker 下，同一文件不同 Logger、Trace 副本与 .gz 文件别名的入队顺序。TestWorkerIsolation 检查不同 worker 能并发推进。TestWorkerGlobalCapacity 覆盖单个目标占满全部名额、超限计数及排空。TestWorkerRepeatedDrain 验证多次启停后的完整顺序。
- `go test -run '^$' -bench BenchmarkSharedFiles -benchmem .` 比较 1、8 个文件下不同 worker 数的并发写入和排空。

### 多文件对照实验

固定总容量 10000，32 个并发写入者，8 个压缩文件，每条消息 512 字节，另有结构化字段。每组使用独立进程，正反交替运行 7 轮取中位数。吞吐测试使用 block，每批 8000 条，计入启动、写入、停止及排空时间，8 文件测 10 批，单文件测 5 批。RSS 为写入阶段结束时进程峰值，包含运行时、日志内容、压缩器、文件字典等，不含之后的逐文件回读。服务启动分配为首次启动前后 Go 累计分配量之差。

| worker | 八文件 条/秒 | 单文件 条/秒 | 八文件峰值 RSS MiB | 启动分配 KiB |
|---:|---:|---:|---:|---:|
|1|293244|385570|41.73|632.9|
|2|391876|391548|48.42|705.7|
|4|471987|384984|55.27|707.0|
|8|483627|386347|64.30|709.6|

慢文件场景使用默认 drop，预热后仅在测试副本中额外持有首个文件的写锁 200 ms，先发送该文件的一条标记再并发发送 8000 条。每毫秒检查其他文件的大小变化，记录首个新增块可见时间。该实验测量调度阻塞，不代表底层磁盘发生全盘拥塞时的表现。每组均回读 8000 条。8 个 worker 时每文件独占一个 worker。

| worker | 同组正常文件 ms | 其他组正常文件 ms | 另测突发 32000 条实际回读中位数 |
|---:|---:|---:|---:|
|1|210.14|—|10000|
|2|214.61|15.40|12692|
|4|209.71|22.03|20736|
|8|—|28.06|32000|

单目标突发 8000 条时，各组均完整回读。队列满后 drop 仍可丢弃，表中数字受硬件和调度影响。4 个 worker 相比 1 个八文件吞吐提升约 61%，再加到 8 个仅提升约 2.5%，峰值 RSS 增加约 9 MiB。默认取 4、GOMAXPROCS、queueSize 的最小值。

## v1.5.25 发布验证（2026-12-28）

- 覆盖实时拓扑计数、部分窗口、来源过滤与空范围拒绝。BenchmarkLoggerInfo 为 1513 ns/op。
- 使用 GOWORK=off 运行全量测试、基准测试和 go vet。getExports 不可用，使用 go doc -all ./collector 与导出源码交叉核对。

## v1.5.24 发布验证（2026-12-28）

- 覆盖查询和 SSE 的取消计数、包装错误、旧日志与检查点恢复。
- GOWORK=off 下全量测试和基准测试通过。BenchmarkLoggerInfo 为 1540 ns/op。
- getExports 不可用，使用 GOWORK=off go doc -all ./collector 与导出源码交叉核对。

## v1.5.23 发布验证（2026-12-15）

- 验证归档提交后的 SSE 首次快照及成功、失败计数。独立模块全量测试及基准测试通过。
- Apple M3 Max 上 BenchmarkLoggerInfo 为 1282 ns/op。使用 `GOWORK=off go doc -all ./collector` 与源码核对 API。

## v1.5.17 验证（2026-10-08）

- `GOWORK=off go test -v ./...`、`GOWORK=off go test -bench=. ./...`、`GOWORK=off go test -race ./...` 均通过，使用已发布依赖。
- `TestFileRoutingLifecycle`：覆盖空与非空 SplitTag、父目录创建、启动前立即可读、40 个并发实例共享文件、停止排空、停止后同步写入、重启后写入及原文件名保持。
- 每条文件记录通过 `cast.UnmarshalJSON` 数组验证，并验证 `Viewable` 格式化和 `ToJSON` 对象转换；现有切分轮转与 1000 条并发文件写入测试通过。
- API 核对：当前 `ai` CLI 不支持 `tools/getExports`，改用 `GOWORK=off go doc -all` 与导出源码交叉核对，README 已补全 API。
- 文件追加继续使用现有 `os.OpenFile` 流式句柄：已发布 `go/file` 的 `Open` 仅只读、`Create` 会截断，不提供追加句柄；父目录创建和新测试读文件使用 `go/file`。

Benchmark（Apple M3 Max / arm64）：

```text
BenchmarkLoggerInfo                         1465 ns/op
BenchmarkLogger_RequestLog_Realistic         1075 ns/op    304 B/op    15 allocs/op
BenchmarkMarshalNestedSensitiveFields/disabled 697.0 ns/op 512 B/op    12 allocs/op
BenchmarkMarshalNestedSensitiveFields/normalized 1400 ns/op 696 B/op 21 allocs/op
```

异步并发基准会触发队列过载丢弃，其结果代表入队压力而非文件持久化吞吐。

# Test Results

## v1.5.16 验证
- 验证嵌套 map 与数组中的 `accessToken`、`ACCESS_TOKEN`、`access-token`、`Access_Token` 均按同一敏感字段脱敏。
- Apple M3 Max / arm64：嵌套对象不启用脱敏约 `0.70 µs/op, 512 B/op, 12 allocs/op`；接入 cast 单遍规范化脱敏约 `1.44 µs/op, 696 B/op, 21 allocs/op`。旧 cast 版本继续走安全兼容回退。
- `go test ./...` 全量通过。

## v1.5.15 验证
- 验证 `logv` 可完整处理 256 KiB 单行输入。
- 验证超过 16 MiB 的单行输入被有界拒绝，且错误包含明确的大小限制。
- 全量单元测试和基准测试均通过。

## v1.5.13 验证
- 验证 Meta 同步保留磁盘已有业务类型，并更新当前进程注册的同名类型。
- 验证本地 `logv` 格式化 `request` 日志时恢复时间、字段映射、隐藏规则和 ANSI 颜色。
- 验证 `logv` 运行后 `.log.meta.json` 仍保留 `api_call` 与 `request`。
- 全量单元测试、竞态测试和基准测试均通过。

## v1.5.10 验证
- 验证 split 文件 logger 在包初始化阶段安全创建，不依赖文件级 `init` 顺序。
- 验证文件 logger 自动创建父目录。
- 验证异步 writer 启动前的 split 日志同步写入目标文件。
- 验证代码默认配置保留未被配置文件覆盖的字段，并由配置文件覆盖已配置字段。
- 验证最终有效配置不变时 `SetDefaultConfig` 复用现有 logger。
- 全量单元测试、竞态测试和基准测试均通过。

### Benchmark（Apple M3 Max / arm64）

```text
BenchmarkLoggerInfo-16                       889536    1361 ns/op
BenchmarkLoggerAsyncConcurrent-16           4128828   286.5 ns/op
BenchmarkLogger_RequestLog_Realistic-16     1000000    1111 ns/op    975 B/op    27 allocs/op
```

## v1.5.9 验证
- 独立模块解析、全量测试与基准测试均通过。

## 单元测试报告

```text
=== RUN   TestLoggerCore_Initialization
--- PASS: TestLoggerCore_Initialization (0.00s)
=== RUN   TestLoggerCore_Concurrency
--- PASS: TestLoggerCore_Concurrency (0.00s)
=== RUN   TestMetaExtraction
--- PASS: TestMetaExtraction (0.00s)
=== RUN   TestWithEntry
--- PASS: TestWithEntry (0.00s)
=== RUN   TestLoggerReliability
--- PASS: TestLoggerReliability (0.01s)
=== RUN   TestToArrayBytes
    serializer_test.go:64: Raw log: ["test-app","mock_info_test",1620000000,"abc-123","Hello, World!",{"user_id":42}]
--- PASS: TestToArrayBytes (0.00s)
=== RUN   TestToArrayBytes_Desensitize
--- PASS: TestToArrayBytes_Desensitize (0.00s)
=== RUN   TestSplitTag
--- PASS: TestSplitTag (1.81s)
=== RUN   TestSensitiveDetailed
--- PASS: TestSensitiveDetailed (0.00s)
=== RUN   TestDeepDesensitization
--- PASS: TestDeepDesensitization (0.00s)
=== RUN   TestLogger
--- PASS: TestLogger (0.00s)
=== RUN   TestDesensitization
--- PASS: TestDesensitization (0.00s)
=== RUN   TestDBLog
--- PASS: TestDBLog (0.00s)
=== RUN   TestRequestLog
--- PASS: TestRequestLog (0.00s)
=== RUN   TestExtraLogs
--- PASS: TestExtraLogs (0.00s)
=== RUN   TestViewable
--- PASS: TestViewable (0.00s)
=== RUN   TestToJSON
--- PASS: TestToJSON (0.00s)
=== RUN   TestLoadMeta
--- PASS: TestLoadMeta (0.00s)
=== RUN   TestEnhancedViewable
--- PASS: TestEnhancedViewable (0.00s)
=== RUN   TestEnhancedToJSON
--- PASS: TestEnhancedToJSON (0.00s)
=== RUN   TestCallStacksViewable
--- PASS: TestCallStacksViewable (0.00s)
=== RUN   TestPrecisionViewable
--- PASS: TestPrecisionViewable (0.00s)
PASS
ok  	github.com/api-go/log	3.301s
```

## 核心指标验证
- **初始化安全性**: `TestLoggerCore_Initialization` 确保 Logger 实例配置正确加载。
- **高并发稳定性**: `TestLoggerCore_Concurrency` 验证了在多协程竞争环境下日志写入的线程安全。
- **元数据驱动验证**: `TestMetaExtraction` 与 `TestLoadMeta` 确保 `.log.meta.json` 协议的解析与应用。
- **序列化性能**: `TestToArrayBytes` 验证了 Positional Array 格式的正确性。
- **深度脱敏能力**: `TestDeepDesensitization` 闭环验证了对复杂嵌套结构的脱敏逻辑。
- **可靠性边界**: `TestLoggerReliability` 模拟了极高压力下的日志丢弃与缓冲策略。
- **文件切分**: `TestSplitTag` 实测了基于时间滚动的文件切分能力。
- **启动期文件写入**: `TestLoggerCore_SplitFileWritesBeforeWriterServiceStarts` 验证异步服务启动前日志直接写入 split 文件。
- **默认配置覆盖**: `TestLoadDefaultConfig` 与 `TestSetDefaultConfigKeepsLoggerWhenEffectiveConfigIsUnchanged` 验证代码预设、文件覆盖和无变化复用行为。

## GitHub migration validation (pending release)

Module paths and internal dependency versions are migrated. Development verification uses GOWORK=off and explicit sibling replacements; remove these replacements before release. See migration validation logs for actual results. Existing unrelated working changes are preserved and require separate review.

API inventory verification: `GOWORK=off go doc` succeeded; output retained in the migration validation directory. Source exports were preserved by the path migration.

## GitHub release verification

GOWORK=off go test -v ./... and go test -bench=. ./... passed using published GitHub dependencies, without local replacements. go mod verify passed.

## 实时压缩日志验证（2026-11-12，未发布）

- 压缩往返、嵌套脱敏、Unicode/转义、head/tail、重新打开追加、缺失/错配/损坏字典、不完整尾部恢复、follow 取消、压缩 stdin。
- 原有文件路由和生命周期测试显式验证 NoCompress 明文路径。
- API 使用 GOWORK=off go doc 与导出源码交叉核对（getExports 不在本仓库）。
- 开发验证使用 /tmp/apigo-validation-log.mod 显式替换本次 timer 修复；不依赖 go.work。

验证结果：完整测试与 race detector 通过；全量基准通过（benchtime=100ms）。同步压缩写入 BenchmarkArchiveWrite：9514 ns/op、3114 B/op、51 allocs/op（本机单次结果，不代表线上吞吐；异步路径另受队列容量约束）。

## 日志依赖联动 — 2026-11-12

开发验证使用 GOWORK=off 与 go.mod 的显式本地 replace；执行完整测试、全量基准（benchtime=100ms），API 用 go doc 与导出源码交叉核对。结果记录在 /tmp/apigo-log-integration-*.txt。

最终补充验证：跨秒分割后一次写入 130 条时不重复应用 tail=1；601 条并发字典增长与 follow；完整 race 测试和全量基准通过。

### 模拟日志体积（10000 条，非线上承诺）

独立 TraceID、重复 UA/请求头，完整还原 10000 条、丢弃 0。原始 3698890 B；同一 BestSpeed 下连续 gzip 127008 B、约 64 KiB 独立块 gzip 147006 B、字典压缩数据 135748 B + 字典 4859 B = 140607 B。分块对照未计其独立模型元数据文件。共享池对比独立块收益有限，不保证小于连续 gzip；本方案优先保留随机尾读与独立恢复。


## v1.5.19 发布验证 — 2026-11-12

GOWORK=off；正式 GitHub 依赖，无本地 replace。完整 go test -v ./... 与 go test -bench=. -benchtime=100ms ./... 通过；Service/Gateway 设置 GODEBUG=http2xconnect=1。API 核对使用 go doc . 与导出源码（getExports 工具不可用）。可选外部环境测试按原规则跳过。详细输出 /tmp/apigo-log-release-tests.txt 与 /tmp/apigo-log-release-bench.txt。


## 2026-11-13 彩色日志验收

DL 服务器固定 Go 镜像中 Gateway、Log 完整测试通过；旧归档命令输出含 ANSI 转义，管理入口 200，容器 healthy；用户验收通过。


## v1.5.20

GOWORK=off 正式依赖完整测试及基准通过，-tail -f -json 解析、取消和无 ANSI 输出验证通过。

## 依赖联动验证（2026-11-14，未发布）

GOWORK=off，显式替换 safe/crypto；test: 0, bench: 0。0 表示通过；非零或超时结果待定位，不能视为验收通过。

## 最终依赖图验证（2026-11-14，未发布）

显式本地 replace 覆盖本轮待发布依赖链；GOWORK=off go mod tidy、go test -v ./...、go test -bench=. -benchtime=1x ./...。基准按固定 1 次采样，避免排除计时的昂贵准备阶段反复校准。本轮结果：[('tidy', '0'), ('test', '0'), ('bench', '0')]。0 为通过，其他结果待定位。

固定一次采样的基准摘要（非稳定性能测量）：

```text
BenchmarkLoggerInfo-16                      	       1	     15542 ns/op
BenchmarkLoggerAsyncConcurrent-16           	       1	     53375 ns/op
BenchmarkMarshalNestedSensitiveFields/disabled-16         	       1	     24250 ns/op	    5776 B/op	      55 allocs/op
```

## v1.5.21 正式发布验证（2026-11-14）

GOWORK=off；移除全部 replace，使用已发布依赖。go mod tidy、go test -v ./...、go test -bench=. ./...、go mod verify 均通过。API 工具不可用，使用 go doc 与源码核对。

```text
BenchmarkLoggerInfo-16                      	  876226	      1500 ns/op
BenchmarkMarshalNestedSensitiveFields/disabled-16         	 1691953	       711.1 ns/op	     512 B/op	      12 allocs/op
BenchmarkMarshalNestedSensitiveFields/normalized-16       	  848270	      1475 ns/op	     696 B/op	      21 allocs/op
```

## v1.5.22 验证（2026-12-13）

- 使用正式依赖执行 `GOWORK=off go test -v ./...` 和 `GOWORK=off go test -bench=. ./...`。
- 覆盖归档重试、字典恢复、日志查询与 Tail、日索引、跨应用调用拓扑及其重启恢复。
- 使用 `go doc` 与导出源码核对 API。arm64 上 `BenchmarkArchiveWrite` 为 8448 ns/op，`BenchmarkLogger_RequestLog_Realistic` 为 1566 ns/op。
