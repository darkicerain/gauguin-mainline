#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=env.sh
. ./env.sh
load_env .env

if [ $# -lt 1 ]; then
  echo "用法: $0 <邮箱地址>   (也可只写 local-part，自动补 @${MAIL_DOMAIN:-example.com})"
  exit 1
fi

EMAIL="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
if [[ "$EMAIL" != *@* ]]; then
  EMAIL="${EMAIL}@${MAIL_DOMAIN:-example.com}"
fi
if ! [[ "$EMAIL" =~ ^[a-z0-9._%+-]+@[a-z0-9.-]+$ ]]; then
  echo "ERROR: 邮箱格式无效: $EMAIL" >&2
  exit 1
fi

if ! command -v openssl >/dev/null 2>&1; then
  echo "ERROR: 缺少 openssl，无法生成密码哈希" >&2
  exit 1
fi

PASSWORD="${MAIL_USER_PASSWORD:-}"
if [ -z "$PASSWORD" ]; then
  read -r -s -p "为 ${EMAIL} 设置密码: " PASSWORD; echo
  read -r -s -p "再次输入密码: " PASSWORD2; echo
  if [ "$PASSWORD" != "${PASSWORD2:-}" ]; then
    echo "ERROR: 两次输入的密码不一致" >&2
    exit 1
  fi
fi
if [ -z "$PASSWORD" ]; then
  echo "ERROR: 密码不能为空" >&2
  exit 1
fi

HASH="$(printf '%s' "$PASSWORD" | openssl passwd -6 -stdin)"
DOMAIN="${EMAIL#*@}"
LOCAL="${EMAIL%@*}"
MAIL_HOME="/var/vmail/${DOMAIN}/${LOCAL}"

mkdir -p "data/vmail/${DOMAIN}/${LOCAL}/Maildir/cur" \
         "data/vmail/${DOMAIN}/${LOCAL}/Maildir/new" \
         "data/vmail/${DOMAIN}/${LOCAL}/Maildir/tmp"
if [ "$(id -u)" = "0" ]; then
  chown -R 5000:5000 data/vmail
fi

mkdir -p config/dovecot config/opensmtpd
TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

for f in config/dovecot/users config/opensmtpd/submission_auth config/opensmtpd/senders config/opensmtpd/recipients; do
  [ -f "$f" ] || : > "$f"
done

awk -F: -v u="$EMAIL" '$1 != u' config/dovecot/users > "$TMPDIR/users"
printf '%s:{SHA512-CRYPT}%s:5000:5000::%s::\n' "$EMAIL" "$HASH" "$MAIL_HOME" >> "$TMPDIR/users"
mv "$TMPDIR/users" config/dovecot/users

awk -v u="$EMAIL" '$1 != u' config/opensmtpd/submission_auth > "$TMPDIR/auth"
printf '%s\t%s\n' "$EMAIL" "$HASH" >> "$TMPDIR/auth"
mv "$TMPDIR/auth" config/opensmtpd/submission_auth

awk -v u="$EMAIL" '$1 != u' config/opensmtpd/senders > "$TMPDIR/senders"
printf '%s\t%s\n' "$EMAIL" "$EMAIL" >> "$TMPDIR/senders"
mv "$TMPDIR/senders" config/opensmtpd/senders

awk -v u="$EMAIL" '$1 != u' config/opensmtpd/recipients > "$TMPDIR/recipients"
printf '%s\n' "$EMAIL" >> "$TMPDIR/recipients"
mv "$TMPDIR/recipients" config/opensmtpd/recipients

chmod 644 config/dovecot/users config/opensmtpd/submission_auth config/opensmtpd/senders config/opensmtpd/recipients

if command -v docker >/dev/null 2>&1 && docker compose ps --status running --services 2>/dev/null | grep -qx opensmtpd; then
  docker compose restart opensmtpd >/dev/null
fi

echo "已添加/更新邮箱: ${EMAIL}"
echo "IMAP: ${MAIL_HOSTNAME:-mail.${MAIL_DOMAIN:-example.com}}:993 (SSL)  POP3S: 995  SMTP提交: 587 (STARTTLS)"
