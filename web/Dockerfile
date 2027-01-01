# Build stage
# node:26-alpine
FROM node:26-alpine@sha256:0b36e8c136b94cd4fcf02188228e76c31ad5872eef3fec8cbd2eee500cfd9e80 AS builder

ARG PUBLIC_BAHIA_WEB_BASE_VERSION="0.1.0"
ARG PUBLIC_BAHIA_GIT_COMMIT="dev"
ARG PUBLIC_BAHIA_WEB_VERSION=""
ENV PUBLIC_BAHIA_WEB_BASE_VERSION=${PUBLIC_BAHIA_WEB_BASE_VERSION}
ENV PUBLIC_BAHIA_GIT_COMMIT=${PUBLIC_BAHIA_GIT_COMMIT}
ENV PUBLIC_BAHIA_WEB_VERSION=${PUBLIC_BAHIA_WEB_VERSION}

WORKDIR /app

# Copy package files and vendor
COPY package.json pnpm-lock.yaml ./
COPY vendor ./vendor

# Node 26 does not bundle Corepack; use the same pnpm major as CI.
RUN npm install --global pnpm@10 && pnpm install --frozen-lockfile

# Copy source files
COPY . .

# Build the SvelteKit app
RUN npm run build

# Runtime stage
# nginx:alpine
FROM nginx:alpine@sha256:72aeb3308ef6cb3118242fb16389518923916dfa206e32d1a8377acc328b9870

ARG PUBLIC_BAHIA_GIT_COMMIT="dev"
ARG PUBLIC_BAHIA_WEB_VERSION=""
LABEL org.opencontainers.image.source="https://github.com/openagentsinc/bahia" \
      org.opencontainers.image.revision="${PUBLIC_BAHIA_GIT_COMMIT}" \
      org.opencontainers.image.version="${PUBLIC_BAHIA_WEB_VERSION}"

# Runtime bootstrap seed is rendered with an explicit envsubst allowlist.
RUN apk add --no-cache gettext-envsubst

# Copy built static files
COPY --from=builder /app/build /usr/share/nginx/html
# The build copies web/static as it finds it, modes included. A checkout made
# with a private umask (the release runner's) leaves those files readable by
# their owner only, and nginx's worker then answers 403 for the favicon and the
# branding images while the generated bundle loads. Whatever the checkout's
# modes, everything served is readable and every directory traversable.
RUN chmod -R a+rX /usr/share/nginx/html

# Copy nginx configuration
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY docker-entrypoint.d/40-bahia-bootstrap-env.sh /docker-entrypoint.d/40-bahia-bootstrap-env.sh

# Expose port 80
EXPOSE 80

# Health check
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://127.0.0.1/ || exit 1

CMD ["nginx", "-g", "daemon off;"]
