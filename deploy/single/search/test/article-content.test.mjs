import assert from "node:assert/strict";
import test from "node:test";
import { extractArticleHTML } from "../patches/article-content.mjs";

const paragraph = "This synthetic news paragraph contains enough source content to check that the article reader returns the actual body. ";
const story = `<div class="content_maincontent_more"><h1>News headline</h1>
  <div>2026年11月30日 15:19 来源：示例</div>
  <div class="story-body"><p>${paragraph.repeat(2)}</p><p>${paragraph.repeat(2)}</p></div>
  <div hidden>Hidden content</div></div>`;

test("extracts a dated news story when the publisher uses divs instead of article", () => {
  const page = `<header><h1>Site title</h1></header><nav>Site navigation</nav>${story}<footer>Site footer</footer>`;
  const result = extractArticleHTML(page);
  assert.match(result, /News headline/u);
  assert.match(result, /2026年11月30日/u);
  assert.match(result, /synthetic news paragraph/u);
  assert.doesNotMatch(result, /Site navigation|Site footer|Hidden content/u);
});

test("keeps an article header inside the identified story", () => {
  const wrapped = story.replace("<h1>News headline</h1>", `<header class="article-header"><h1>News headline</h1>
    <div>2026-11-30</div><p>${paragraph}</p><p>${paragraph}</p></header>`);
  const result = extractArticleHTML(wrapped);
  assert.match(result, /News headline/u);
  assert.match(result, /story-body/u);
});

test("does not guess when dated stories are ambiguous or hidden", () => {
  assert.equal(extractArticleHTML(`${story}${story}`), "");
  assert.equal(extractArticleHTML(`<aside>${story}</aside>`), "");
  assert.equal(extractArticleHTML(story.replace("2026年11月30日", "today")), "");
  assert.equal(extractArticleHTML(story.replace("2026年11月30日", "<span hidden>2026年11月30日</span>")), "");
  assert.equal(extractArticleHTML(`${story}<main>Other main content</main>`), "");
  assert.equal(extractArticleHTML(`${"<h1>Other heading</h1>".repeat(33)}${story}`), "");
});

test("bounds extraction work for untrusted nested or oversized content", () => {
  const nested = `<div class="content">${'<div class="content">'.repeat(33)}<h1>Title</h1>${"</div>".repeat(33)}
    <div>2026-11-30</div><p>${paragraph}</p><p>${paragraph}</p></div>`;
  assert.equal(extractArticleHTML(nested), "");
  assert.equal(extractArticleHTML(story.replace(paragraph.repeat(2), paragraph.repeat(1500))), "");
});
