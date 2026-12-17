# 手动搜索实例

从生产 `window25` 源码基线构建。使用 `MAGCRAW_INTERACTIVE=1` 单独启动，只接入 CiliHub 的私有搜索网络。配置 `CI_API_KEY_FILE`，不要设置自动采集环境变量或挂载原采集卷。默认端口 8900。手动搜索无需写入任务快照。

只有单关键词、开启详情、无热词、上限不超过 5 条的手动请求使用快速模式。首个请求可立即发出，后续请求串行，起始时间相隔至少 1.25 秒。403 或 429 时暂停，尊重更长的 Retry-After。单实例同时只运行一个任务。自动采集与批量请求沿用原节奏。

`GET /api/v1/jobs/{id}/results?after=2` 表示客户端已收到两项。新增结果、任务完成或等待满 4 秒后返回完整快照。省略参数仍立即返回。可选的 mp4_name 和 mp4_bytes 来自同一行文件清单。文件大小是页面显示值换算，不能据此判断实际种源或下载成功率。

构建使用 `CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o magcraw .`。运行 `go test ./...`、`go test -race -short ./...` 与 `go vet ./...`。完整测试保留采集器的原等待时间，使用本机测试服务器。
