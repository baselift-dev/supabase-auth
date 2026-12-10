# syntax=docker/dockerfile:1.7

FROM --platform=$BUILDPLATFORM golang:1.26.5-alpine3.24 AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG RELEASE_VERSION=unspecified
ARG GOPROXY=https://proxy.golang.org,direct

ENV GO111MODULE=on
ENV CGO_ENABLED=0

WORKDIR /go/src/github.com/supabase/auth

COPY ./go.* ./
RUN GOPROXY="${GOPROXY}" go mod download \
    && GOPROXY="${GOPROXY}" go mod verify
COPY . /go/src/github.com/supabase/auth
RUN GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build \
      -ldflags "-X github.com/supabase/auth/internal/utilities.Version=v${RELEASE_VERSION}" \
      -buildvcs=false \
      -o /usr/local/bin/auth .

FROM --platform=$TARGETPLATFORM alpine:3.24
RUN adduser -D -u 1000 supabase \
    && apk add --no-cache ca-certificates
COPY --from=build /usr/local/bin/auth /usr/local/bin/auth
COPY --from=build /go/src/github.com/supabase/auth/migrations /usr/local/etc/auth/migrations/
RUN ln -s /usr/local/bin/auth /usr/local/bin/gotrue

ENV GOTRUE_DB_MIGRATIONS_PATH=/usr/local/etc/auth/migrations

USER supabase
CMD ["auth"]
