// Edge feature endpoints of a service (contract v47 section 5.4) and the
// signing keys (stored credentials of kind edge.url_signing, section 9.4).

import { api, ApiError } from "../../api/client";
import { credentials, type Reauth, type StoredCredential } from "../../cloud/credentialsApi";
import { CREDENTIAL_KIND_URL_SIGNING, type AccessLogLine, type AccessLogList, type EdgeCheck, type EdgeCheckRequest, type SignedLink, type SignedLinkRequest } from "./types";

const enc = encodeURIComponent;

/** Lines of a JSON-lines body; a line that is not an object is skipped. */
export function parseLogLines(text: string): AccessLogLine[] {
  const out: AccessLogLine[] = [];
  for (const l of text.split("\n")) {
    if (!l.trim()) continue;
    try {
      const v: unknown = JSON.parse(l);
      if (v && typeof v === "object" && !Array.isArray(v)) out.push(v as AccessLogLine);
    } catch {
      // A line cut off by the tail: not shown.
    }
  }
  return out;
}

export const edgeApi = {
  /** Signing keys this user may see (metadata only; key material is never returned). */
  signingKeys: (): Promise<StoredCredential[]> => credentials.list(CREDENTIAL_KIND_URL_SIGNING),
  /** Stores key (base64url, 32 to 64 bytes) under name. Needs the user's password, and an MFA code when enabled. */
  createSigningKey: (name: string, key: string, reauth: Reauth): Promise<StoredCredential> => credentials.create(CREDENTIAL_KIND_URL_SIGNING, name, { key }, reauth),

  /** A signed link, made by the controller with the service's first key. The answer is never cached. */
  async signedLink(serviceId: string, req: SignedLinkRequest): Promise<SignedLink> {
    return (await api.request<SignedLink>("POST", `/api/v1/services/${enc(serviceId)}/signed-links`, { body: { schema: "eridian.signed_link_request/v1", ...req } })).data;
  },
  /** What an edge would do with a request. Runs on the controller; contacts no edge and writes nothing. */
  async check(serviceId: string, req: EdgeCheckRequest, signal?: AbortSignal): Promise<EdgeCheck> {
    return (
      await api.request<EdgeCheck>("POST", `/api/v1/services/${enc(serviceId)}/edge-check`, {
        body: { schema: "eridian.edge_check_request/v1", ...req },
        ...(signal ? { signal } : {}),
      })
    ).data;
  },
  /** Log files per edge. */
  accessLog: (serviceId: string, signal?: AbortSignal) => api.get<AccessLogList>(`/api/v1/services/${enc(serviceId)}/access-log`, { timeoutMs: 30_000, ...(signal ? { signal } : {}) }),
  /** Where a whole log file downloads from (a link the browser follows with the session cookie). */
  accessLogFileUrl: (serviceId: string, nodeId: string, file: string) => api.url(`/api/v1/services/${enc(serviceId)}/access-log/content`, { node_id: nodeId, file }),
  /** The last n lines (1 to 1000) one edge wrote. The body is JSON lines, not a JSON document. */
  async accessLogTail(serviceId: string, nodeId: string, n: number, signal?: AbortSignal): Promise<AccessLogLine[]> {
    const path = `/api/v1/services/${enc(serviceId)}/access-log/content`;
    let res: Response;
    try {
      res = await fetch(api.url(path, { node_id: nodeId, tail: n }), {
        headers: { Accept: "application/x-ndjson, application/json" },
        credentials: "same-origin",
        cache: "no-store",
        ...(signal ? { signal } : {}),
      });
    } catch (cause) {
      throw new ApiError(signal?.aborted ? "canceled" : "unavailable", signal?.aborted ? "canceled" : "controller unreachable", 0, { cause });
    }
    const text = await res.text();
    if (!res.ok) {
      let message = `the log could not be read (HTTP ${res.status})`;
      let code = "internal";
      try {
        const e = JSON.parse(text) as { error?: { code?: string; message?: string }; code?: string; message?: string };
        message = e.error?.message ?? e.message ?? message;
        code = e.error?.code ?? e.code ?? code;
      } catch {
        // Not a JSON error body.
      }
      throw new ApiError(code, message, res.status);
    }
    return parseLogLines(text);
  },
};
