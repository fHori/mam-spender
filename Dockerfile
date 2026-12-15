FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /mam-spender .

FROM alpine:3
RUN apk add --no-cache ca-certificates
COPY --from=build /mam-spender /mam-spender
ENV MAM_LISTEN=0.0.0.0:8765 MAM_DATA=/data
VOLUME /data
EXPOSE 8765
ENTRYPOINT ["/mam-spender"]
