# A Linux lab node for the end-to-end tests: ping, lldpd, an SSH client and
# socat.
FROM debian:13-slim
RUN apt-get update -qq \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
       iproute2 iputils-ping lldpd openssh-client socat sshpass >/dev/null \
    && rm -rf /var/lib/apt/lists/*
