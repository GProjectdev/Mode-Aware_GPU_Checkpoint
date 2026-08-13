# Both binaries come from one image build; BINARY picks which is shipped.
ARG BINARY=controller

FROM golang:1.24 AS build
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
ARG BINARY
RUN CGO_ENABLED=0 GOOS=linux go build -a -o /out/app ./cmd/${BINARY}

FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
