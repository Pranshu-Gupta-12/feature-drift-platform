# apps/web-dashboard/Dockerfile (Task 41, ADR-0034)
#
# Build from the repository root: docker build -f apps/web-dashboard/Dockerfile .
FROM node:22-bookworm-slim AS build
WORKDIR /src
COPY apps/web-dashboard/package.json apps/web-dashboard/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY apps/web-dashboard ./
RUN npm run build

FROM nginxinc/nginx-unprivileged:1.28-alpine
COPY apps/web-dashboard/nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /src/dist /usr/share/nginx/html
EXPOSE 8080
