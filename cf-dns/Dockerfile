FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive TZ=Asia/Shanghai

# 使用国内镜像源安装 CA 证书与时区数据；与应用镜像保持一致。
RUN set -eux; \
    sed -i \
      -e 's|http://ports.ubuntu.com/ubuntu-ports/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      -e 's|http://archive.ubuntu.com/ubuntu/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      -e 's|http://security.ubuntu.com/ubuntu/|http://mirrors.tuna.tsinghua.edu.cn/ubuntu-ports/|g' \
      /etc/apt/sources.list.d/ubuntu.sources; \
    printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d; \
    chmod +x /usr/sbin/policy-rc.d; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates tzdata; \
    rm -rf /var/lib/apt/lists/*

WORKDIR /app

# 预先在构建机交叉编译的静态二进制（见 build.ps1 / README）。
COPY ddns /usr/local/bin/ddns

ENTRYPOINT ["ddns"]
CMD ["daemon", "-config", "/app/config.json"]
