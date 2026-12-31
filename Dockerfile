FROM golang:1.25-alpine AS builder
ENV GOTOOLCHAIN=auto
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/matrix-e2ee .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/matrix-e2ee /usr/local/bin/matrix-e2ee
EXPOSE 8092
CMD ["/usr/local/bin/matrix-e2ee"]
