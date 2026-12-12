FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
WORKDIR /go/src/github.com/fayrus/registrator/
COPY . .
RUN GOARM="${TARGETVARIANT#v}" CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" go build \
	-ldflags "-X main.Version=$(cat VERSION)" \
	-o bin/registrator \
	.

FROM cgr.dev/chainguard/static:latest
USER root
COPY --from=builder /go/src/github.com/fayrus/registrator/bin/registrator /bin/registrator

ENTRYPOINT ["/bin/registrator"]
