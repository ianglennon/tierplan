// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

import { createFileRoute } from "@tanstack/react-router";

import { ServiceAccountPage } from "@/features/access/service-account-page";

// Settings > Access > Service accounts > {name}. The trailing underscore on the
// file name keeps this page inside the Access layout but outside the list route,
// so it replaces the list instead of rendering under it, like the user page.
function ServiceAccountRoute() {
  const { id } = Route.useParams();
  return <ServiceAccountPage id={id} />;
}

export const Route = createFileRoute("/_app/settings/access/service-accounts_/$id")({
  component: ServiceAccountRoute,
});
