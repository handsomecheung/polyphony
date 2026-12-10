FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY code /src/
RUN cd /src && sh build.sh

# Fetch the statically linked arondo-cli used by `ocr: "arondo"`.
FROM alpine:3.20 AS arondo-cli
ARG CACHEBUST=1
ARG ARONDO_CLI_VERSION=latest
RUN apk --no-cache add ca-certificates curl && \
    case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) echo "unsupported arch" >&2; exit 1 ;; esac && \
    if [ "${ARONDO_CLI_VERSION}" = "latest" ]; then path="latest/download"; else path="download/${ARONDO_CLI_VERSION}"; fi && \
    curl -fsSL -o /arondo-cli "https://github.com/handsomecheung/Arondo/releases/${path}/arondo-cli-linux-${arch}" && \
    chmod +x /arondo-cli

FROM alpine:3.20

RUN apk --no-cache add ca-certificates tzdata

COPY --from=builder /src/runner /root/runner
COPY --from=arondo-cli /arondo-cli /usr/local/bin/arondo-cli

EXPOSE 8080

ENTRYPOINT ["/root/runner"]
