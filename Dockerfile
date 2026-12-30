FROM node:22.24.0-alpine3.25@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400 AS frontend
WORKDIR /app/frontend
COPY frontend/package.json frontend/package-lock.json* frontend/.npmrc ./
RUN npm ci
COPY frontend/ .
RUN mkdir -p /app/web
RUN npm run build

FROM golang:1.26.12-alpine AS backend
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /app/frontend/build ./web/build
COPY --from=frontend /app/web/csp_hash.go ./web/csp_hash.go
RUN CGO_ENABLED=0 go build -o /onyx ./cmd/server

FROM debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN sed -i 's/Components: main/Components: main non-free non-free-firmware/' /etc/apt/sources.list.d/debian.sources && \
	apt-get update && apt-get install -y --no-install-recommends \
	ffmpeg \
	$([ "$(dpkg --print-architecture)" = amd64 ] && echo intel-media-va-driver-non-free) \
	mesa-va-drivers \
	gosu \
	curl \
	&& rm -rf /var/lib/apt/lists/*
COPY --from=backend /onyx /onyx
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
# .trash and .versions are hardcoded CWD-relative, and upload finalization
# hardlinks from the cache into the data root, which fails with EXDEV across
# separate bind mounts. WORKDIR puts every default under one mountable root.
WORKDIR /store
# Build-time constant; the runtime port follows ONYX_PORT.
EXPOSE 8080
# Probe HTTPS first; plain HTTP must answer 200, since with TLS on it replies 301
HEALTHCHECK --interval=30s --timeout=5s --retries=3 \
	CMD curl -fsk -o /dev/null https://localhost:${ONYX_PORT:-8080}/api/health \
		|| [ "$(curl -s -o /dev/null -w '%{http_code}' http://localhost:${ONYX_PORT:-8080}/api/health)" = "200" ] \
		|| exit 1
ENTRYPOINT ["/entrypoint.sh"]
