import { afterEach, describe, expect, it, vi } from "vitest";
import search from "../search";

// The search module pulls in the auth/pinia stack through ./utils; stub those
// boundaries so the test exercises the real fetchURL + stream parsing path.
vi.mock("@/stores/auth", () => ({
  useAuthStore: () => ({ jwt: "test-jwt" }),
}));
vi.mock("@/utils/auth", () => ({ renew: vi.fn(), logout: vi.fn() }));
vi.mock("@/utils/constants", () => ({ baseURL: "" }));

function stringStreamResponse(body: string, init?: ResponseInit): Response {
  const encoder = new TextEncoder();
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(encoder.encode(body));
      controller.close();
    },
  });
  return new Response(stream, { status: 200, ...init });
}

describe("api/search stream error handling", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("delivers result frames and ignores bare newline heartbeats", async () => {
    const body =
      '{"dir":false,"path":"aaa-match.txt"}\n\n{"dir":true,"path":"dir-match"}\n';
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => stringStreamResponse(body))
    );

    const items: Array<{ path: string; url: string }> = [];
    await search("/files/", "match", new AbortController().signal, (item) =>
      items.push(item as never)
    );

    expect(items).toHaveLength(2);
    expect(items[0].path).toBe("aaa-match.txt");
    expect(items[0].url).toBe("/files/aaa-match.txt");
    expect(items[1].path).toBe("dir-match");
  });

  it("rejects with a recognizable error after the terminal incomplete frame while keeping earlier results", async () => {
    const body =
      '{"dir":false,"path":"aaa-match.txt"}\n' +
      '{"error":"open /bad: permission denied","code":"permission_denied","incomplete":true}\n';
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => stringStreamResponse(body))
    );

    const items: Array<{ path: string; url: string }> = [];
    await expect(
      search("/files/", "match", new AbortController().signal, (item) =>
        items.push(item as never)
      )
    ).rejects.toMatchObject({
      name: "StatusError",
      message: "open /bad: permission denied",
    });

    // The partial result streamed before the failure is still handed to the
    // caller; the rejection lets the UI report the search as incomplete.
    expect(items).toHaveLength(1);
    expect(items[0].path).toBe("aaa-match.txt");
    expect(items[0].url).toBe("/files/aaa-match.txt");
  });

  it("maps a pre-stream 404 response to a StatusError with the status", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("404 Not Found\n", { status: 404 }))
    );

    await expect(
      search("/files/deleted-dir/", "x", new AbortController().signal, () => {})
    ).rejects.toMatchObject({ name: "StatusError", status: 404 });
  });

  it("treats an aborted fetch as a canceled search rather than a stream error", async () => {
    const controller = new AbortController();
    controller.abort();
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => {
        throw new DOMException("The operation was aborted.", "AbortError");
      })
    );

    await expect(
      search("/files/", "x", controller.signal, () => {})
    ).rejects.toMatchObject({ name: "StatusError", is_canceled: true });
  });
});
