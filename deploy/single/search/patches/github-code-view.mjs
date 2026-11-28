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
