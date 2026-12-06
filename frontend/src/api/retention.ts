import { fetchJSON, fetchURL } from "./utils";

export interface RetentionLock {
  id: string;
  userID: number;
  path: string;
  expiresAt: string;
  createdBy: string;
  reason?: string;
}

export interface RetentionEvent {
  time: string;
  action: "lock" | "extend" | "unlock";
  userID: number;
  actorID: number;
  actorUsername: string;
  path: string;
  lockID: string;
  expiresAt?: string;
  reason?: string;
  early?: boolean;
}

export interface RetentionState {
  locks: RetentionLock[];
  events: RetentionEvent[];
}

export function get() {
  return fetchJSON<RetentionState>(`/api/retention`, {});
}

export async function lock(
  userID: number,
  path: string,
  expiresAt: string,
  reason: string,
) {
  await fetchURL(`/api/retention`, {
    method: "POST",
    body: JSON.stringify({ userID, path, expiresAt, reason }),
  });
}

export async function release(id: string) {
  await fetchURL(`/api/retention/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}
