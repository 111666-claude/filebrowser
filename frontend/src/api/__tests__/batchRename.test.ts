import { describe, it, expect, vi, beforeEach } from "vitest";

const mocks = vi.hoisted(() => {
  class MockStatusError extends Error {
    constructor(
      message: string,
      public status?: number
    ) {
      super(message);
      this.name = "StatusError";
    }
  }
  return { fetchURL: vi.fn(), MockStatusError };
});

vi.mock("@/api/utils", () => ({
  fetchURL: (...args: any[]) => mocks.fetchURL(...args),
  StatusError: mocks.MockStatusError,
}));

const { fetchURL, MockStatusError } = mocks;

import {
  previewBatchRename,
  commitBatchRename,
  type BatchRenamePlan,
} from "../batchRename";

const readyPlan: BatchRenamePlan = {
  dir: "/scans",
  ready: true,
  count: 2,
  actionable: 2,
  rows: [
    {
      index: 0,
      from: "/scans/a.pdf",
      to: "/scans/b.pdf",
      state: "ready",
      issues: [],
      identity: { ino: 11, size: 3, modified: "2026-01-01T00:00:00Z" },
    },
    {
      index: 1,
      from: "/scans/b.pdf",
      to: "/scans/a.pdf",
      state: "ready",
      issues: [],
      identity: { ino: 12, size: 3, modified: "2026-01-01T00:00:00Z" },
    },
  ],
};

describe("batch rename API client", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("previews a plan as JSON POST and returns the server plan", async () => {
    fetchURL.mockResolvedValue({
      status: 200,
      json: async () => readyPlan,
    });

    const req = {
      dir: "/scans",
      items: [
        { from: "/scans/a.pdf", to: "/scans/b.pdf" },
        { from: "/scans/b.pdf", to: "/scans/a.pdf" },
      ],
    };
    const plan = await previewBatchRename(req);

    expect(fetchURL).toHaveBeenCalledWith(
      "/api/resources/batch-rename/preview",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify(req),
      })
    );
    expect(plan.ready).toBe(true);
    expect(plan.rows).toHaveLength(2);
  });

  it("commits the previewed items with identities and unwraps the success response", async () => {
    const result = {
      ok: true,
      dir: "/scans",
      renamed: 2,
      rows: readyPlan.rows.map((r) => ({ ...r, state: "renamed" as const })),
    };
    fetchURL.mockResolvedValue({
      status: 200,
      json: async () => result,
    });

    const outcome = await commitBatchRename({
      dir: readyPlan.dir,
      items: readyPlan.rows.map((r) => ({
        from: r.from,
        to: r.to,
        identity: r.identity,
      })),
    });

    expect(outcome.ok).toBe(true);
    if (outcome.ok) {
      expect(outcome.result.renamed).toBe(2);
      expect(outcome.result.rows[0].state).toBe("renamed");
    }
    const [url, opts] = fetchURL.mock.calls[0];
    expect(url).toBe("/api/resources/batch-rename/commit");
    expect(opts.method).toBe("POST");
    const sent = JSON.parse(opts.body);
    expect(sent.items[0].identity.ino).toBe(11);
  });

  it("turns a 409 conflict payload into a non-ok outcome carrying the fresh plan", async () => {
    const stalePlan: BatchRenamePlan = {
      ...readyPlan,
      ready: false,
      rows: [
        {
          ...readyPlan.rows[0],
          state: "blocked",
          issues: [
            {
              code: "source_missing",
              message: "source file no longer exists",
              index: 0,
              path: "/scans/a.pdf",
            },
          ],
        },
        readyPlan.rows[1],
      ],
    };
    fetchURL.mockRejectedValue(
      new MockStatusError(JSON.stringify(stalePlan), 409)
    );

    const outcome = await commitBatchRename({
      dir: "/scans",
      items: [],
    });

    expect(outcome.ok).toBe(false);
    if (!outcome.ok) {
      expect(outcome.plan.ready).toBe(false);
      expect(outcome.plan.rows[0].issues[0].code).toBe("source_missing");
    }
  });

  it("rethrows non-409 failures for the global error toast", async () => {
    fetchURL.mockRejectedValue(
      new MockStatusError("500 Internal Server Error", 500)
    );
    await expect(commitBatchRename({ dir: "/", items: [] })).rejects.toThrow(
      "500 Internal Server Error"
    );
  });
});
