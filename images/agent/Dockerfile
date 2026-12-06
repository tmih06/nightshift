# Build images/base first, or pass a published base with --build-arg BASE_IMAGE.
# Build with --build-context nightshift=<the repository root>: the worker
# program for agents that speak ACP is built from its source.
ARG BASE_IMAGE=nightshift-base:local

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS acpworker
WORKDIR /src
COPY --from=nightshift go.mod go.sum ./
RUN go mod download
COPY --from=nightshift api/v1 ./api/v1
COPY --from=nightshift cmd/nightshift-acp-worker ./cmd/nightshift-acp-worker
COPY --from=nightshift internal/services/acpworker ./internal/services/acpworker
ARG TARGETOS=linux
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/nightshift-acp-worker ./cmd/nightshift-acp-worker

FROM ${BASE_IMAGE}

ARG AGENT=pi
ARG AGENT_VERSION=1.5.2
ARG TARGETARCH
USER root

# agent.sh installs the agent its agents/<AGENT> directory describes: an npm
# package, whose install scripts select the platform binary, or the agent's
# own install.sh, which verifies the published checksum before the binary
# lands in PATH. It checks the version the CLI reports and stamps it into
# /etc/nightshift-agent.
COPY agent.sh /tmp/nightshift-agent/agent.sh
COPY agents/ /tmp/nightshift-agent/agents/
RUN bash /tmp/nightshift-agent/agent.sh install "${AGENT}" "${AGENT_VERSION}" \
    && rm -rf /tmp/nightshift-agent

COPY --from=acpworker /out/nightshift-acp-worker /usr/local/bin/nightshift-acp-worker

USER node
