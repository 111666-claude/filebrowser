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
  dropOnly?: boolean;
  maxFileSize?: number;
  allowExtensions?: string[];
}

interface DropInfo {
  hash: string;
  name: string;
  hasPassword: boolean;
  expire: number;
  maxFileSize: number;
  allowExtensions: string[];
}

interface SearchParams {
  [key: string]: string;
}
