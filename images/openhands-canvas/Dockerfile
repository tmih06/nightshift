# Nightshift's OpenHands Canvas image. The frontend source is vendored in
# web/openhands-canvas so Nightshift can customize and rebuild it rather than
# depend on OpenHands's all-in-one prebuilt image.
FROM node:24.22.1-slim AS build

WORKDIR /build
COPY web/openhands-canvas/package.json web/openhands-canvas/package-lock.json ./
RUN npm ci
COPY web/openhands-canvas ./
ARG VITE_BASE_PATH=/canvas
ARG VITE_WORKING_DIR=/workspace/project
ENV VITE_BASE_PATH=${VITE_BASE_PATH} \
    VITE_WORKING_DIR=${VITE_WORKING_DIR} \
    VITE_POSTHOG_API_KEY="" \
    VITE_POSTHOG_SURVEY_ID=""
RUN npm run build

FROM node:24.22.1-slim
ENV NODE_ENV=production
WORKDIR /opt/agent-canvas

COPY --from=build /build/build ./frontend
COPY web/openhands-canvas/scripts/static-server.mjs ./static-server.mjs
COPY web/openhands-canvas/scripts/bind-host.mjs ./bind-host.mjs
COPY web/openhands-canvas/scripts/feature-policy.mjs ./feature-policy.mjs
# feature-policy.mjs reads ../config/features.json relative to itself.
COPY web/openhands-canvas/config/features.json /opt/config/features.json
COPY web/openhands-canvas/scripts/proxy-utils.mjs ./proxy-utils.mjs
COPY web/openhands-canvas/scripts/http-body.mjs ./http-body.mjs
COPY web/openhands-canvas/scripts/mars-web-bridge.mjs ./mars-web-bridge.mjs
COPY web/openhands-canvas/scripts/mars-tunnel-bridge.mjs ./mars-tunnel-bridge.mjs
COPY web/openhands-canvas/scripts/mars-api.mjs ./mars-api.mjs
COPY web/openhands-canvas/scripts/mars-credentials.mjs ./mars-credentials.mjs
COPY web/openhands-canvas/scripts/mars-secret-store.mjs ./mars-secret-store.mjs
COPY web/openhands-canvas/scripts/mars-lock-file.mjs ./mars-lock-file.mjs
COPY web/openhands-canvas/scripts/mars-oauth.mjs ./mars-oauth.mjs
COPY web/openhands-canvas/scripts/mars-session.mjs ./mars-session.mjs
COPY web/openhands-canvas/scripts/mars-guest-front.mjs ./mars-guest-front.mjs
COPY web/openhands-canvas/scripts/tunnel-client.mjs ./tunnel-client.mjs
COPY web/openhands-canvas/scripts/tunnel-registry.mjs ./tunnel-registry.mjs
COPY --from=build /build/node_modules/ws ./node_modules/ws
COPY --from=build /build/node_modules/httpxy ./node_modules/httpxy
COPY --from=build /build/node_modules/sirv ./node_modules/sirv
COPY --from=build /build/node_modules/@polka ./node_modules/@polka
COPY --from=build /build/node_modules/mrmime ./node_modules/mrmime
COPY --from=build /build/node_modules/totalist ./node_modules/totalist

USER node
EXPOSE 8080
CMD ["node", "/opt/agent-canvas/static-server.mjs", "--host", "0.0.0.0", "--port", "8080", "--dir", "/opt/agent-canvas/frontend", "--base-path", "/canvas"]
