FROM golang:1.25-alpine AS builder

WORKDIR /app

RUN apk add --no-cache git
COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN go run github.com/swaggo/swag/cmd/swag@v1.8.10 init -g main.go
RUN CGO_ENABLED=0 go build -o backend .

# headless Chromium, used to solve Goodreads' AWS WAF challenge (see waf.go)
FROM chromedp/headless-shell:160.0.8195.45

WORKDIR /app
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tini \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /app/backend .
ENV CHROME_PATH=/headless-shell/headless-shell
EXPOSE 8080
# tini reaps the Chromium child processes
ENTRYPOINT ["tini", "--"]
CMD ["./backend"]
