# Build from the repo root: docker build -f examples/incident-agent/go/Dockerfile .
FROM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY pkg pkg
COPY examples/incident-agent/go examples/incident-agent/go
RUN CGO_ENABLED=0 go build -o /agent ./examples/incident-agent/go

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /agent /agent
CMD ["/agent"]
