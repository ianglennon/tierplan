# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# The two broken agent images of TestAgentServiceRollback (internal/agents). `make
# agent-release-images` builds them from a release test image (BASE) and the static
# program mute.go of this folder, which it puts into the build context as `mute`. They
# are for throwaway engines only: no target pushes them.
#
# Both keep the real image's health check (agent/Dockerfile, D-41), with a start period
# of 20 seconds and an interval of 2 seconds. This only shortens the test: the real
# image waits 3 minutes (TestDockerfileHealthcheck holds that). Neither has a start
# interval, which Engine 24 does not know.
ARG BASE=tierplan-agent:v0.2.1

FROM ${BASE} AS broken
COPY mute /usr/local/bin/mute
HEALTHCHECK --interval=2s --timeout=5s --start-period=20s --retries=3 CMD ["/usr/local/bin/tierplan-agent","healthcheck"]

# A new version that dies.
FROM broken AS exits
ENTRYPOINT ["/usr/local/bin/mute","exit"]

# A new version that runs and can never connect. The service gives a container a
# read-only root and one state volume, which the health check reads; the agent's own
# state goes into a second volume, owned by 1000 and private as the real one is.
FROM broken AS mute
COPY --from=broken --chown=1000:1000 --chmod=0700 /var/lib/tierplan-agent/ /var/lib/tierplan-mute/
VOLUME ["/var/lib/tierplan-mute"]
ENTRYPOINT ["/usr/local/bin/mute"]
