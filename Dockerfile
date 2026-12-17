FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
COPY web/ web/
RUN CGO_ENABLED=0 go test -short ./... && CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/magcraw .
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 magcraw && mkdir -p /app/data && chown 10001:10001 /app/data
WORKDIR /app
COPY --from=build /out/magcraw /usr/local/bin/magcraw
USER 10001:10001
ENV PORT=8900
EXPOSE 8900
ENTRYPOINT ["/usr/local/bin/magcraw"]
