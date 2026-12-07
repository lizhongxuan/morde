import { readFile, writeFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const PATCH_MARKER = "MORDE_PAGE_DATE_METADATA_PATCH_V1";
export const GITHUB_CODE_VIEW_MARKER = "MORDE_GITHUB_CODE_VIEW_V1";
const GITHUB_IMPORT = 'import { extractGitHubCodeView } from "../../../patches/github-code-view.mjs";';
export const GITHUB_API_FALLBACK_MARKER = "MORDE_GITHUB_API_FALLBACK_V1";
export const URL_READ_SKIP_HEAD_MARKER = "MORDE_URL_READ_SKIP_HEAD_V1";
export const URL_READ_CONTENT_FAILURE_MARKER = "MORDE_URL_READ_CONTENT_FAILURE_V1";
const UPSTREAM_MESSAGE_RESULT = [
  '    if (converted.kind === "message")',
  '        return converted.text;',
].join("\n");
const PATCHED_MESSAGE_RESULT = [
  `    if (converted.kind === "message") { // ${URL_READ_CONTENT_FAILURE_MARKER}`,
  '        throw createContentError("Website content is not readable text.", attempt.url);',
  "    }",
].join("\n");
const UPSTREAM_EMPTY_WARNING = "return createEmptyContentWarning(attempt.url);";
const PATCHED_EMPTY_ERROR = 'throw createContentError("Website returned no readable text after conversion.", attempt.url);';
const GITHUB_API_IMPORT = 'import { extractGitHubAPIFile, githubFileAPIURL } from "../../../patches/github-code-view.mjs";';
const UPSTREAM_URL_READ = [
  '    return await convertUrlAttempt(mcpServer, parsedUrl, timeoutMs, paginationOptions, signal, {',
  '        cacheKey: url, shouldCacheResult: browserSolverConfigs.length === 0,',
  '        skipHead: browserSolverConfigs.length > 0, maxContentLengthBytes,',
  '    });',
].join("\n");
const GITHUB_API_URL_READ = [
  `    try { // ${GITHUB_API_FALLBACK_MARKER} ${URL_READ_SKIP_HEAD_MARKER}`,
  '        return await convertUrlAttempt(mcpServer, parsedUrl, timeoutMs, paginationOptions, signal, {',
  '            cacheKey: url, shouldCacheResult: browserSolverConfigs.length === 0,',
  '            skipHead: true, maxContentLengthBytes,',
  '        });',
  '    } catch (error) {',
  '        const apiURL = githubFileAPIURL(parsedUrl.href);',
  '        if (!apiURL || signal?.aborted || !/^(?:⏱️ Timeout Error:|🌐 (?:Connection|DNS|Timeout|Network) Error:|🚫 Website Error \\(5\\d\\d\\):)/u.test(error?.message ?? "")) throw error;',
  '        try {',
  '            const api = new URL(apiURL);',
  '            const json = await convertUrlAttempt(mcpServer, api, timeoutMs, {}, signal, {',
  '                cacheKey: apiURL, shouldCacheResult: false, skipHead: true, maxContentLengthBytes,',
  '            });',
  '            const file = extractGitHubAPIFile(json, parsedUrl.href);',
  '            if (!file) throw error;',
  '            assertSafeOutput(file);',
  '            return applyPaginationOptions(file, paginationOptions);',
  '        } catch {',
  '            throw error;',
  '        }',
  '    }',
].join("\n");
const LEGACY_GITHUB_API_URL_READ = GITHUB_API_URL_READ
  .replace(` ${URL_READ_SKIP_HEAD_MARKER}`, "")
  .replace('skipHead: true, maxContentLengthBytes,', 'skipHead: browserSolverConfigs.length > 0, maxContentLengthBytes,')
  .replace('cacheKey: apiURL, shouldCacheResult: false, skipHead: true, maxContentLengthBytes,',
    'cacheKey: apiURL, shouldCacheResult: false, skipHead: false, maxContentLengthBytes,');
export const ARTICLE_CONTENT_MARKER = "MORDE_ARTICLE_CONTENT_V1";
const ARTICLE_HELPER_MARKER = "MORDE_DATED_NEWS_CONTENT_V1";
const ARTICLE_IMPORT = 'import { extractArticleHTML } from "../../../patches/article-content.mjs";';
export const PAGE_ENCODING_MARKER = "MORDE_PAGE_ENCODING_V1";
const ENCODING_IMPORT = 'import { decodePageText } from "../../../patches/page-encoding.mjs";';
const UPSTREAM_DECODE = '        text: new TextDecoder("utf-8").decode(result.bytes),';
const PATCHED_DECODE = '        text: decodePageText(result.bytes, response.headers.get("content-type")),';
export const HTTPS_REDIRECT_MARKER = "MORDE_HTTPS_REDIRECT_POLICY_V1";

const UPSTREAM_IMPORT = 'import { NodeHtmlMarkdown } from "node-html-markdown";';
const PATCH_IMPORT = 'import { extractPageDateMetadata } from "../../../patches/page-date.mjs";';
const UPSTREAM_CONVERSION = '    return { kind: "markdown", text: convertText(read.text, type, attempt.url) };';
const UPSTREAM_REDIRECT = [
  "    const next = new URL(location, current);",
  "    assertUrlAllowed(next);",
  "    return next;",
].join("\n");
const PATCHED_CONVERSION = [
  '    const pageDateMetadata = type.kind === "html" ? extractPageDateMetadata(read.text) : "";',
  '    const markdown = convertText(read.text, type, attempt.url);',
  '    return { kind: "markdown", text: pageDateMetadata ? `${pageDateMetadata}\\n\\n${markdown}` : markdown };',
].join("\n");
const GITHUB_CONVERSION = [
  '    const githubCodeView = type.kind === "html" ? extractGitHubCodeView(read.text, response.url) : "";',
  '    if (githubCodeView) {',
  '        assertSafeOutput(read.text);',
  '        return { kind: "markdown", text: githubCodeView };',
  '    }',
  PATCHED_CONVERSION,
].join("\n");
const ARTICLE_CONVERSION = GITHUB_CONVERSION.replace(
  '    const markdown = convertText(read.text, type, attempt.url);',
  [
    '    attempt.signal?.throwIfAborted();',
    '    assertSafeOutput(read.text);',
    '    const article = type.kind === "html" ? extractArticleHTML(read.text) : "";',
    '    const preferred = article ? convertText(article, type, attempt.url) : "";',
    '    const markdown = preferred.trim() ? preferred : convertText(read.text, type, attempt.url);',
  ].join("\n"),
);
const PATCHED_REDIRECT = [
  "    const next = new URL(location, current);",
  "    assertUrlAllowed(next);",
  `    if (next.protocol !== "https:") throw createContentError("Insecure URL redirect blocked.", next.href); // ${HTTPS_REDIRECT_MARKER}`,
  "    return next;",
].join("\n");

export function patchUrlReader(source) {
  if (!source.includes(PATCH_MARKER)) {
    if (!source.includes(UPSTREAM_IMPORT) || !source.includes(UPSTREAM_CONVERSION) || !source.includes(UPSTREAM_REDIRECT)) {
      throw new Error("The pinned mcp-searxng URL reader differs from the expected 2.10.0 source; refusing to patch.");
    }
    source = source
      .replace(UPSTREAM_IMPORT, `${UPSTREAM_IMPORT}\n${PATCH_IMPORT} // ${PATCH_MARKER}`)
      .replace(UPSTREAM_CONVERSION, PATCHED_CONVERSION);
  } else if (!source.includes(PATCH_IMPORT) || !source.includes("extractPageDateMetadata(read.text)")) {
    throw new Error("The existing Morde page-date patch is incomplete; refusing to continue.");
  }

  if (!source.includes(HTTPS_REDIRECT_MARKER)) {
    if (!source.includes(UPSTREAM_REDIRECT)) throw new Error("The existing Morde page-date patch cannot be upgraded safely.");
    source = source.replace(UPSTREAM_REDIRECT, PATCHED_REDIRECT);
  } else if (!source.includes('next.protocol !== "https:"')) {
    throw new Error("The existing Morde HTTPS redirect patch is incomplete; refusing to continue.");
  }

  if (!source.includes(GITHUB_CODE_VIEW_MARKER)) {
    if (!source.includes(PATCHED_CONVERSION)) throw new Error("The Morde code view patch cannot find the installed conversion.");
    source = source
      .replace(PATCH_IMPORT, `${GITHUB_IMPORT} // ${GITHUB_CODE_VIEW_MARKER}\n${PATCH_IMPORT}`)
      .replace(PATCHED_CONVERSION, GITHUB_CONVERSION);
  } else if (!source.includes(GITHUB_IMPORT) ||
    !(source.includes(GITHUB_CONVERSION) || source.includes(ARTICLE_CONVERSION))) {
    throw new Error("The existing Morde code view patch is incomplete; refusing to continue.");
  }
  if (!source.includes(GITHUB_API_FALLBACK_MARKER)) {
    if (!source.includes(UPSTREAM_URL_READ)) throw new Error("The GitHub API fallback cannot find the installed URL reader.");
    source = source
      .replace(GITHUB_IMPORT, `${GITHUB_API_IMPORT} // ${GITHUB_API_FALLBACK_MARKER}\n${GITHUB_IMPORT}`)
      .replace(UPSTREAM_URL_READ, GITHUB_API_URL_READ);
  } else if (source.includes(LEGACY_GITHUB_API_URL_READ)) {
    // Older patches made a HEAD request before each bounded GET. Upgrade them
    // in place; the GET stream remains capped by maxContentLengthBytes.
    source = source.replace(LEGACY_GITHUB_API_URL_READ, GITHUB_API_URL_READ);
  } else if (!source.includes(GITHUB_API_IMPORT) || !source.includes(GITHUB_API_URL_READ)) {
    throw new Error("The existing GitHub API fallback is incomplete; refusing to continue.");
  }
  if (!source.includes(ARTICLE_CONTENT_MARKER)) {
    if (!source.includes(GITHUB_CONVERSION)) throw new Error("The Morde article patch cannot find the installed conversion.");
    source = source
      .replace(GITHUB_IMPORT, `${ARTICLE_IMPORT} // ${ARTICLE_CONTENT_MARKER}\n${GITHUB_IMPORT}`)
      .replace(GITHUB_CONVERSION, ARTICLE_CONVERSION);
  } else if (!source.includes(ARTICLE_IMPORT) || !source.includes(ARTICLE_CONVERSION)) {
    throw new Error("The Morde article patch is incomplete; refusing to continue.");
  }
  if (!source.includes(PAGE_ENCODING_MARKER)) {
    if (!source.includes(UPSTREAM_DECODE)) throw new Error("The Morde encoding patch cannot find the installed decoder.");
    source = source
      .replace(ARTICLE_IMPORT, `${ENCODING_IMPORT} // ${PAGE_ENCODING_MARKER}\n${ARTICLE_IMPORT}`)
      .replace(UPSTREAM_DECODE, PATCHED_DECODE);
  } else if (!source.includes(ENCODING_IMPORT) || !source.includes(PATCHED_DECODE)) {
    throw new Error("The Morde encoding patch is incomplete; refusing to continue.");
  }
  if (!source.includes(URL_READ_CONTENT_FAILURE_MARKER)) {
    if (!source.includes(UPSTREAM_MESSAGE_RESULT) || !source.includes(UPSTREAM_EMPTY_WARNING)) {
      throw new Error("The Morde unreadable-page patch cannot find the expected URL reader behavior.");
    }
    source = source
      .replace(UPSTREAM_MESSAGE_RESULT, PATCHED_MESSAGE_RESULT)
      .replace(UPSTREAM_EMPTY_WARNING, PATCHED_EMPTY_ERROR);
  } else if (!source.includes(PATCHED_MESSAGE_RESULT) || !source.includes(PATCHED_EMPTY_ERROR)) {
    throw new Error("The Morde unreadable-page patch is incomplete; refusing to continue.");
  }
  return source;
}

export async function applyPatch(packageDir) {
  const packageRoot = path.resolve(packageDir);
  const helperPath = path.join(path.dirname(path.dirname(packageRoot)), "patches", "page-date.mjs");
  const helper = await readFile(helperPath, "utf8");
  if (!helper.includes("export function extractPageDateMetadata")) {
    throw new Error("The Morde page-date helper is missing or invalid.");
  }
  const githubHelperPath = path.join(path.dirname(helperPath), "github-code-view.mjs");
  const githubHelper = await readFile(githubHelperPath, "utf8");
  if (!githubHelper.includes("export function extractGitHubCodeView") ||
      !githubHelper.includes("export function githubFileAPIURL") || !githubHelper.includes("export function extractGitHubAPIFile")) {
    throw new Error("The Morde GitHub code view helper is missing or invalid.");
  }
  const articleHelper = await readFile(path.join(path.dirname(helperPath), "article-content.mjs"), "utf8");
  if (!articleHelper.includes("export function extractArticleHTML") || !articleHelper.includes(ARTICLE_HELPER_MARKER)) {
    throw new Error("The Morde article helper is missing or invalid.");
  }
  const encodingHelper = await readFile(path.join(path.dirname(helperPath), "page-encoding.mjs"), "utf8");
  if (!encodingHelper.includes("export function decodePageText")) {
    throw new Error("The Morde encoding helper is missing or invalid.");
  }
  const packagePath = path.join(packageRoot, "package.json");
  const metadata = JSON.parse(await readFile(packagePath, "utf8"));
  if (metadata.name !== "mcp-searxng" || metadata.version !== "2.10.0") {
    throw new Error("The Morde patch only supports mcp-searxng 2.10.0.");
  }
  const readerPath = path.join(packageRoot, "dist", "url-reader.js");
  const source = await readFile(readerPath, "utf8");
  const patched = patchUrlReader(source);
  if (patched !== source) await writeFile(readerPath, patched, "utf8");
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
  const scriptDir = path.dirname(fileURLToPath(import.meta.url));
  const packageDir = process.argv[2] ?? path.join(scriptDir, "node_modules", "mcp-searxng");
  try {
    await applyPatch(packageDir);
    process.stdout.write(`Applied ${PATCH_MARKER} to mcp-searxng 2.10.0.\n`);
  } catch (error) {
    process.stderr.write(`${error.message}\n`);
    process.exitCode = 1;
  }
}
