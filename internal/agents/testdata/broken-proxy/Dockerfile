# SPDX-License-Identifier: Apache-2.0
# SPDX-FileCopyrightText: 2026 The TierPlan Authors
#
# A proxy that runs and never gets ready, for the rollout tests (54-28). It is the proxy's test image with Traefik started
# bare in place of the supervisor: it runs, dials nobody and answers no readiness endpoint. The supervisor's binary stays,
# so the health check that is asked of the container fails as that of an unwell proxy does. `make ingress-release-images`
# builds it as tierplan-ingress:broken, stamped with the version of its base; no target pushes it.
ARG BASE=tierplan-ingress:v0.2.1
FROM ${BASE}

# Not the published ports, and no request to anyone outside.
ENTRYPOINT ["/usr/local/bin/traefik"]
CMD ["--entrypoints.web.address=:8000", "--global.checknewversion=false", "--global.sendanonymoususage=false"]
