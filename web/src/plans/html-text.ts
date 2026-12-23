/** texts is the text inside every `<tag attrs...>` element in an HTML string. */
export function texts(html: string, tag: string, attrs = ""): string[] {
  return [...html.matchAll(new RegExp(`<${tag}${attrs}[^>]*>(.*?)</${tag}>`, "g"))].map((m) =>
    (m[1] ?? "").replace(/<[^>]*>/g, ""),
  );
}
