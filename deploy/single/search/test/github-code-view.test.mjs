import assert from "node:assert/strict";
import test from "node:test";
import { createHash } from "node:crypto";
import { extractGitHubAPIFile, extractGitHubCodeView, githubFileAPIURL } from "../patches/github-code-view.mjs";

const sha = "a".repeat(40);
const github = "https://github.com/team/project";

test("a public root file can be read from the matching GitHub contents API", () => {
  const url = `${github}/blob/main/README.md`;
  const content = Buffer.from("# 真实正文\nUseful implementation.\n");
  const oid = createHash("sha1").update(`blob ${content.length}\0`).update(content).digest("hex");
  const file = { type: "file", path: "README.md", html_url: url, encoding: "base64",
    size: content.length, sha: oid, content: content.toString("base64") };
  assert.equal(githubFileAPIURL(url), "https://api.github.com/repos/team/project/contents/README.md?ref=main");
  const evidence = extractGitHubAPIFile(`\`\`\`json\n${JSON.stringify(file)}\n\`\`\``, url);
  assert.match(evidence, /Ref: main\nFile: README\.md/u);
  assert.ok(evidence.includes(`Source: ${url}`));
  assert.match(evidence, /# 真实正文\nUseful implementation\./u);

  for (const invalid of [
    { ...file, path: "OTHER.md" }, { ...file, html_url: `${github}/blob/other/README.md` },
    { ...file, size: content.length + 1 }, { ...file, sha: "a".repeat(40) },
    { ...file, type: "symlink" }, { ...file, encoding: "none" },
  ]) assert.equal(extractGitHubAPIFile(`\`\`\`json\n${JSON.stringify(invalid)}\n\`\`\``, url), "");
  for (const invalid of [
    "http://github.com/team/project/blob/main/README.md", "https://github.com.evil.test/team/project/blob/main/README.md",
    "https://user@github.com/team/project/blob/main/README.md", `${github}/blob/main/README.md?raw=1`,
    `${github}/blob/feature/topic/README.md`, `${github}/blob/main/%2e%2e`,
  ]) assert.equal(githubFileAPIURL(invalid), "");
});

test("repository roots and raw root files fall back to the matching official README", () => {
  const content = Buffer.from("# Verified README\nCapabilities.\n");
  const oid = createHash("sha1").update(`blob ${content.length}\0`).update(content).digest("hex");
  const htmlURL = `${github}/blob/main/README.md`;
  const file = { type: "file", path: "README.md", html_url: htmlURL, encoding: "base64",
    size: content.length, sha: oid, content: content.toString("base64") };
  const fenced = (value) => `\`\`\`json\n${JSON.stringify(value)}\n\`\`\``;
  for (const [url, api] of [
    [github, "https://api.github.com/repos/team/project/readme"],
    [`${github}/tree/main`, "https://api.github.com/repos/team/project/readme?ref=main"],
    ["https://raw.githubusercontent.com/team/project/main/README.md", "https://api.github.com/repos/team/project/contents/README.md?ref=main"],
  ]) {
    assert.equal(githubFileAPIURL(url), api);
    const result = extractGitHubAPIFile(fenced(file), url);
    assert.ok(result.includes(`Source: ${htmlURL}`));
    assert.ok(result.includes("# Verified README"));
    assert.equal(extractGitHubAPIFile(fenced({ ...file, html_url: "https://github.com/other/project/blob/main/README.md" }), url), "");
  }
  assert.equal(extractGitHubAPIFile(fenced({ ...file, path: "OTHER.md" }), github), "");
  assert.equal(extractGitHubAPIFile(fenced({ ...file, html_url: `${github}/blob/other/README.md` }), `${github}/tree/main`), "");
  for (const url of ["https://raw.githubusercontent.com.evil.test/team/project/main/README.md",
    "https://raw.githubusercontent.com/team/project/feature/topic/README.md", `${github}/tree/main/docs`]) {
    assert.equal(githubFileAPIURL(url), "");
  }
});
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
