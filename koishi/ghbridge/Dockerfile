FROM golang:1.25-alpine AS builder

WORKDIR /src
RUN apk add --no-cache ca-certificates
COPY code/go.mod code/go.sum ./
RUN go mod download
COPY code/ ./
RUN CGO_ENABLED=0 go build -trimpath -o /ghbridge .

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /ghbridge /ghbridge
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/ghbridge"]
