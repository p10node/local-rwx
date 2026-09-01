# syntax=docker/dockerfile:1
FROM debian:bookworm-slim@sha256:88200866dfff7ea7f5cbcb6ec7c8a701889efe6fe859fe64d6990e4b07ea4171

ARG GANESHA_VERSION=4.3-2
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      nfs-ganesha="${GANESHA_VERSION}" \
      nfs-ganesha-vfs="${GANESHA_VERSION}" \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/*

COPY ganesha.conf /etc/ganesha/ganesha.conf.template
COPY entrypoint.sh /usr/local/bin/local-rwx-server

EXPOSE 2049/tcp
ENTRYPOINT ["/usr/local/bin/local-rwx-server"]
