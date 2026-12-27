# cf-dns（手机 Linux 邮件域名 DDNS）

复用 `cf-dns-local` 的 Go 工具，在手机 Linux 上通过 Docker Compose 运行 Cloudflare DDNS，自动维护邮件域名的动态解析：

- `mail.hdtvsite.com` `A`：`content=auto`，每 300 秒探测手机 PPPoE 公网 IPv4 并同步到 Cloudflare；`proxied=false`（Cloudflare 代理不支持 SMTP 25 端口）。
- 只管理邮件相关记录，**不要**把 Windows 上托管的 `hdtvsite.com` / `www` / `host` / `ai` 放进这里的 `config.json`：Windows 和手机公网 IP 不同（`125.80.81.42` vs `125.80.81.56`），两边同时改同一批记录会互相覆盖。

## 邮件相关 DNS 记录

| 记录 | 类型 | 值 | 说明 |
|---|---|---|---|
| `mail.hdtvsite.com` | A | 手机 PPPoE 公网 IPv4（自动） | DDNS 维护，DNS only |
| `hdtvsite.com` | MX | `mail.hdtvsite.com`，优先级 10 | 收信指向手机 |
| `hdtvsite.com` | TXT | `v=spf1 include:mxsspf.sendpulse.com +a +mx ~all` | 已存在，保留 |
| `sign._domainkey.hdtvsite.com` | TXT | SendPulse DKIM 公钥 | 已存在，保留 |
| `_dmarc.hdtvsite.com` | TXT | `v=DMARC1; p=none;` | 已存在，保留 |

手机当前 IPv6 出口不可用，因此暂不添加 `AAAA` 记录。

## 构建与部署

在手机先建目录，然后在 Windows 开发机（已安装 Go）上交叉编译 Linux arm64 二进制并上传：

```bash
mkdir -p /opt/cf-dns/state
```

```powershell
cd cf-dns
.\build.ps1
scp ddns root@172.16.42.1:/opt/cf-dns/ddns
```

在手机 `/opt/cf-dns` 准备其余文件：

```bash
cd /opt/cf-dns
# 复制本目录的 docker-compose.yml、Dockerfile、config.json
# 创建 .env（参考 .env.example，填入 CF_API_TOKEN / CF_ZONE_ID）
chmod 600 .env
chmod +x ddns

docker compose build
docker compose run --rm cf-ddns validate
docker compose run --rm cf-ddns once -dry-run
docker compose run --rm cf-ddns once
docker compose up -d
docker compose logs --tail=50
```

状态文件写入 `state/state.json`。`docker compose restart`、`docker compose up -d` 会保持服务常驻。
