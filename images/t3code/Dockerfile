FROM node:26.14.0-trixie AS build
RUN npm install --global --ignore-scripts pnpm@12.26.0
WORKDIR /opt/t3code
COPY . .
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm --filter t3... --filter @t3tools/web... --filter @t3tools/monorepo --filter ./scripts install --frozen-lockfile
RUN pnpm exec vp run --filter t3 build

FROM nightshift-base:local
USER root
COPY --from=build /usr/local/bin/node /usr/local/bin/node
RUN DEBIAN_FRONTEND=noninteractive apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends libatomic1 \
    && rm -rf /var/lib/apt/lists/*
RUN --mount=type=bind,from=agents,target=/opt/nightshift-agent \
    bash /opt/nightshift-agent/agent.sh install opencode 1.18.23
COPY --from=build /opt/t3code/node_modules /opt/t3code/node_modules
COPY --from=build /opt/t3code/apps/server/node_modules /opt/t3code/apps/server/node_modules
COPY --from=build /opt/t3code/apps/server/dist /opt/t3code/apps/server/dist
USER node
ENTRYPOINT ["node", "/opt/t3code/apps/server/dist/bin.mjs"]
