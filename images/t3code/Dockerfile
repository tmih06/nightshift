# syntax=docker/dockerfile:1
FROM node:26.14.0-trixie AS build
COPY --from=oven/bun:1.5-slim /usr/local/bin/bun /usr/local/bin/bun
WORKDIR /opt/t3code
COPY . .
# Install with Bun 1.5 from the pinned pnpm lockfile, leaving apps/desktop out
# of this custom web/server build. --no-save keeps the pinned tree unmodified
# while Bun migrates pnpm-lock.yaml in memory.
RUN --mount=type=cache,target=/root/.bun/install/cache \
    bun install --no-save \
      --filter 't3...' \
      --filter '@t3tools/web...' \
      --filter '@t3tools/monorepo' \
      --filter './scripts' \
      --filter '!@t3tools/desktop'
RUN cd apps/web && bun --bun run build \
    && cd ../server && node scripts/cli.ts build \
    && sed -i 's|<head>|<head><meta name="nightshift-workspaces" content="enabled">|' dist/client/index.html \
    && chmod a+r dist/client/index.html

# The web bundle is embedded into nightshiftd's image. Keep this stage as a
# plain asset carrier for local builds; it is never deployed as a service.
FROM scratch AS browser
COPY --from=build /opt/t3code/apps/server/dist/client /web

# The workspace container is the lean T3 runtime: base tools, Node, and the
# T3 server. No agent CLIs are baked in; T3 installs a provider CLI when the
# user sets that provider up, exactly as T3 Code does on a local machine.
FROM nightshift-base:local
USER root
COPY --from=build /usr/local/bin/node /usr/local/bin/node
RUN DEBIAN_FRONTEND=noninteractive apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends libatomic1 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /opt/t3code/node_modules /opt/t3code/node_modules
COPY --from=build /opt/t3code/apps/server/node_modules /opt/t3code/apps/server/node_modules
COPY --from=build /opt/t3code/apps/server/dist /opt/t3code/apps/server/dist
USER node
ENTRYPOINT ["node", "/opt/t3code/apps/server/dist/bin.mjs"]
