# magcraw — 磁链抓取面板

单二进制 Go 服务 + 原生前端：从一个磁力索引站抓取**文件名、大小、磁力链接**，内置「只留 mp4 / 单种子 >100MB / 去广告」筛选，并对外提供带 **CORS + API Key + 限流**的 HTTP 接口，可直接给其他网站调用。

- 默认串行请求，每次随机等待 **3–5 秒**。上游返回限流信息时会延长等待，点停止可立即取消等待或在途请求。
- 热榜查询只取一次热榜页。完整抓取按关键词、详情页 ID 和磁链去重，遇到明显广告或不超过 100 MB 的条目会提前跳过。
- 页面通过 SSE 显示进度和倒计时。刷新浏览器或断线重连可恢复当前任务结果，手机上可直接逐条复制。
- 只依赖 Go 标准库，前端通过 `//go:embed` 打进同一个二进制。

> 升级提醒：如果已设置 `CI_API_KEY`，浏览器打开面板时请使用用户名 **magcraw**，密码为该密钥。原来直接使用 `/api/job`、`/api/items` 等页面接口的程序也要带密钥。仅 `GET /healthz` 对外提供无数据的存活探测。公网访问请使用 HTTPS。

---

## 1. 快速开始（Linux）

需要 Go 1.22+。下列 Linux 构建命令使用 `CGO_ENABLED=0` 生成静态二进制。

### 方式一：一键部署到 systemd（推荐）

```bash
git clone https://github.com/nathanxiangang-web/magcraw.git
cd magcraw
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o magcraw .
export CI_API_KEY="$(openssl rand -hex 24)"
sudo --preserve-env=CI_API_KEY ./install.sh
```

首次安装将二进制放在 `/opt/magcraw/magcraw`，使用独立的 `magcraw` 服务账号，将任务快照写入 `/opt/magcraw/data`。脚本会把传入的 `CI_*` 配置写到仅 root 可读的 `/etc/magcraw.env`，并启用、启动服务。请妥善保管上面生成的密钥。通过 sudo 传递环境变量需要本机 sudo 策略允许。

```bash
# 首次安装可改目录和端口，也可直接指定已编译的二进制
sudo --preserve-env=CI_API_KEY PORT=9000 PREFIX=/srv/magcraw ./install.sh ./magcraw-linux-amd64
```

升级时先重新构建，再用同一 `PREFIX` 执行安装脚本。脚本会保留已有 unit 和配置文件，替换二进制并重启服务。升级前请先结束运行中的任务。旧版 unit 继续使用原账号，脚本会增加加载配置的 drop-in。若曾将密钥直接写进 unit，请将其移到 `/etc/magcraw.env`，删除 unit 中的明文，并执行 `systemctl daemon-reload` 后重启。

日常运维：

```bash
systemctl status magcraw          # 状态
journalctl -u magcraw -f          # 日志
sudo systemctl restart magcraw    # 重启（改过 unit 先 daemon-reload）
sudo systemctl stop magcraw       # 停止
```

### 方式二：不用 systemd，脚本后台运行

```bash
CGO_ENABLED=0 go build -o magcraw .
export CI_API_KEY="$(openssl rand -hex 24)"
./start.sh      # 后台启动，PID 写 magcraw.pid、日志写 magcraw.log，使用 curl 检查 /healthz
./stop.sh       # 停止
```

### 方式三：Docker

```bash
docker build -t magcraw .
export CI_API_KEY="$(openssl rand -hex 24)"
docker run -d --name magcraw -p 8900:8900 \
  -e CI_API_KEY \
  -v magcraw-data:/app/data \
  magcraw
```

镜像为多阶段构建（最终层 alpine + 非 root 用户），`/app/data` 建议挂卷持久化任务快照。

### 方式四：前台直接跑

```bash
CGO_ENABLED=0 go build -o magcraw .
export CI_API_KEY="$(openssl rand -hex 24)"
PORT=8900 ./magcraw
```

### 端口与监听

默认监听 `:8900`（即 `0.0.0.0:8900`）：本机 `http://127.0.0.1:8900`，局域网/公网 `http://<服务器IP>:8900`。改端口：

```bash
PORT=9000 ./magcraw        # systemd 安装时可在 /etc/magcraw.env 中设置 PORT=9000
```

> `web/` 目录必须存在（`//go:embed web/index.html` 等三条指令），克隆后直接 `go build` 即可。

---

## 2. 页面使用

1. 关键词可用换行或逗号分隔。去除首尾空白后，相同关键词只查一次。留空时默认取前 10 个热榜词，可选 1–50 个。
2. `limit` 是**整个任务**的合格结果上限（1–24），多个关键词共享该上限。相同详情页成功读取后不再请求。相同 BTIH 只展示第一条，缺少 BTIH 时按完整磁链去重。
3. 点「开始抓取」后，页面显示当前阶段、关键词、已抓条数和下一次请求的倒计时。可随时停止，已获取结果仍可复制和导出。页面刷新或重连时自动恢复服务进程中当前任务的结果。
4. 导出支持 JSON 与带 UTF-8 BOM 的 CSV。CSV 会在可能被表格软件解释为公式的字段前加单引号，JSON 保留原值。

**耗时估算**取决于请求次数。一个关键词搜到两条合格结果且无需重试时，访问一次列表页和两次详情页，默认共等待 9–15 秒，另加网络传输和解析时间。使用热榜模式再加一次热榜请求。只取关键词的 `/api/v1/hot` 在正常响应下只访问一次热榜页。

---

## 3. 过滤规则

只保留**同时满足**以下三条的条目，其余不入表格、不入导出：

| 规则 | 判定方式 |
|---|---|
| 只要 `.mp4` | 详情页文件列表中存在以 `.mp4` 结尾的文件；无法解析文件列表时要求列表页文件名也以 `.mp4` 结尾，忽略大小写 |
| 单种子 > 100MB | 若列表明确显示不超过阈值则提前跳过，其他条目按详情页大小判断，缺失时回退列表页大小。无法解析则剔除。100 MB 按 100 × 1024² 字节计算 |
| 剔除广告 | 标题/文件名命中推广域名（`xxx.xyz`、`xxx.com` 等）或话术（手机搜、加群、发布页、最新地址、永久域名、官网、福利、扫码、下载…）即剔除 |

站点把邮箱混淆成的 `[email protected]` 占位**不算广告**，展示前会被清掉，否则会误杀正常种子。

阈值位置：`crawler.go` 中的 `minSeedBytes = 100 << 20`；mp4 判定在 `filterSeed()`；广告词表在 `adWords`。

---

## 4. 配置（环境变量）

| 变量 | 默认 | 作用 |
|---|---|---|
| `PORT` | `8900` | 监听端口 |
| `CI_BASE` | `https://cilisousuo.co` | 上游站点基址 |
| `CI_PROXY` | 空 | 上游代理，例如 `socks5://127.0.0.1:11080`；能直连时留空 |
| `CI_DELAY_MIN` | `3` | 每次上游请求前最短随机等待秒数，支持小数，至少 1 秒 |
| `CI_DELAY_MAX` | `5` | 最长随机等待秒数，不能小于最短等待。设成同一值表示固定间隔 |
| `CI_API_KEY` | 空 | 设置后面板与 API 均需认证。程序可用 `X-API-Key` 或 `Authorization: Bearer`，面板也支持用户名为 `magcraw` 的 HTTP Basic。留空会允许匿名访问 |
| `CI_CORS_ORIGINS` | `*` | 允许的来源，逗号分隔；设置后只回显白名单内的 Origin |
| `CI_RATE_LIMIT` | `60` | 页面数据接口和 v1 共用的每 IP 每分钟配额，`0` 关闭。客户端 IP 按连接对端识别，经过反向代理的客户端可能共用配额 |

上游网络错误、HTTP 408、429 和 5xx 最多重试一次。429 和 503 会遵守 `Retry-After` 指定的秒数或 HTTP 日期，429 缺少有效等待时间时默认退避 30 秒。退避时间可以超过 `CI_DELAY_MAX`，停止任务不会清除退避期限。其他 4xx 不重试。上游单页超过 4 MiB 时报告错误。

systemd 安装后可用 `sudoedit /etc/magcraw.env` 修改配置，每行一个 `名称=值`，保存后执行 `sudo systemctl restart magcraw`。前台临时修改可运行

```bash
CI_DELAY_MIN=3 CI_DELAY_MAX=5 CI_RATE_LIMIT=30 ./magcraw
```

Windows（兼容保留，当前窗口有效）：

```bat
set PORT=8900
set CI_API_KEY=换成你自己的随机串
magnet-crawler.exe
```

---

## 5. HTTP 接口

### 5.1 页面接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/healthz` | 匿名存活探测，返回 204，无任务或环境信息 |
| GET | `/`、`/app.js`、`/styles.css` | 内嵌前端资源 |
| POST | `/api/job` | `{"keywords":["abf-399"],"hot":0,"limit":2,"detail":true}` → `201 {"job_id":"..."}`；已有任务在跑 → `409 job_running` |
| POST | `/api/job/{id}/stop` | 立即取消当前等待或请求，保留部分结果 |
| GET | `/api/events` | SSE 事件包括 `status` / `delay` / `item` / `done`，重连时有结果会补发 `snapshot`，20 秒心跳 |
| GET | `/api/items` | 最近一次任务的结果 |
| GET | `/api/export?format=json\|csv` | 附件下载（CSV 表头 `keyword,title,filename,list_size,size,date,btih,magnet`，UTF-8 BOM） |

### 5.2 对外接口 `/api/v1`（给其他网站调用）

已开 CORS（预检 `OPTIONS` 返回 `204`），机器可读描述：`GET /api/v1/openapi.json`。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/health` | 返回 `ok`、`job_running`、`auth_required` |
| POST | `/api/v1/jobs` | 异步建任务 → `202` 返回 `job_id`、`poll_url`、`results_url`；已有任务在跑 → `409` |
| GET | `/api/v1/jobs/{id}` | 轮询状态：`state/stage/keyword/done/total/count/note/created_at`；任务保留最近 20 个 |
| GET | `/api/v1/jobs/{id}/results` | 结果数组；id 不存在或过期 → `404 job_not_found` |
| GET | `/api/v1/jobs/{id}/events` | 只推送该任务的 SSE 事件，终态发送 `done` 后关闭。已结束任务返回最终状态和 `done` |
| POST | `/api/v1/jobs/{id}/stop` | 停止指定任务，返回 `stopped`。已结束返回 false，未知 ID 返回 404 |
| GET | `/api/v1/search?q=&limit=&wait=` | **同步**抓取：`limit ≤ 5`，`wait ≤ 120s`（默认 45），超时 `504` 且带已抓部分 |
| GET | `/api/v1/hot?n=10&wait=45` | 仅取热榜关键词（`keywords` 字段），不再请求每个词的列表页 |

异步任务的 `detail` 默认为 true。仅取热榜关键词时可提交 `{"hot":10,"limit":1,"detail":false}`，轮询状态中的 `hot_keywords` 即为结果。显式关键词与 `detail:false` 组合原本只能返回空结果，现在返回 `400 bad_detail`。提交 JSON 限 1 MiB，不能追加第二个 JSON 值。

同步接口超时返回 `504`，任务在后台继续，可用返回的 `job_id` 查询或停止。SSE 断线后通过 `/results` 补齐历史结果。使用浏览器 EventSource 时请在收到 `done` 后调用 `close()`，避免自动重连。配置密钥后，第三方 SSE 调用需使用支持自定义请求头的客户端。

结果条目示例

```json
{
  "keyword": "abf-399",
  "page": "m7Ru",
  "title": "ABF-399",
  "filename": "ABF-399/ABF-399.mp4",
  "list_size": "4.8GB",
  "size": "4.8GB",
  "date": "2026-11-12",
  "btih": "365ffe38326c21d24f9e36b089afd844bb817f78",
  "magnet": "magnet:?xt=urn:btih:365ffe...&dn=..."
}
```

#### 示例：curl 同步查询

```bash
curl -s "http://127.0.0.1:8900/api/v1/search?q=snos-422&limit=1&wait=90" \
  -H "X-API-Key: $CI_API_KEY"
```

#### 示例：服务端 JavaScript 异步轮询

```js
const base = "http://127.0.0.1:8900";
const headers = { "Content-Type": "application/json", "X-API-Key": process.env.CI_API_KEY };

const { job_id } = await fetch(`${base}/api/v1/jobs`, {
  method: "POST",
  headers,
  body: JSON.stringify({ keywords: ["snos-422"], limit: 2, detail: true }),
}).then((r) => r.json());

let st;
do {
  await new Promise((r) => setTimeout(r, 3000));
  st = await fetch(`${base}/api/v1/jobs/${job_id}`, { headers }).then((r) => r.json());
} while (st.state === "running");

const { items } = await fetch(`${base}/api/v1/jobs/${job_id}/results`, { headers })
  .then((r) => r.json());
console.log(items.map((i) => [i.filename, i.size, i.magnet]));
```

#### 错误码

| HTTP | `error` | 含义 |
|---|---|---|
| 400 | `bad_request` / `no_keywords` / `bad_limit` / `bad_hot` / `bad_detail` | 请求体或参数不合法 |
| 401 | `unauthorized` | 未带或带错 API Key |
| 403 | `bad_origin` | 页面写请求的 Origin 与 Host 不匹配 |
| 404 | `job_not_found` | 任务 id 不存在或超出最近 20 个 |
| 409 | `job_running` | 已有任务在跑（body 里带当前 `job_id`） |
| 429 | `rate_limited` | 超过每 IP 每分钟配额 |
| 502 | `upstream_error` | 同步任务上游请求或解析失败，查看 `note` |
| 504 | `timeout` | 同步接口等待超时，body 里带已抓部分或已取到的关键词 |

---

## 6. 部署

### 6.1 Linux（默认路径）

见 §1 的方式一 / 方式二。要点：

- 新装 unit 默认使用独立的 `magcraw` 账号和 `ProtectSystem=strict`，在安装目录中仅允许写入 `data/`。
- 任务结束后以临时文件加重命名的方式保存结果快照。只取热榜词的任务不生成空快照。进程仅保留最近 20 个任务供接口查询，重启后不会从磁盘恢复历史，磁盘文件请按需归档。
- 单个实例只执行一个任务。多实例之间不共享限速、退避或去重状态，建议使用一个实例。

### 6.2 反向代理 + HTTPS（给外部网站调用）

```nginx
server {
    listen 443 ssl http2;
    server_name crawler.example.com;

    location / {
        proxy_buffering off;
        proxy_http_version 1.1;
        proxy_pass http://127.0.0.1:8900;
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    }

    location /api/v1/ {
        proxy_pass http://127.0.0.1:8900;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;        # SSE 与长轮询必须关闭缓冲
        proxy_read_timeout 130s;    # 同步接口 wait 上限 120s
    }
}
```

外露前**务必**：`CI_API_KEY` 设为随机串（`openssl rand -hex 24`）、`CI_CORS_ORIGINS` 只放自己的站点、`CI_RATE_LIMIT` 收紧。没有 key 的服务等于把出口公开给别人刷。

### 6.3 Windows（可选，兼容保留）

```bat
cd magnet-crawler
start.bat            :: 或直接双击 magnet-crawler.exe
stop.bat
```

Windows 产物名为 `magnet-crawler.exe`（`go build -o magnet-crawler.exe .`）；开机自启把 `start.bat` 的快捷方式放进 `shell:startup`。

---

## 7. 常见问题

| 现象 | 原因与处理 |
|---|---|
| 打不开 8900 | 服务没起来：`systemctl status magcraw`、`journalctl -u magcraw -n 50`；查端口 `ss -ltnp \| grep 8900` |
| 抓取一直 `no magnet` / 全被过滤 | 该关键词确实没有合格条目；看进度区 `note` 的具体原因（`ad` / `at or below 100MB` / `no mp4`） |
| `string` 层面的连接被重置（Linux 上跑） | 目标站对部分地区链路会 `Recv failure`；用 `CI_PROXY=socks5://...` 指定可用出口，或在能直连的机器上跑 |
| 任务跑到一半 `409 job_running` | 单任务串行是刻意设计；等当前任务结束再提交 |
| 同步接口 `504 timeout` | 根据实际请求次数和限流等待时间，改走 `POST /api/v1/jobs` + 轮询，或把 `wait` 调大 |
| 想放宽过滤 | 改 `minSeedBytes`（阈值）或 `filterSeed()`（扩展名/规则），重新 `go build` |

---

## 8. 目录结构

```
magcraw/                       # 仓库根即项目根
├── main.go                    路由、SSE、导出、静态资源嵌入
├── crawler.go                 抓取引擎、解析、随机限速、过滤规则
├── api_v1.go                  对外 API：CORS / API Key / 限流 / 任务历史 / OpenAPI
├── Makefile                   构建、测试、静态检查和基准测试
├── *_test.go                  本地模拟站点、API 回归和基准测试
├── go.mod
├── web/
│   ├── index.html             页面结构（语义化 id）
│   ├── app.js                 EventSource 消费事件、表格渲染、复制与导出
│   └── styles.css             --cs-* 设计令牌 + cs- BEM 组件
├── install.sh                 Linux 一键部署（systemd，装到 /opt/magcraw）
├── start.sh / stop.sh         无 systemd 时的后台启停（PID + 健康检查）
├── Dockerfile / .dockerignore 多阶段构建镜像（非 root 运行）
├── start.bat / stop.bat / run-service.bat   Windows 可选
├── data/                      运行时产物（每次任务一个 job-<ts>.json，已 gitignore）
└── README.md / CHANGELOG.md
```

---

## 9. 本地验证和版本约定

测试只访问本地模拟站点，无需配置代理或真实上游。安装 Go 后可直接执行 `go test ./...`。使用 Make 时支持以下命令。

```bash
make build    # 静态二进制
make test     # 标准库单元及接口测试
make check    # go vet、竞态检测、覆盖率、ShellCheck、Bash 和 Node.js 语法检查
make bench    # 运行三轮热榜解析和限流基准测试
```

`make check` 需要支持竞态检测的 Go 环境、C 编译器、Bash、ShellCheck 和 Node.js。构建与运行服务不依赖这些额外工具。


- 版本遵循[语义化版本](https://semver.org/lang/zh-CN/)，变更见 [CHANGELOG.md](CHANGELOG.md)；
- 提交信息用 Conventional Commits 前缀：`feat:` 新功能、`fix:` 修复、`refactor:` 重构、`docs:` 文档、`chore:` 杂项；
- 发布时打 tag：`git tag v1.0.0 && git push --tags`；
- 二进制与 `data/` 不入库，见 `.gitignore`。

---

## 10. 合规与免责

本工具仅对**第三方公开页面**做字段提取（文件名、大小、磁力链接），本身不包含下载、存储或分发内容的功能。抓取到的磁力链接所属资源的版权与合法性由使用者自行判断并承担相应责任；请遵守目标站点的 `robots.txt` 与当地法律法规，按站点要求设置请求间隔，默认 3–5 秒。不要用于高频批量采集。

许可：未指定（作者保留权利），如需开源授权请补充 LICENSE 文件。