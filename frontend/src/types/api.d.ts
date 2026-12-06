type ApiMethod = "GET" | "POST" | "PUT" | "DELETE" | "PATCH";

type ApiContent =
  | Blob
  | File
  | Pick<ReadableStreamDefaultReader<any>, "read">
  | "";

interface ApiOpts {
  method?: ApiMethod;
  headers?: object;
  body?: any;
  signal?: AbortSignal;
}

interface TusSettings {
  retryCount: number;
  chunkSize: number;
}

type ChecksumAlg = "md5" | "sha1" | "sha256" | "sha512";

interface Share {
  hash: string;
  path: string;
  expire?: any;
  userID?: number;
  hasPassword?: boolean;
  username?: string;
  // Optional recipient allow-list. When recipientRestricted is true, only the
  // listed registered user IDs may read the share; an empty array denies all
  // accounts. Absent/false means the legacy link+password behavior.
  recipients?: number[];
  recipientRestricted?: boolean;
}

interface SearchParams {
  [key: string]: string;
}
