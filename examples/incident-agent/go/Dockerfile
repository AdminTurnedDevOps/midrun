# Build from the repo root: docker build -f examples/incident-agent/go/Dockerfile .
FROM golang:1.24-bookworm@sha256:1a6d4452c65dea36aac2e2d606b01b4a029ec90cc1ae53890540ce6173ea77ac AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY pkg pkg
COPY examples/incident-agent/go examples/incident-agent/go
RUN CGO_ENABLED=0 go build -o /agent ./examples/incident-agent/go

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /agent /agent
CMD ["/agent"]
