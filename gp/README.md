# DeepSeek 余额监控（Go 单进程版）

这是一个轻量级的 DeepSeek 余额查询页面：

- 单个 Go 可执行文件持续运行
- 前端页面直接嵌入二进制，无 Node.js
- 不使用 Python、Gunicorn、APScheduler、SQLite
- 页面保存 DeepSeek API Key
- 定时调用 `GET /user/balance`
- 记录账号总余额、充值余额和赠送余额
- 根据相邻余额差估算每日消耗和最近 24 小时消耗
- Docker 多阶段构建：构建阶段编译，运行阶段只放可执行文件、配置和 CA 证书

## 数据保存方式

运行数据保存在 `/app/data`：

| 文件 | 作用 |
|---|---|
| `state.json` | 查询间隔、启停状态、加密后的 API Key、最近查询状态 |
| `history.jsonl` | 每次余额查询快照，每行一条 JSON |
| `secret.key` | AES-GCM 加密密钥 |

`state.json` 中不会保存明文 API Key。`secret.key` 与 `state.json` 需要一起备份。该加密主要防止误传或直接查看配置文件，不能替代宿主机和 Docker 数据卷本身的访问控制。

## 目录结构

```text
.
├── main.go
├── signal_unix.go
├── signal_windows.go
├── main_test.go
├── web/index.html
├── config.json
├── Dockerfile
├── docker-compose.yml
├── Makefile
└── go.mod
```

## Docker 部署

### 1. 修改配置

编辑 `config.json`：

```json
{
  "listen": "0.0.0.0:8787",
  "timezone": "Asia/Shanghai",
  "deepseek_base_url": "https://api.deepseek.com",
  "request_timeout_seconds": 20,
  "default_interval_minutes": 60,
  "history_retention_days": 400,
  "app_username": "admin",
  "app_password": "请修改为强密码"
}
```

`app_password` 留空时不启用登录保护。部署到服务器时应设置密码，或者只允许通过可信内网访问。

### 2. 构建并启动

```bash
docker compose up -d --build
```

Dockerfile 会先在 `golang:1.23-alpine` 中编译静态可执行文件，再复制到 `scratch` 最小运行镜像。最终镜像不包含 shell、Python、包管理器或数据库。

### 3. 打开页面

```text
http://127.0.0.1:8787
```

`docker-compose.yml` 默认只映射到宿主机 `127.0.0.1`。需要通过公网访问时，建议使用 Nginx 或 Caddy 反向代理并启用 HTTPS。

### 4. 查看运行状态

```bash
docker compose ps
docker compose logs -f
curl http://127.0.0.1:8787/healthz
```

### 5. 修改配置后重启

`config.json` 以只读文件挂载到容器，修改后不需要重新构建镜像：

```bash
docker compose restart
```

## Docker 内部结构

运行容器中主要只有：

```text
/app/deepseek-monitor
/app/config/config.json
/app/data/
/etc/ssl/certs/ca-certificates.crt
```

容器仅运行一个进程：

```text
/app/deepseek-monitor -config /app/config/config.json -data /app/data
```

并配置：

```yaml
restart: unless-stopped
```

因此宿主机或 Docker 重启后，服务会自动恢复运行。

## 本机直接编译

```bash
go test ./...
go build -trimpath -ldflags="-s -w" -o deepseek-monitor .
./deepseek-monitor -config ./config.json -data ./data
```

Linux 静态编译：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o deepseek-monitor-linux-amd64 .
```

ARM64 服务器：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w" -o deepseek-monitor-linux-arm64 .
```

当前静态 Linux amd64 二进制约 6 MB；Docker 会根据构建平台自动生成对应架构的可执行文件。

## 配置项

| 配置项 | 默认值 | 说明 |
|---|---:|---|
| `listen` | `0.0.0.0:8787` | HTTP 监听地址 |
| `timezone` | `Asia/Shanghai` | 每日消耗统计时区 |
| `deepseek_base_url` | `https://api.deepseek.com` | DeepSeek API 地址 |
| `request_timeout_seconds` | `20` | DeepSeek 请求超时 |
| `default_interval_minutes` | `60` | 第一次启动时的默认查询间隔 |
| `history_retention_days` | `400` | 历史记录保留天数 |
| `app_username` | `admin` | HTTP Basic Auth 用户名 |
| `app_password` | 空 | 留空表示不启用登录验证 |

配置也可以由环境变量覆盖：

```text
LISTEN_ADDR
APP_TIMEZONE
DEEPSEEK_BASE_URL
REQUEST_TIMEOUT_SECONDS
DEFAULT_INTERVAL_MINUTES
HISTORY_RETENTION_DAYS
APP_USERNAME
APP_PASSWORD
```

## 统计口径

DeepSeek 余额接口返回的是账号级余额，而不是单个 API Key 的独立余额。同一账号下多个 Key 查询到的是同一份余额。

页面按相邻快照计算：

- 后一次余额低于前一次：差值计入预计消耗
- 后一次余额高于前一次：差值计入余额回升
- 充值、赠金、退款、赠金到期、人工调账都会影响余额变化

因此页面适合做余额趋势和每日消耗估算，不等同于 DeepSeek 官方逐请求账单。

## 数据卷

Compose 使用命名卷：

```yaml
deepseek-monitor-data:/app/data
```

停止容器不会删除数据：

```bash
docker compose down
```

只有明确执行以下命令才会删除数据卷：

```bash
docker compose down -v
```

## Nginx 反向代理示例

```nginx
server {
    listen 443 ssl http2;
    server_name balance.example.com;

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```
