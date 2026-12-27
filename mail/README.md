# OpenSMTPD + Dovecot 邮件系统（SendPulse 中转）

在手机 Linux 上通过 Docker Compose 运行的轻量个人邮件系统：

- 公网收信：`OpenSMTPD:25` → LMTP → `Dovecot` → Maildir
- 客户端提交：`OpenSMTPD:587`（STARTTLS + SMTP AUTH）→ SendPulse SMTP 中转（587/TLS）
- 读信：`Dovecot:993` IMAPS、`995` POP3S
- 用户与密码：`adduser.sh` 写入 Dovecot passdb 与 OpenSMTPD 提交认证表（SHA512-Crypt）

## 目录

```text
mail/
  docker-compose.yml
  .env.example
  setup.sh         # 根据 .env 生成配置/自签证书
  adduser.sh       # 添加或修改邮箱用户
  env.sh           # .env 读取函数
  opensmtpd/       # 镜像 Dockerfile
  dovecot/         # 镜像 Dockerfile
```

运行后在宿主目录生成（不入库）：

```text
.env                       # 你的配置与 SendPulse 密码（注意权限）
config/opensmtpd/*         # smtpd.conf 及表文件
config/dovecot/*           # dovecot.conf 与 users
certs/mail.crt mail.key    # 自签证书或替换为可信证书
data/vmail/                # 邮件数据（Maildir）
```

## 部署

在手机（或部署机）上：

```bash
cd /opt/mail
cp .env.example .env
nano .env                  # 填写域名、主机名、SendPulse SMTP 用户名/密码
chmod 600 .env
./setup.sh
docker compose up -d --build
./adduser.sh you@example.com   # 交互输入邮箱密码
```

## SendPulse 设置

1. 在 SendPulse 后台添加并验证发件域名（或至少验证发件邮箱）。
2. 按 SendPulse 提示在域名 DNS 配置它给出的 SPF、DKIM 和验证记录；建议再加 DMARC：
   `_dmarc.example.com TXT "v=DMARC1; p=quarantine; rua=mailto:postmaster@example.com"`
3. SMTP 参数（默认已写入 `.env.example`）：
   - Host: `smtp-pulse.com`
   - Port: `587`（STARTTLS）
   - Username: 已验证的发件邮箱
   - Password: SendPulse 后台生成的 SMTP 密码（不是登录密码）
4. 外发时收件方看到的是 SendPulse 的 IP/PTR，本地服务器不需要配置 PTR；发件人地址需属于 SendPulse 已验证域名。

## 收信 DNS

| 记录 | 值 |
|---|---|
| `MX example.com` | `mail.example.com`（优先级 10） |
| `A mail.example.com` | 手机当前公网 IPv4（`../cf-dns` DDNS 自动维护，DNS only） |
| `AAAA mail.example.com` | 手机的稳定公网 IPv6（可选，若有且出站可用） |

公网只放行 25（收信）；587/993/995 走防火墙 `DOCKER-USER` 仅允许内网/USB，不暴露公网。

自签证书按 `MAIL_HOSTNAME` 生成；修改域名后重新运行 `setup.sh` 会自动检测不匹配并重建证书。

## 证书

首次运行 `setup.sh` 会生成自签名证书。客户端会提示不受信任；正式使用建议用 acme.sh DNS-01 等方式申请可信证书，然后覆盖：

```text
certs/mail.crt  # fullchain 证书
certs/mail.key  # 私钥
```

并重启容器：`docker compose restart opensmtpd dovecot`。

## 测试

```bash
docker compose ps
docker compose logs -f opensmtpd dovecot
ss -lntp | grep -E ':(25|587|993|995)\b'
```

本地提交/收发测试（把 `you@example.com` 和密码换成实际值）：

```bash
swaks --server 127.0.0.1 --port 587 --tls --auth LOGIN \
  --auth-user you@example.com --auth-password '你的密码' \
  --from you@example.com --to you@example.com --header "Subject: test" --body "hello"
```

再用 IMAP 客户端连接 `mail.example.com:993`（SSL/TLS）验证收到邮件。

## 备份

需要保留：

- `.env`、`config/`、`certs/`
- `data/vmail/`（邮件本体）
- 可选：`docker volume inspect mail_smtpd_spool` 对应队列卷
