# CiliHub 配套搜索服务

此分支来自带有定时采集支持的部署版本，供 CiliHub 使用。通用磁力搜索项目保留在 [main 分支](https://github.com/nathanxiangang-web/magcraw/tree/main)。

```sh
docker pull ghcr.io/nathanxiangang-web/magcraw:cilihub-0.5.0
```

只在内部网络运行。配置 `MAGCRAW_INTERACTIVE=1` 和 `CI_API_KEY_FILE`，密钥文件由运行环境只读挂载。无需映射公网端口，不接入网盘和采集队列。参见[手动搜索和增量结果](./INTERACTIVE.md)。
