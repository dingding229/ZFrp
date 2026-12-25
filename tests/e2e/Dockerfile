FROM alpine:3.21
ARG TARGETARCH
RUN set -eux; case "$TARGETARCH" in amd64) sha=2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394;; arm64) sha=3e871c34999cc25a20078fe3ccd3e58c6bdd339abe7a07320c5431cb08f0ce2d;; *) exit 1;; esac; \
    wget -q "https://github.com/fatedier/frp/releases/download/v0.72.1/frp_0.72.1_linux_${TARGETARCH}.tar.gz" -O /tmp/frp.tar.gz; \
    echo "$sha  /tmp/frp.tar.gz" | sha256sum -c -; tar xzf /tmp/frp.tar.gz -C /tmp; \
    cp /tmp/frp_0.72.1_linux_${TARGETARCH}/frp[cs] /usr/local/bin/; rm -rf /tmp/frp*
