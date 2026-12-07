import { fetchURL, StatusError } from "./utils";

// Batch rename API (same-directory ordinary files, preview + confirm).
//
// The backend validates the whole plan on preview and again on commit, and
// echoes a per-source identity so a change made out of band between the two
// calls rejects the commit.

export interface BatchFileIdentity {
  dev?: number;
  ino?: number;
  size: number;
  modified: string;
}

export interface BatchRenameItem {
  from: string;
  to: string;
  identity?: BatchFileIdentity | null;
}

export interface BatchRenameRequest {
  dir: string;
  items: BatchRenameItem[];
}

export type BatchRenameIssueCode =
  | "invalid_name"
  | "outside_directory"
  | "source_missing"
  | "source_not_regular"
  | "permission_denied"
  | "duplicate_source"
  | "duplicate_target"
  | "target_conflict"
  | "identity_mismatch"
  | "stat_failed"
  | "too_many_items"
  | "empty_batch"
  | "invalid_request_body";

export interface BatchRenameIssue {
  code: BatchRenameIssueCode | string;
  message: string;
  index: number;
  path?: string;
}

export type BatchRenameRowState = "ready" | "blocked" | "unchanged" | "renamed";

export interface BatchRenameRow {
  index: number;
  from: string;
  to: string;
  state: BatchRenameRowState;
  issues: BatchRenameIssue[];
  identity?: BatchFileIdentity | null;
}

export interface BatchRenamePlan {
  dir: string;
  ready: boolean;
  count: number;
  actionable: number;
  rows: BatchRenameRow[];
  issues?: BatchRenameIssue[];
}

export interface BatchRenameCommitResponse {
  ok: boolean;
  dir: string;
  renamed: number;
  rows: BatchRenameRow[];
}

export type BatchRenameCommitOutcome =
  | { ok: true; result: BatchRenameCommitResponse }
  | { ok: false; plan: BatchRenamePlan };

const PREVIEW_URL = "/api/resources/batch-rename/preview";
const COMMIT_URL = "/api/resources/batch-rename/commit";

function jsonHeaders(): HeadersInit {
  return { "Content-Type": "application/json" };
}

export async function previewBatchRename(
  req: BatchRenameRequest
): Promise<BatchRenamePlan> {
  const res = await fetchURL(PREVIEW_URL, {
    method: "POST",
    headers: jsonHeaders(),
    body: JSON.stringify(req),
  });
  return (await res.json()) as BatchRenamePlan;
}

export async function commitBatchRename(
  req: BatchRenameRequest
): Promise<BatchRenameCommitOutcome> {
  try {
    const res = await fetchURL(COMMIT_URL, {
      method: "POST",
      headers: jsonHeaders(),
      body: JSON.stringify(req),
    });
    return {
      ok: true,
      result: (await res.json()) as BatchRenameCommitResponse,
    };
  } catch (e) {
    // A re-validation failure at commit is answered with 409 + the fresh
    // plan JSON; fetchURL turns non-2xx into a StatusError whose message is
    // the response body. Surface the plan so the modal can show the new
    // conflicts instead of a generic toast.
    if (e instanceof StatusError && e.status === 409) {
      try {
        return { ok: false, plan: JSON.parse(e.message) as BatchRenamePlan };
      } catch {
        // fall through to the original error
      }
    }
    throw e;
  }
}
