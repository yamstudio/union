# The fake tenant app for the converge container test: one static binary that serves /health, /version and /whoami on $APP_SOCKET,
# and is also the image's migrate executable. Built from the Go source in deploy/cmd/e2eapp. The label is a build argument so the
# test can deploy more than one namespace.
FROM scratch
ARG VERSION=v1
ARG LABEL=e2eapp
COPY e2eapp /app
COPY e2eapp /migrate
ENV APP_VERSION=$VERSION
LABEL union.label=$LABEL union.port-kind=unix union.health-path=/health union.memory=64 union.database=postgres union.migrate=/migrate
ENTRYPOINT ["/app"]
