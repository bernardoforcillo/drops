FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY adapters/gocloud/go.* adapters/gocloud/
COPY examples/duckdb-cloud-run/go.* examples/duckdb-cloud-run/
WORKDIR /src/examples/duckdb-cloud-run
RUN go mod download
COPY . /src
RUN go test -mod=readonly ./... && go build -mod=readonly -trimpath -o /service .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libstdc++6 && rm -rf /var/lib/apt/lists/*
COPY --from=build /service /service
USER 65532:65532
ENTRYPOINT ["/service"]
