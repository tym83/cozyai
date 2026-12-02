FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOFIPS140=v1.0.0 go build -trimpath -ldflags '-X github.com/tym83/cozyai/internal/security.RequiredModule=v1.0.0' -o /probe ./tests/e2e/networkprobe
FROM gcr.io/distroless/static:nonroot
COPY --from=build /probe /probe
USER 65532:65532
ENTRYPOINT ["/probe"]
