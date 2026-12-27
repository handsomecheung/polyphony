FROM golang:1.24-bookworm AS build

WORKDIR /src
COPY code/go.mod code/main.go ./
COPY code/templates ./templates
COPY code/static ./static
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /upserver-server .

FROM scratch
COPY --from=build /upserver-server /upserver-server
USER 1000:1000
ENTRYPOINT ["/upserver-server"]
