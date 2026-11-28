import assert from "node:assert/strict";
import test from "node:test";
import { extractGitHubCodeView } from "../patches/github-code-view.mjs";

const sha = "a".repeat(40);
const github = "https://github.com/team/project";
const makePayload = (name = "release") => ({
  codeViewLayoutRoute: {
    repo: { name: "project", ownerLogin: "team", public: true, private: false, token: "internal-token" },
    refInfo: { name, currentOid: sha },
  },
});
const html = (payload) => `<html><nav>${"navigation ".repeat(500)}</nav>
<script type="application/json" data-target="react-app.embeddedData">${JSON.stringify({ payload })}</script></html>`;
const tree = (payload, route = "codeViewTreeRoute", path = "/", items = []) => ({
  ...payload, [route]: { path, refInfo: payload.codeViewLayoutRoute.refInfo, tree: { items } },
});

test("returns branch-pinned source and paths before GitHub navigation", () => {
  const data = tree(makePayload(), undefined, "/", [
    { contentType: "directory", path: "src" }, { contentType: "file", path: "README.md" },
    { contentType: "file", path: "../../escape" }, { contentType: "symlink", path: "external" },
  ]);
  assert.equal(extractGitHubCodeView(html(data), `${github}/tree/release`), [
    "GitHub public repository: team/project",
    "Ref: release",
    `Commit: ${sha}`,
    "Directory: /",
    `Source: ${github}/tree/${sha}`,
    `README: ${github}/blob/${sha}/README.md`,
    "",
    "Entries (first 2 on this page):",
    "- directory: src", "- file: README.md",
  ].join("\n"));
  const main = tree(makePayload("main"), "codeViewRepoRoute");
  assert.match(extractGitHubCodeView(html(main), github), /Ref: main/u);
});

test("returns actual raw source from the exact file instead of the rendered shell", () => {
  const payload = makePayload("refs/heads/release");
  payload.codeViewBlobLayoutRoute = { path: "docs/你好.md", refInfo: payload.codeViewLayoutRoute.refInfo };
  payload["codeViewBlobLayoutRoute.StyledBlob"] = { rawLines: ["# 真实正文", "Useful implementation."], privateField: "internal-token" };
  const evidence = extractGitHubCodeView(html(payload), `${github}/blob/refs/heads/release/docs/%E4%BD%A0%E5%A5%BD.md`);
  assert.match(evidence, /File: docs\/你好\.md/u);
  assert.ok(evidence.includes(`${github}/blob/${sha}/docs/%E4%BD%A0%E5%A5%BD.md`));
  assert.match(evidence, /# 真实正文\nUseful implementation\./u);
  assert.doesNotMatch(evidence, /navigation|internal-token/u);
});

test("ignores lookalikes, unbound or mismatched page data, and unusable file views", () => {
  const data = tree(makePayload());
  for (const url of [
    undefined, "http://github.com/team/project/tree/release", "https://github.com.evil.invalid/team/project/tree/release",
    "https://user@github.com/team/project/tree/release", "https://github.com/other/project/tree/release",
    `${github}/tree/main`, `${github}/tree/release/different-path`, `${github}/issues/20`,
  ]) assert.equal(extractGitHubCodeView(html(data), url), "");
  const privateData = tree(makePayload());
  privateData.codeViewLayoutRoute.repo.private = true;
  assert.equal(extractGitHubCodeView(html(privateData), `${github}/tree/release`), "");
  const wrongDigest = tree(makePayload());
  wrongDigest.codeViewLayoutRoute.refInfo = { name: "release", currentOid: "b".repeat(40) };
  assert.equal(extractGitHubCodeView(html(wrongDigest), `${github}/tree/release`), "");
  const noRaw = makePayload();
  noRaw.codeViewBlobLayoutRoute = { path: "README.md", refInfo: noRaw.codeViewLayoutRoute.refInfo };
  assert.equal(extractGitHubCodeView(html(noRaw), `${github}/blob/release/README.md`), "");
  assert.equal(extractGitHubCodeView('<script type="application/json" data-target="react-app.embeddedData">{</script>', github), "");
});

test("bounds extracted code and preserves valid Unicode", () => {
  const payload = makePayload();
  payload.codeViewBlobLayoutRoute = { path: "README.md", refInfo: payload.codeViewLayoutRoute.refInfo };
  payload["codeViewBlobLayoutRoute.StyledBlob"] = { rawLines: ["x".repeat(23999) + "🙂" + "x"] };
  const evidence = extractGitHubCodeView(html(payload), `${github}/blob/release/README.md`);
  assert.match(evidence, /This source view was shortened/u);
  assert.ok(evidence.isWellFormed());
  assert.ok(evidence.length < 24500);
});
