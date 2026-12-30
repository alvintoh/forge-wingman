/**
 * postJSON posts body as JSON; a signal, when given, ends a request still open, and keepalive lets
 * the request outlive the page.
 */
export function postJSON(
  path: string,
  body: Record<string, unknown>,
  signal?: AbortSignal,
  keepalive = false,
): Promise<Response> {
  return fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
    keepalive,
  });
}
