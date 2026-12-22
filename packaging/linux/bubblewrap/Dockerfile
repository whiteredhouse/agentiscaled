# Builds the bubblewrap the Linux packages ship at /usr/lib/agentiscaled/bwrap
# (.goreleaser.yaml): Debian's source, with its security fixes, built for each
# architecture into one file that needs no library of the system's. Run it
# through build.sh. Dependabot updates the base.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS tools
RUN sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/debian.sources \
	&& dpkg --add-architecture amd64 \
	&& dpkg --add-architecture arm64 \
	&& apt-get update \
	&& apt-get install -y --no-install-recommends \
		dpkg-dev meson pkgconf make musl-tools gcc libc6-dev \
		gcc-x86-64-linux-gnu gcc-aarch64-linux-gnu \
		linux-libc-dev:amd64 linux-libc-dev:arm64 musl-dev:amd64 musl-dev:arm64 \
	&& mkdir /src \
	&& cd /src \
	&& apt-get source bubblewrap libcap2

FROM tools AS build
COPY compile.sh /
RUN sh /compile.sh amd64 x86_64
RUN sh /compile.sh arm64 aarch64
# What the licenses ask for: bubblewrap's (LGPL) its source, with how it was
# built, and libcap's and musl's, which are in the program, their notices.
RUN mkdir -p /out/doc \
	&& cp /src/bubblewrap_*.orig.tar.* /src/bubblewrap_*.debian.tar.* /src/bubblewrap_*.dsc /out/doc/ \
	&& cp /compile.sh /out/doc/ \
	&& cp /src/bubblewrap-*/COPYING /out/doc/COPYING \
	&& cp /src/bubblewrap-*/debian/copyright /out/doc/copyright \
	&& cp /src/libcap2-*/License /out/doc/libcap-license \
	&& cp /usr/share/doc/musl/copyright /out/doc/musl-copyright

FROM scratch
COPY --from=build /out/ /
