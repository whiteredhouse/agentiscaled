# The agentiscaled container image (ghcr.io/whiteredhouse/agentiscaled).
# GoReleaser builds it from the release binaries: it puts each platform's
# binaries at $TARGETPLATFORM/agentiscaled and $TARGETPLATFORM/agentiscale
# (the client) in the build context. The final
# stage only copies files, so a multi-platform build needs no emulation.

# CA certificates and the node's user, prepared on the build machine.
# Both stages name the same base literally, so Dependabot can update them.
FROM --platform=$BUILDPLATFORM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS base
RUN apt-get update \
	&& apt-get install -y --no-install-recommends ca-certificates \
	&& groupadd --system --gid 65532 agentiscaled \
	&& useradd --system --uid 65532 --gid 65532 --home-dir /home/agentiscaled --shell /bin/bash agentiscaled \
	&& mkdir -p /out/home/agentiscaled/.config/agentiscale \
	&& chown -R 65532:65532 /out/home/agentiscaled \
	&& chmod -R 700 /out/home/agentiscaled
# bubblewrap for the image's platform, which the node's sandbox runs agents
# with (docs/getting-started.md, "In a container"). Its libraries are in the
# base image already.
ARG TARGETARCH
RUN dpkg --add-architecture "$TARGETARCH" \
	&& apt-get update \
	&& cd /tmp \
	&& apt-get download "bubblewrap:$TARGETARCH" \
	&& dpkg-deb --extract bubblewrap_*.deb /tmp/bubblewrap \
	&& mkdir -p /out/usr/bin /out/usr/share/doc/bubblewrap \
	&& cp /tmp/bubblewrap/usr/bin/bwrap /out/usr/bin/bwrap \
	&& cp /tmp/bubblewrap/usr/share/doc/bubblewrap/copyright /out/usr/share/doc/bubblewrap/copyright

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
ARG TARGETPLATFORM
COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=base /etc/passwd /etc/group /etc/
COPY --from=base /out/home/ /home/
COPY --from=base /out/usr/ /usr/
COPY LICENSE NOTICE /usr/share/doc/agentiscaled/
COPY $TARGETPLATFORM/agentiscaled /usr/bin/agentiscaled
COPY $TARGETPLATFORM/agentiscale /usr/bin/agentiscale
USER 65532:65532
ENV HOME=/home/agentiscaled
WORKDIR /home/agentiscaled
# The node keeps its identity and settings in its data directory,
# $HOME/.config/agentiscale by default: mount a volume there. A new named
# volume takes the directory's owner from the image.
ENTRYPOINT ["/usr/bin/agentiscaled"]
