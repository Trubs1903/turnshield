FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/turnshield ./cmd/turnshield

FROM alpine:3.20
RUN adduser -D -H -u 65532 turnshield && apk add --no-cache ca-certificates
COPY --from=build /out/turnshield /usr/local/bin/turnshield
USER turnshield
EXPOSE 8788
ENTRYPOINT ["/usr/local/bin/turnshield", "-config", "/etc/turnshield/config.json"]
