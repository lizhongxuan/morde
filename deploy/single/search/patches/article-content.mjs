import { parse } from "node-html-parser";

// MORDE_DATED_NEWS_CONTENT_V1: distinguishes this reader from the older article-only helper.
const HIDDEN_CONTENT = "aside, nav, footer, script, style, template, [hidden], [aria-hidden='true']";
const ARTICLE_CONTAINER = /article|content|news|post|story/iu;
const VISIBLE_DATE = /(?:19|20)\d{2}\s*[-/.年]\s*\d{1,2}\s*[-/.月]\s*\d{1,2}/u;

function datedArticleContainer(root) {
  const headings = root.querySelectorAll("h1");
  if (headings.length > 32) return "";
  const mains = root.querySelectorAll("main");
  const candidates = [];
  let attempts = 0;
  for (const heading of headings) {
    if (heading.closest(HIDDEN_CONTENT)) continue;
    let parent = heading.parentNode;
    for (let depth = 0; parent?.rawTagName && depth < 16; depth += 1, parent = parent.parentNode) {
      const tag = parent.rawTagName.toLowerCase();
      if (tag === "body" || tag === "html" || parent.closest(HIDDEN_CONTENT)) break;
      if (tag === "header") continue;
      const identity = `${parent.getAttribute("class") ?? ""} ${parent.getAttribute("id") ?? ""}`;
      if (tag !== "main" && !ARTICLE_CONTAINER.test(identity)) continue;
      if (mains.some((main) => main !== parent && parent.closest("main") !== main)) continue;
      const html = parent.outerHTML;
      if (++attempts > 32 || html.length > 128 * 1024) return "";
      if (parent.querySelectorAll("p").length < 2 || !VISIBLE_DATE.test(parent.text)) continue;

      const copy = parse(html);
      for (const node of copy.querySelectorAll(HIDDEN_CONTENT)) node.remove();
      const paragraphs = copy.querySelectorAll("p").filter((node) => node.text.trim().length >= 40);
      if (copy.querySelectorAll("h1").length !== 1 || paragraphs.length < 2 || !VISIBLE_DATE.test(copy.text)) continue;
      candidates.push(copy.firstChild.outerHTML);
      break;
    }
  }
  return candidates.length === 1 ? candidates[0] : "";
}

// Prefer one explicit article, or one dated headline with substantive body paragraphs.
// Preserve ambiguous layouts, and never perform another request or execute scripts.
export function extractArticleHTML(html) {
  if (typeof html !== "string" || html.length > 512 * 1024 || !/<(?:article|h1)[\s>]/iu.test(html)) return "";
  try {
    const root = parse(html);
    const articles = root.querySelectorAll("article");
    if (articles.length === 0) return datedArticleContainer(root);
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
