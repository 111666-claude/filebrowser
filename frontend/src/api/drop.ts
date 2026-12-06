import { fetchURL } from "./utils";

// Drop-off (upload-only) public shares. These endpoints never send an X-Auth
// header: the visitor holds only the link, optionally plus the share password.

export async function info(hash: string, password = "") {
  const res = await fetchURL(
    `/api/public/drop/${hash}`,
    {
      headers: { "X-SHARE-PASSWORD": encodeURIComponent(password) },
    },
    false
  );
  return (await res.json()) as DropInfo;
}

export interface DropUploadOptions {
  password?: string;
  onProgress?: (loaded: number, total: number) => void;
}

// upload streams a single file to a drop-off link. The file name travels in a
// percent-encoded X-File-Name header because header values must stay ASCII;
// the body is the raw file content, so no multipart boundary parsing happens
// server-side. Conflict (409) and limit (413) responses reject with a
// StatusError carrying the server status.
export function upload(
  hash: string,
  file: File,
  opts: DropUploadOptions = {}
): Promise<{ name: string; size: number }> {
  return new Promise((resolve, reject) => {
    const request = new XMLHttpRequest();
    request.open("POST", `/api/public/drop/${hash}`, true);
    // encodeURIComponent emits percent escapes (never "+"), matching the
    // server's url.PathUnescape, so spaces and "+" round-trip correctly.
    request.setRequestHeader("X-File-Name", encodeURIComponent(file.name));
    if (opts.password) {
      request.setRequestHeader(
        "X-SHARE-PASSWORD",
        encodeURIComponent(opts.password)
      );
    }

    if (typeof opts.onProgress === "function") {
      request.upload.onprogress = (e) => opts.onProgress!(e.loaded, e.total);
    }

    request.onload = () => {
      if (request.status === 200) {
        try {
          resolve(JSON.parse(request.responseText));
        } catch (e) {
          reject(e);
        }
      } else {
        reject(new Error(request.status.toString()));
      }
    };
    request.onerror = () => reject(new Error("001 Connection aborted"));

    request.send(file);
  });
}
