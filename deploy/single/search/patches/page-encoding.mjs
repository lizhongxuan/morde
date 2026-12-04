import { parse } from "node-html-parser";

const CHARSET = /(?:^|;)\s*charset\s*=\s*["']?([a-z0-9._-]{1,40})/iu;
const CHARSET_LABEL = /^[a-z0-9._-]{1,40}$/iu;

// The reader has already bounded the bytes and checked for binary content.
export function decodePageText(bytes, contentType = "") {
  const type = typeof contentType === "string" ? contentType : "";
  let charset = CHARSET.exec(type)?.[1];
  if (bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) charset = "utf-8";
  const mime = type.split(";", 1)[0].trim().toLowerCase();
  if (!charset && (mime === "text/html" || mime === "application/xhtml+xml")) {
    const prefix = new TextDecoder("latin1").decode(bytes.subarray(0, 4096));
    for (const meta of parse(prefix).querySelectorAll("meta")) {
      const direct = (meta.getAttribute("charset") || "").trim();
      const httpEquiv = (meta.getAttribute("http-equiv") || "").toLowerCase();
      charset = CHARSET_LABEL.test(direct) ? direct : httpEquiv === "content-type"
        ? CHARSET.exec(meta.getAttribute("content") || "")?.[1] : undefined;
      if (charset) break;
    }
  }
  try {
    return new TextDecoder(charset || "utf-8").decode(bytes);
  } catch {
    throw new Error("Unsupported page text encoding");
  }
}
