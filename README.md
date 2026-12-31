# kaedama

kaedama is an M3U8 Proxy service built in Go. It provides a simple API to proxy and cache M3U8 playlist streams.

## Features

- Proxy M3U8 streams with caching support
- CORS enabled for web applications
- Configurable via environment variables
- Health check endpoint

## Quick Start

### Using Go

```bash
# Clone the repository
git clone https://github.com/khatibomar/kaedama.git
cd kaedama

# Run the application
make run
```

The server will start on `http://localhost:4140`.

### Using Docker

```bash
# Build and run with Docker Compose
make docker-up
```

## Usage

### Health Check

```bash
curl http://localhost:4140/health
```

### Proxy a Stream

```bash
curl "http://localhost:4140/proxy?url=https://example.com/stream.m3u8"
```

## Configuration

Configure the application using environment variables:

- `PORT`: Server port (default: 4140)
- `HOST`: Server host (default: 0.0.0.0)
- `ENV`: Environment (default: development)
- `LOG_LEVEL`: Log level (default: debug)
- `CACHE_TTL`: Cache TTL in seconds (default: 300)
- `MAX_CACHE_SIZE`: Max cache size (e.g. 104857600, 100Mi, 1Gi) (default: 104857600)
- `REQUEST_TIMEOUT`: Maximum time in milliseconds to wait for response headers and between body reads (default: 30000)
- `CORS_ORIGINS`: Allowed CORS origins (default: *); also rejects `/proxy` requests whose Origin or Referer is not in the list, unless it is `*`
- `OUTBOUND_PROXY`: Optional outbound proxy or comma-separated list of proxies for selected upstream requests (e.g. `http://user:pass@host:port,socks5://host:port`); multiple proxies are used round-robin. Other hosts still honor standard `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` variables.
- `OUTBOUND_PROXY_HOSTS`: Comma-separated hostnames/domains routed through `OUTBOUND_PROXY` (e.g. `anikotoapi.site,nexabloom.top`; subdomains match too). If empty, `OUTBOUND_PROXY` applies to all requests.
- `DISCORD_WEBHOOK_URL`: Optional Discord webhook URL. When an outbound proxy is newly banned, a critical alert with the proxy, host, status and cooldown is posted to the channel.

Upstream requests use a Firefox-emulating TLS client (TLS/HTTP/2 fingerprint, header order, browser headers, per-proxy cookie jars) instead of Go's default HTTP fingerprint. If a proxy returns 403/429/451 or fails to connect, it is put in cooldown (starting at 10m/30s, escalating on repeat bans), a `CRITICAL` log entry is emitted, and the request is retried on another proxy. If every proxy is cooling down the proxy responds with `503` and `Retry-After`. Ban state is in-memory and resets on restart.

## Development

```bash
# Run tests
make test

# Lint code
make lint
```
