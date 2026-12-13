# Builds the image from source. Releases use Dockerfile.release with the binary goreleaser built.
FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/anypush-alertmanager ./cmd/anypush-alertmanager
RUN mkdir -m 0700 /out/state

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/anypush-alertmanager /usr/local/bin/anypush-alertmanager
# The state directory belongs to nonroot, so a new named volume is created writable for it.
COPY --from=build --chown=65532:65532 /out/state /var/lib/anypush-alertmanager
ENV ANYPUSH_STATE_DIR=/var/lib/anypush-alertmanager ANYPUSH_LISTEN=0.0.0.0:9097
VOLUME /var/lib/anypush-alertmanager
EXPOSE 9097
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/anypush-alertmanager"]
CMD ["serve"]
