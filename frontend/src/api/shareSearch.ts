import { fetchURL } from "./utils";
import { encodePath } from "@/utils/url";

export interface ShareSearchHit {
  path: string;
  name: string;
  dir: boolean;
  isSymlink?: boolean;
  size: number;
  modified: string;
}

export interface ShareSearchReport {
  query: string;
  count: number;
  truncated: boolean;
  depthLimit: number;
  hitLimit: number;
  items: ShareSearchHit[];
}

export interface ShareSearchOptions {
  password?: string;
  token?: string;
  signal?: AbortSignal;
}

// searchShare queries the controlled, read-only subtree search of a directory
// share. Authentication uses the same X-SHARE-PASSWORD header / token query
// parameter as the rest of the public share API. The returned paths are
// relative to the share root and can be turned into /share/<hash>/<path>
// links.
export async function searchShare(
  hash: string,
  query: string,
  opts: ShareSearchOptions = {}
): Promise<ShareSearchReport> {
  const params = new URLSearchParams({ query });
  if (opts.token) {
    params.set("token", opts.token);
  }

  const headers: Record<string, string> = {};
  if (opts.password) {
    headers["X-SHARE-PASSWORD"] = encodeURIComponent(opts.password);
  }

  const res = await fetchURL(
    `/api/public/share/${encodeURIComponent(hash)}/search?${params.toString()}`,
    { headers, signal: opts.signal },
    false
  );

  return (await res.json()) as ShareSearchReport;
}

// shareResultURL builds the in-app share route for a hit. Directories get a
// trailing slash so the Share view lists them.
export function shareResultURL(hash: string, hit: ShareSearchHit): string {
  let url = `/share/${encodeURIComponent(hash)}/${encodePath(hit.path)}`;
  if (hit.dir && !url.endsWith("/")) {
    url += "/";
  }
  return url;
}
