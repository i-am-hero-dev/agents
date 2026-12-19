# Test image for the AppleSandbox integration tests (built on demand by the
# test with `container build`): curl to probe the network, git for clone mode, and what the
# network lock-down wrapper needs (ip, setpriv). Mirrors what a real agent
# image must carry; see sandbox/Dockerfile.
FROM alpine:3.20
RUN apk add --no-cache curl iproute2 setpriv git
RUN mkdir /opt/world && chmod 777 /opt/world
