# Build stage
# libdave's prebuilt .so needs glibc >= 2.38 and GCC 13's libstdc++, so Debian trixie (not bookworm or alpine)
FROM golang:1.26-trixie AS build
LABEL org.opencontainers.image.source=https://github.com/benjamonnguyen/pomomo-go

# libdave (Discord's DAVE implementation) for golibdave; the version matches godave/libdave's release.txt
ARG LIBDAVE_VERSION=v1.1.0
ARG LIBDAVE_SHA256=33157b8cbadcdd3c6cb4df3be18e8bbe7b86e3c65d57d0f1bc9dadc62a768d6a
RUN apt-get update && apt-get install -y --no-install-recommends unzip pkg-config && rm -rf /var/lib/apt/lists/* \
	&& curl -fsSL -o /tmp/libdave.zip "https://github.com/discord/libdave/releases/download/${LIBDAVE_VERSION}/cpp/libdave-Linux-X64-boringssl.zip" \
	&& echo "${LIBDAVE_SHA256}  /tmp/libdave.zip" | sha256sum -c - \
	&& unzip -j /tmp/libdave.zip include/dave/dave.h -d /usr/local/include \
	&& unzip -j /tmp/libdave.zip lib/libdave.so -d /usr/local/lib \
	&& rm /tmp/libdave.zip \
	&& mkdir -p /usr/local/lib/pkgconfig \
	&& printf 'Name: dave\nDescription: libdave\nVersion: %s\nLibs: -L/usr/local/lib -ldave\nCflags: -I/usr/local/include\n' "${LIBDAVE_VERSION#v}" > /usr/local/lib/pkgconfig/dave.pc \
	&& ldconfig

WORKDIR /app

# Copy replace packages
COPY deadsimple ../deadsimple

# go mod download
COPY pomomo-go/go.mod pomomo-go/go.sum ./
RUN go mod download

COPY pomomo-go .
RUN CGO_ENABLED=1 go build -o /app/bot ./cmd/bot

# Final stage
FROM debian:trixie-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libstdc++6 && rm -rf /var/lib/apt/lists/*
COPY --from=build /usr/local/lib/libdave.so /usr/local/lib/
RUN ldconfig

WORKDIR /app

# Copy binary from builder
COPY --from=build /app/bot ./bot

# Copy migrations (embedded but needed for reference)
COPY --from=build /app/cmd/bot/migrations ./migrations

# Copy sounds
COPY --from=build /app/cmd/bot/sounds ./sounds

# Create directories for data
RUN mkdir -p ./data

# Default config path (mount your .env file here)
ENV POMOMO_CONFIG_PATH=/app/.env

# Volume for persistent data and config
VOLUME ./data

# Expose no ports (Discord bot only)
# Run the bot
ENTRYPOINT ["/app/bot"]
