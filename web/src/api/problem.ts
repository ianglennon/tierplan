// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

export interface ProblemField {
  location: string;
  message: string;
}

export interface Problem {
  status: number;
  type?: string;
  // The problem's `detail` sentence, which the server words and redacts. Left out when it sent none.
  detail?: string;
  fields: ProblemField[];
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

// readProblem reads a huma problem+json body into the things screens
// need: the HTTP status, the problem `type` and `detail` and the per-field codes. `body` is
// whatever openapi-fetch returned as `error`, which is a string when the server
// (or a proxy in front of it) answered with something other than JSON, and
// `response` supplies the status. It never throws, and it copies only the
// `location` and `message` members: a field's `value` is the submitted input
// (a password, for one), which must not travel on into logs or state.
export function readProblem(body: unknown, response?: { status: number }): Problem {
  const rec = isRecord(body) ? body : {};
  const status = response?.status ?? (typeof rec.status === "number" ? rec.status : 0);
  const out: Problem = { status, fields: [] };
  if (typeof rec.type === "string") out.type = rec.type;
  if (typeof rec.detail === "string" && rec.detail !== "") out.detail = rec.detail;
  if (Array.isArray(rec.errors)) {
    for (const e of rec.errors) {
      if (isRecord(e) && typeof e.location === "string" && typeof e.message === "string") {
        out.fields.push({ location: e.location, message: e.message });
      }
    }
  }
  return out;
}

// isProblemBody says whether an error's body is one of TierPlan's problems: every one carries a
// status, a title or a type. A proxy's own page or an empty body is not one.
export function isProblemBody(body: unknown): boolean {
  if (!isRecord(body)) return false;
  return (
    typeof body.status === "number" ||
    typeof body.title === "string" ||
    typeof body.type === "string"
  );
}

// isNoAnswer is the one definition of a write whose answer says nothing of what it did: the
// connection dropped (status 0), a proxy stopped waiting (504), or a proxy could not get an
// answer through (502 or 503 without a problem body, which answered says). The server sees a
// sent write through, so none of these is a failure.
export function isNoAnswer(status: number, answered: boolean): boolean {
  if (status === 0 || status === 504) return true;
  return (status === 502 || status === 503) && !answered;
}
