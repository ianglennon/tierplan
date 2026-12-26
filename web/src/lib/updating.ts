// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

export function isPaused(): boolean {
  return false;
}

export function usePaused(): boolean {
  return false;
}

export async function reportAnswer(
  _request: { method: string; url: string },
  _response: Response,
): Promise<void> {}

export function onChangeRefused(_fn: () => void): () => void {
  return () => {};
}

export function resetUpdatingForTests(): void {}
