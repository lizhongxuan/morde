import { createHash } from "node:crypto";

// GitHub's public HTML code view includes a small, typed JSON projection. Use
// only the fields needed for reading source; never return the whole payload
// (it also contains tokens and account/browser navigation data).
const MAX_HTML_CHARS = 1 << 20;
const MAX_CODE_CHARS = 24000;
const MAX_TREE_ITEMS = 100;
const SAFE_REPO_PART = /^[a-z0-9_.-]{1,100}$/iu;
const OID = /^[0-9a-f]{40}$/u;

function pathSegments(url) {
  try {
    const segments = url.pathname.replace(/^\//u, "").replace(/\/$/u, "").split("/").map(decodeURIComponent);
    if (segments.some((part) => !part || part === "." || part === ".." || /[\\\u0000-\u001f\u007f]/u.test(part))) return null;
    return segments;
  } catch {
    return null;
  }
}

// Only root files and single-segment refs can be mapped without guessing where
// a slash-containing GitHub ref ends and a file path begins.
function githubAPIRequest(rawURL) {
  let url;
  try { url = new URL(rawURL); } catch { return null; }
  if (url.username || url.password || url.search || url.hash) return null;
  const parts = pathSegments(url);
  if (!parts || parts.length < 2 || !parts.slice(0, 2).every((part) => SAFE_REPO_PART.test(part))) return null;
  const [owner, name] = parts;
  let ref = "", file = "";
  if (url.origin === "https://github.com" && parts.length === 2) {
    // The default-branch README is the useful source behind a repository root.
  } else if (url.origin === "https://github.com" && parts.length === 4 && parts[2] === "tree") {
    ref = parts[3];
  } else if (url.origin === "https://github.com" && parts.length === 5 && parts[2] === "blob") {
    ref = parts[3]; file = parts[4];
  } else if (url.origin === "https://raw.githubusercontent.com" && parts.length === 4) {
    ref = parts[2]; file = parts[3];
  } else {
    return null;
  }
  if ((ref && !SAFE_REPO_PART.test(ref)) || (file && !SAFE_REPO_PART.test(file))) return null;
  const api = new URL(`https://api.github.com/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}/${file ? `contents/${encodeURIComponent(file)}` : "readme"}`);
  if (ref) api.searchParams.set("ref", ref);
  return { owner, name, ref, file, apiURL: api.href };
}

export function githubFileAPIURL(rawURL) {
  return githubAPIRequest(rawURL)?.apiURL ?? "";
}

export function extractGitHubAPIFile(response, rawURL) {
  const requested = githubAPIRequest(rawURL);
  if (!requested || typeof response !== "string" || response.length > MAX_HTML_CHARS) return "";
  const fenced = /^```json\s*\n([\s\S]*?)\n```\s*$/u.exec(response);
  if (!fenced) return "";
  let file;
  try { file = JSON.parse(fenced[1]); } catch { return ""; }
  let source;
  try { source = new URL(file?.html_url); } catch { return ""; }
  const parts = pathSegments(source);
  if (source.origin !== "https://github.com" || source.username || source.password || source.search || source.hash ||
      !parts || parts.length !== 5 || parts[0].toLowerCase() !== requested.owner.toLowerCase() ||
      parts[1].toLowerCase() !== requested.name.toLowerCase() || parts[2] !== "blob" ||
      !SAFE_REPO_PART.test(parts[3]) || !SAFE_REPO_PART.test(parts[4]) ||
      (requested.ref && parts[3] !== requested.ref) || (requested.file && parts[4] !== requested.file) ||
      (!requested.file && !/^readme(?:\.[a-z0-9_-]+)?$/iu.test(parts[4]))) return "";
  const [, , , ref, path] = parts;
  if (file?.type !== "file" || file.path !== path || file.encoding !== "base64" ||
      !Number.isSafeInteger(file.size) || file.size < 1 || file.size > MAX_HTML_CHARS ||
      typeof file.content !== "string" || typeof file.sha !== "string" || !OID.test(file.sha)) return "";
  const encoded = file.content.replace(/\s/gu, "");
  if (!/^[A-Za-z0-9+/]*={0,2}$/u.test(encoded)) return "";
  const bytes = Buffer.from(encoded, "base64");
  if (bytes.length !== file.size || bytes.toString("base64") !== encoded ||
      createHash("sha1").update(`blob ${bytes.length}\0`).update(bytes).digest("hex") !== file.sha) return "";
  let content;
  try { content = new TextDecoder("utf-8", { fatal: true }).decode(bytes); } catch { return ""; }
  if (!content.trim() || content.includes("\0")) return "";
  const end = Math.min(content.length, MAX_CODE_CHARS);
  const safeEnd = end < content.length && /[\ud800-\udbff]/u.test(content[end - 1]) ? end - 1 : end;
  const truncated = safeEnd !== content.length ? "\n[This source view was shortened.]" : "";
  return `GitHub public repository: ${requested.owner}/${requested.name}\nRef: ${ref}\nFile: ${path}\nSource: ${source.href}\n\n${content.slice(0, safeEnd)}${truncated}`;
}

function sourcePath(path) {
  if (typeof path !== "string" || path.length > 512) return null;
  if (path === "" || path === "/") return "";
  const parts = path.split("/");
  if (parts.some((part) => !part || part === "." || part === ".." || /[\\\u0000-\u001f\u007f]/u.test(part))) return null;
  return path;
}

function cleanLabel(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 256 &&
    !/[\r\n\u0000-\u001f\u007f]/u.test(value);
}

function embeddedPayload(html) {
  const scriptPattern = /<script\b([^>]{0,1024})>([\s\S]*?)<\/script\s*>/giu;
  for (const [, attrs, json] of html.matchAll(scriptPattern)) {
    if (!/(?:^|\s)data-target=["']react-app\.embeddedData["'](?:\s|$)/iu.test(attrs) ||
        !/(?:^|\s)type=["']application\/json["'](?:\s|$)/iu.test(attrs)) continue;
    try {
      const data = JSON.parse(json);
      if (data?.payload?.codeViewLayoutRoute?.repo) return data.payload;
    } catch {
      // Changed, incomplete or malformed page: let the normal reader handle it.
    }
  }
  return null;
}

export function extractGitHubCodeView(html, finalURL) {
  if (typeof html !== "string" || html.length > MAX_HTML_CHARS || typeof finalURL !== "string") return "";
  let url;
  try { url = new URL(finalURL); } catch { return ""; }
  if (url.origin !== "https://github.com" || url.username || url.password) return "";
  const segments = pathSegments(url);
  if (!segments || segments.length < 2 || !segments.slice(0, 2).every((part) => SAFE_REPO_PART.test(part))) return "";
  const [owner, name, kind, ...tail] = segments;
  if (kind !== undefined && kind !== "blob" && kind !== "tree") return "";

  const payload = embeddedPayload(html);
  const layout = payload?.codeViewLayoutRoute;
  const repo = layout?.repo;
  if (repo?.public !== true || repo.private !== false ||
      typeof repo.ownerLogin !== "string" || repo.ownerLogin.toLowerCase() !== owner.toLowerCase() ||
      typeof repo.name !== "string" || repo.name.toLowerCase() !== name.toLowerCase()) return "";

  const route = kind === "blob" ? payload.codeViewBlobLayoutRoute :
    kind === "tree" ? payload.codeViewTreeRoute : payload.codeViewRepoRoute;
  const ref = route?.refInfo;
  const path = sourcePath(route?.path);
  if (path === null || !cleanLabel(ref?.name) || !OID.test(ref.currentOid) ||
      layout.refInfo?.currentOid !== ref.currentOid || layout.refInfo?.name !== ref.name) return "";
  if (kind !== undefined && tail.join("/") !== [ref.name, path].filter(Boolean).join("/")) return "";

  const base = `https://github.com/${encodeURIComponent(owner)}/${encodeURIComponent(name)}`;
  const currentURL = (view, path) =>
    `${base}/${view}/${ref.currentOid}${path ? "/" + path.split("/").map(encodeURIComponent).join("/") : ""}`;
  const prefix = `GitHub public repository: ${owner}/${name}\nRef: ${ref.name}\nCommit: ${ref.currentOid}\n`;
  if (kind === "blob") {
    const lines = payload["codeViewBlobLayoutRoute.StyledBlob"]?.rawLines;
    if (!path || !Array.isArray(lines) || !lines.every((line) => typeof line === "string")) return "";
    const code = lines.join("\n");
    if (!code.trim() || /\u0000/u.test(code)) return "";
    const end = Math.min(code.length, MAX_CODE_CHARS);
    const safeEnd = end < code.length && /[\ud800-\udbff]/u.test(code[end - 1]) ? end - 1 : end;
    const truncated = safeEnd !== code.length ? "\n[This source view was shortened.]" : "";
    return `${prefix}File: ${path}\nSource: ${currentURL("blob", path)}\n\n${code.slice(0, safeEnd)}${truncated}`;
  }

  const items = route?.tree?.items;
  if (!Array.isArray(items)) return "";
  // Put the most useful canonical follow-up first, ahead of the directory list.
  const readme = items.find((item) => item?.contentType === "file" &&
    sourcePath(item.path) && /^README(?:\.md|\.rst|\.txt)?$/iu.test(item.path.split("/").at(-1)));
  const entries = items.slice(0, MAX_TREE_ITEMS).flatMap((item) => {
    const itemPath = sourcePath(item?.path);
    if (!itemPath || !["file", "directory"].includes(item?.contentType)) return [];
    return [`- ${item.contentType}: ${itemPath}`];
  });
  return prefix + `Directory: ${path || "/"}\nSource: ${currentURL("tree", path)}\n` +
    (readme ? `README: ${currentURL("blob", readme.path)}\n` : "") +
    (entries.length ? `\nEntries (first ${entries.length} on this page):\n${entries.join("\n")}` : "");
}
