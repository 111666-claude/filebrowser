import { fetchURL, fetchJSON, removePrefix, createURL } from "./utils";

export async function list() {
  return fetchJSON<Share[]>("/api/shares");
}

export async function get(url: string) {
  url = removePrefix(url);
  return fetchJSON<Share>(`/api/share${url}`);
}

export async function remove(hash: string) {
  await fetchURL(`/api/share/${hash}`, {
    method: "DELETE",
  });
}

export async function create(
  url: string,
  password = "",
  expires = "",
  unit = "hours",
  dropOptions: Partial<
    Pick<Share, "dropOnly" | "maxFileSize" | "allowExtensions">
  > = {}
) {
  url = removePrefix(url);
  url = `/api/share${url}`;
  if (expires !== "") {
    url += `?expires=${expires}&unit=${unit}`;
  }

  const body = JSON.stringify({
    password: password,
    expires: expires.toString(), // backend expects string not number
    unit: unit,
    dropOnly: dropOptions.dropOnly ?? false,
    maxFileSize: dropOptions.maxFileSize ?? 0,
    allowExtensions: dropOptions.allowExtensions ?? [],
  });

  return fetchJSON<Share>(url, {
    method: "POST",
    body: body,
  });
}

export function getShareURL(share: Share) {
  return createURL("share/" + share.hash, {});
}
