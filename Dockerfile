FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /mam-spender .

FROM alpine:3
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /mam-spender /mam-spender
ENV MAM_LISTEN=0.0.0.0:8765 MAM_DATA=/data
VOLUME /data
EXPOSE 8765
ENTRYPOINT ["/mam-spender"]
