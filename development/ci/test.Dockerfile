FROM docker.io/library/ubuntu:24.04@sha256:68ee22004a9109b44973313b02ff7b1de250f1de0f5ecb628d73f579aaff33ac
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    nftables iproute2 iputils-ping netcat-openbsd python3 jq shellcheck \
    && rm -rf /var/lib/apt/lists/*
COPY . /test
WORKDIR /test
ENTRYPOINT ["bash", "test-firewall.sh"]
