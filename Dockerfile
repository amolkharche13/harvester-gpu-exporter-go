FROM golang:1.25-alpine AS build
WORKDIR /src
RUN apk add --no-cache ca-certificates
COPY . .
RUN go mod tidy && go test ./... && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/exporter .

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/exporter /exporter
ENV BIND_ADDRESS=0.0.0.0 PORT=9835 HOME=/tmp
USER 10001:10001
EXPOSE 9835
ENTRYPOINT ["/exporter"]
