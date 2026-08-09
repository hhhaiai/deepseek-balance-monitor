# DeepSeek 额度监控

一个本地/服务器可部署的余额监控页面：

- 在页面填写并保存 DeepSeek API Key
- 定时调用官方 `GET /user/balance`
- 记录总余额、赠送余额、充值余额
- 按余额下降估算每日消耗和最近 24 小时消耗
- 识别并单列余额回升（充值、赠金或人工调账）
- SQLite 本地持久化
- API Key 使用 Fernet 加密保存，浏览器不回显完整 Key
- 可选登录密码保护

## 重要说明

DeepSeek 官方余额接口返回的是**账号总余额**，不是单个 Key 的独立余额。若同一账号创建了多个 API Key，它们查询到的是同一份余额。

页面中的“每日消耗”通过相邻余额快照的下降值估算：

- 余额下降：计入预计消耗
- 余额上升：单独计入充值/余额回升
- 赠金到期或人工调账也可能造成余额变化，因此该数据不等同于 DeepSeek 官方账单明细

## Docker 启动（推荐）

```bash
cd deepseek-balance-monitor
```

先修改 `docker-compose.yml` 中的：

```yaml
APP_PASSWORD: change-this-password
```

然后启动：

```bash
docker compose up -d --build
```

浏览器打开：

```text
http://127.0.0.1:8787
```

默认只监听本机。如果部署到服务器，建议通过 Nginx 反向代理，并启用 HTTPS。

## 直接使用 Python 启动

```bash
cd deepseek-balance-monitor
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt

export APP_PASSWORD='请设置一个强密码'
export APP_TIMEZONE='Asia/Shanghai'
python app.py
```

打开：

```text
http://127.0.0.1:8787
```

## 数据文件

运行后会在 `data/` 下生成：

- `deepseek_balance.db`：配置和余额快照
- `fernet.key`：API Key 加密密钥
- `flask.secret`：登录会话密钥

请同时备份数据库和 `fernet.key`。如果丢失 `fernet.key`，已保存的 API Key 将无法解密。

## 环境变量

| 变量 | 默认值 | 说明 |
|---|---:|---|
| `APP_TIMEZONE` | `Asia/Shanghai` | 每日统计时区 |
| `APP_PASSWORD` | 空 | 设置后启用登录密码 |
| `DEEPSEEK_BASE_URL` | `https://api.deepseek.com` | DeepSeek API 地址 |
| `HOST` | `127.0.0.1` | Python 直启监听地址 |
| `PORT` | `8787` | 服务端口 |
| `REQUEST_TIMEOUT` | `20` | 请求超时秒数 |
| `SESSION_COOKIE_SECURE` | `false` | HTTPS 部署时设为 `true` |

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

使用 HTTPS 时，将容器环境变量设置为：

```yaml
SESSION_COOKIE_SECURE: "true"
```

## 生产部署注意

Gunicorn 必须保持 **1 个 worker**，否则每个 worker 都会启动一套定时任务，造成重复采样。当前 Dockerfile 已固定为 1 worker，并使用 4 threads 处理请求。
