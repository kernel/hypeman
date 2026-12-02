# Build from the repository root: docker build -f cmd/auth/Dockerfile -t hypeman-auth .
# The build stage runs on the builder's own platform and cross-compiles, so
# an image for another architecture needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /hypeman-auth ./cmd/auth

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /hypeman-auth /hypeman-auth
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/hypeman-auth"]
