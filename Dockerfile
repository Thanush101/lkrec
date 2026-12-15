# Static lkrec in an empty (scratch) image: no shell, no libc, no package manager.
# Build: docker build -t lkrec .        (add --build-arg TAGS=s3 for S3 upload support)
FROM golang:1.27 AS build
ARG TAGS=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -tags "$TAGS" -trimpath -ldflags "-s -w" -o /lkrec .

FROM scratch
# CA roots are needed only for wss:// LiveKit URLs and S3 over HTTPS.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /lkrec /lkrec
USER 65532:65532
VOLUME /var/lib/lkrec
ENTRYPOINT ["/lkrec"]
