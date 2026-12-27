FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive

RUN set -eux; \
    sed -i \
      -e 's|http://ports.ubuntu.com/ubuntu-ports/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      -e 's|http://archive.ubuntu.com/ubuntu/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      -e 's|http://security.ubuntu.com/ubuntu/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      /etc/apt/sources.list.d/ubuntu.sources; \
    printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d; \
    chmod +x /usr/sbin/policy-rc.d; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates \
      dovecot-core dovecot-imapd dovecot-pop3d dovecot-lmtpd; \
    rm -rf /var/lib/apt/lists/*; \
    groupadd -g 5000 vmail; \
    useradd -u 5000 -g vmail -d /var/vmail -s /usr/sbin/nologin -M vmail; \
    mkdir -p /var/vmail /etc/dovecot /etc/ssl/mail; \
    chown -R vmail:vmail /var/vmail

EXPOSE 24 993 995

CMD ["/usr/sbin/dovecot", "-F", "-c", "/etc/dovecot/dovecot.conf"]
