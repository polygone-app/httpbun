# Built on the runner's own architecture and cross-compiled, so arm64 needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build
ARG TARGETARCH
ARG COMMIT=unknown
# The commit's date, not the build's, so the same commit builds the same binary.
ARG COMMIT_DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X github.com/sharat87/httpbun/server/spec.Commit=$COMMIT -X github.com/sharat87/httpbun/server/spec.Date=$COMMIT_DATE" \
    -o /httpbun .

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
LABEL org.opencontainers.image.source="https://github.com/polygone-app/httpbun"
COPY --from=build /httpbun /httpbun
USER 65532:65532
# Nonroot cannot bind :80.
EXPOSE 8080
ENTRYPOINT ["/httpbun", "--bind", ":8080"]
