# 日志采集器

## v1.5.28

最低要求 Go 1.25.0。golang.org/x/crypto v0.55.0, golang.org/x/sys v0.47.0.


使用 `go get github.com/api-go/log/collector@v1.5.28` 安装。导入路径不变，最低要求为 log v1.5.28，旧版根模块包含同名包。

- 用 Client.Run 跟随轮转文件，或用 Client.SendFile 发送单个归档。Server.ServeHTTP 负责接收和查询。用 WriteCredential 派生应用写入凭证，查询凭证单独配置。
- Client 提供 Events、Summary、Recent、RecentRange、RecentRangeField、RecentScoped 和 Tail。用 ValidRecentRange 和 ValidLogFieldFilter 校验条件。
- CallTopology 查询时间段，LatestTopology 和 StreamTopology 读取快照和订阅变化。指定来源应用范围，检查 Partial 判断窗口是否完整。
- 用 IndexPolicy.Valid 校验策略，NewDailyIndex 创建按日索引，调用 Run 并在退出时 Close。LocalDayRange 计算本地日期范围，Client.Rebuild 请求重建。
