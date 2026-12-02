import { fetchURL, removePrefix, StatusError } from "./utils";
import url from "../utils/url";

// SearchStreamItem is one result frame: {"dir": bool, "path": string}.
// The endpoint also emits bare newlines as heartbeats and, when a traversal
// fails after the stream has started, a terminal error frame:
// {"error": string, "code": string, "incomplete": true}.
interface SearchStreamItem {
  dir: boolean;
  path: string;
}

interface SearchErrorFrame {
  error: string;
  code?: string;
  incomplete: boolean;
}

function isSearchErrorFrame(value: unknown): value is SearchErrorFrame {
  return (
    typeof value === "object" &&
    value !== null &&
    (value as SearchErrorFrame).incomplete === true &&
    typeof (value as SearchErrorFrame).error === "string"
  );
}

// processSearchLine decodes one newline-delimited stream line. Empty lines are
// heartbeats and are ignored. A terminal error frame rejects the search so the
// caller reports the result set as incomplete instead of rendering a bogus
// result. Result frames get their client URL attached and are handed to the
// callback.
function processSearchLine(
  line: string,
  base: string,
  callback: (item: ResourceItem) => void
): void {
  if (!line) {
    return;
  }

  const parsed: unknown = JSON.parse(line);
  if (isSearchErrorFrame(parsed)) {
    throw new StatusError(parsed.error || "Search results are incomplete");
  }

  const frame = parsed as SearchStreamItem;
  const item = parsed as ResourceItem;
  item.url = `/files${base}` + url.encodePath(frame.path);
  if (item.isDir) {
    item.url += "/";
  }
  callback(item);
}

export default async function search(
  base: string,
  query: string,
  signal: AbortSignal,
  callback: (item: ResourceItem) => void
) {
  base = removePrefix(base);
  query = encodeURIComponent(query);

  if (!base.endsWith("/")) {
    base += "/";
  }

  const res = await fetchURL(`/api/search${base}?query=${query}`, { signal });
  if (!res.body) {
    throw new StatusError("000 No connection", 0);
  }
  try {
    // Try streaming approach first (modern browsers)
    if (res.body && typeof res.body.pipeThrough === "function") {
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      let buffer = "";
      try {
        while (true) {
          const { done, value } = await reader.read();
          if (value) {
            buffer += value;
          }
          const lines = buffer.split(/\n/);
          let lastLine = lines.pop();
          // Save incomplete last line
          if (!lastLine) {
            lastLine = "";
          }
          buffer = lastLine;

          for (const line of lines) {
            processSearchLine(line, base, callback);
          }
          if (done) {
            // The server terminates the stream with the final newline, so a
            // trailing buffered line (if any) is a complete frame.
            if (buffer) {
              processSearchLine(buffer, base, callback);
            }
            break;
          }
        }
      } finally {
        // Release the reader; if we aborted early on an error frame this also
        // lets the underlying response stream be torn down promptly.
        reader.cancel().catch(() => {});
      }
    } else {
      // Fallback for browsers without streaming support (e.g., Safari)
      const text = await res.text();
      const lines = text.split(/\n/);
      for (const line of lines) {
        processSearchLine(line, base, callback);
      }
    }
  } catch (e) {
    // Check if the error is an intentional cancellation
    if (e instanceof Error && e.name === "AbortError") {
      throw new StatusError("000 No connection", 0, true);
    }
    throw e;
  }
}
