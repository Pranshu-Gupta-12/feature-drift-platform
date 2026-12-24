// Task 39E (ADR-0033): a chosen file goes straight to object storage with
// the temporary link createBatchUploadFile returned, never through the API.
// This is the dashboard's one request to another origin; the page's
// Content-Security-Policy must name that origin (UPLOAD_STORAGE_ORIGIN).

export type PutResult = { kind: "ok" } | { kind: "refused"; status: number } | { kind: "network" };

/** PUTs the file with nothing but the link: no cookie, no referrer, no type. */
export async function putFile(link: string, file: Blob): Promise<PutResult> {
  try {
    const url = new URL(link);
    if (url.protocol !== "https:" && url.protocol !== "http:") return { kind: "network" };
    const res = await globalThis.fetch(url.toString(), { method: "PUT", body: file.slice(0, file.size, ""), credentials: "omit", referrerPolicy: "no-referrer" });
    return res.ok ? { kind: "ok" } : { kind: "refused", status: res.status };
  } catch {
    return { kind: "network" };
  }
}
