import { parse } from "node-html-parser";

// Prefer an explicitly marked article only when there is exactly one. Do not
// reduce arbitrary main regions (documentation layouts, comparison pages or
// lists) to a guessed subset. Never perform another request or execute scripts.
export function extractArticleHTML(html) {
  if (typeof html !== "string" || html.length > 512 * 1024 || !/<article[\s>]/iu.test(html)) return "";
  try {
    const root = parse(html);
    const articles = root.querySelectorAll("article");
    if (articles.length !== 1) return "";
    const article = articles[0];
    if (article.closest("aside, nav, footer, [hidden], [aria-hidden='true']")) return "";
    const outside = root.querySelectorAll("main").filter((main) => !main.querySelector("article"));
    if (outside.length) return "";
    for (const node of article.querySelectorAll("nav, script, style, template, [hidden], [aria-hidden='true']")) node.remove();
    // A stub / login notice must not replace the original text.
    if (article.text.trim().length < 120 || !article.querySelector("p, pre, table")) return "";
    return article.outerHTML;
  } catch {
    // Parser errors are not page-read successes. Preserve the existing reader
    // and its normal error behavior instead of claiming content was extracted.
    return "";
  }
}
