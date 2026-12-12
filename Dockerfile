# syntax=docker/dockerfile:1

FROM golang:1.27 AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# modernc.org/sqlite is pure Go, so we can build a fully static binary.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/yrcd ./cmd/yrcd \
 && mkdir -p /out/data

# distroless/static includes CA certificates, needed for IRC over TLS.
FROM gcr.io/distroless/static-debian12
COPY --from=build /out/yrcd /yrcd
COPY --from=build /out/data /data

# Configure with YRC_TOKEN (see yrcd -h); add networks with "yrc net add".
ENV PORT=8080
ENV YRC_DB=/data/yrc.db
EXPOSE 8080
VOLUME /data
ENTRYPOINT ["/yrcd"]
