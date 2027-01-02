## collector/v1.5.27

## v1.5.28

GOWORK=off · go test -v ./... · go test -bench=. ./... -benchtime=100ms · PASS

BenchmarkLogFieldFilter-16 · 42.97 ns/op

API review via go doc -all and exported declarations (getExports unavailable).


- GOWORK=off 下使用已发布的 log v1.5.27，go mod verify、go vet ./...、go test -v ./...、go test -bench=. ./... 通过。
- 覆盖归档传输、断点续传、范围过滤、按日索引、拓扑和实时订阅。BenchmarkLogFieldFilter 为 37.10 ns/op，0 allocs/op。
- getExports 不可用，使用 go doc -all 和导出源码交叉核对。
