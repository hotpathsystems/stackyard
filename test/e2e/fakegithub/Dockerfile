# Build from the repo root: docker build -f test/e2e/fakegithub/Dockerfile .
FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
ENV GOFLAGS=-mod=readonly
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY test/e2e/fakegithub ./test/e2e/fakegithub
RUN CGO_ENABLED=0 go build -trimpath -o /fakegithub ./test/e2e/fakegithub

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /fakegithub /fakegithub
COPY examples /examples
USER nonroot:nonroot
ENTRYPOINT ["/fakegithub"]
