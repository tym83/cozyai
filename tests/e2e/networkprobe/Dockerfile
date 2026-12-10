FROM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOFIPS140=v1.0.0 go build -trimpath -ldflags '-X github.com/tym83/cozyai/internal/security.RequiredModule=v1.0.0' -o /probe ./tests/e2e/networkprobe
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /probe /probe
USER 65532:65532
ENTRYPOINT ["/probe"]
