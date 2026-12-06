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
  recipients?: number[]
) {
  url = removePrefix(url);
  url = `/api/share${url}`;
  if (expires !== "") {
    url += `?expires=${expires}&unit=${unit}`;
  }
  const body: Record<string, unknown> = {};
  if (password != "" || expires !== "" || unit !== "hours") {
    body.password = password;
    body.expires = expires.toString(); // backend expects string not number
    body.unit = unit;
  }
  // A non-empty recipient list turns the share into a recipient-restricted
  // share. An omitted/empty list keeps the legacy open link behavior.
  if (recipients && recipients.length > 0) {
    body.recipients = recipients;
  }
  return fetchJSON(url, {
    method: "POST",
    body: JSON.stringify(body),
  });
}

// Replaces a share's recipient allow-list. Pass an array (possibly empty) to
// set the list (empty = no account is authorized), or null to remove the
// restriction and restore the legacy link+password behavior.
export async function updateRecipients(
  hash: string,
  recipients: number[] | null
) {
  return fetchJSON<Share>(`/api/share/${hash}`, {
    method: "PUT",
    body: JSON.stringify({ recipients }),
  });
}

export function getShareURL(share: Share) {
  return createURL("share/" + share.hash, {});
}
