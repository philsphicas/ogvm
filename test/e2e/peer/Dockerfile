# A Linux lab node for the end-to-end tests: ping, lldpd and an SSH client.
FROM debian:13-slim
RUN apt-get update -qq \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
       iproute2 iputils-ping lldpd openssh-client sshpass >/dev/null \
    && rm -rf /var/lib/apt/lists/*
