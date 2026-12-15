FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /mam-spender . && mkdir /data

FROM alpine:3
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /mam-spender /mam-spender
COPY --from=build --chown=1000:1000 /data /data
ENV MAM_LISTEN=0.0.0.0:8765 MAM_DATA=/data
USER 1000:1000
VOLUME /data
EXPOSE 8765
ENTRYPOINT ["/mam-spender"]
