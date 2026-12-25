FROM --platform=$BUILDPLATFORM golang:1.27 AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -ldflags="-s -w" -o /vekil .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /vekil /vekil
ENV HOST=0.0.0.0
EXPOSE 1337
ENTRYPOINT ["/vekil"]
