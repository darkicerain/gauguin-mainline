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
    apt-get install -y --no-install-recommends ca-certificates opensmtpd; \
    rm -rf /var/lib/apt/lists/* /etc/smtpd.conf; \
    mkdir -p /etc/smtpd /var/spool/smtpd; \
    chown root:root /var/spool/smtpd; \
    chmod 711 /var/spool/smtpd

EXPOSE 25 587

CMD ["/usr/sbin/smtpd", "-d", "-f", "/etc/smtpd/smtpd.conf"]
