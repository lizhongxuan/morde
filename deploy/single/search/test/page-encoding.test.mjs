import assert from "node:assert/strict";
import test from "node:test";
import { decodePageText } from "../patches/page-encoding.mjs";

const gbTitle = Buffer.from("c8cbb9a4d6c7c4dcd0c2cec5", "hex");
const gbPage = Buffer.concat([Buffer.from('<meta charset="gb2312"><h1>'), gbTitle, Buffer.from("</h1>")]);

test("decodes the charset in an HTML meta tag or HTTP header", () => {
  assert.match(decodePageText(gbPage, "text/html"), /人工智能新闻/u);
  assert.equal(decodePageText(gbTitle, 'text/plain; charset="gb2312"'), "人工智能新闻");
  const httpEquiv = Buffer.concat([Buffer.from('<meta http-equiv="Content-Type" content="text/html; charset=gb2312">'), gbTitle]);
  assert.match(decodePageText(httpEquiv, "text/html"), /人工智能新闻/u);
});

test("prefers the HTTP charset and UTF-8 BOM over page declarations", () => {
  const utf8 = Buffer.from('<meta charset="gb2312">人工智能新闻');
  assert.match(decodePageText(utf8, "text/html; charset=utf-8"), /人工智能新闻/u);
  assert.match(decodePageText(Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), utf8]), "text/html; charset=gbk"), /人工智能新闻/u);
});

test("ignores meta-like text in comments, scripts and non-HTML documents", () => {
  const page = Buffer.from('<!-- <meta charset="gb2312"> --><script>"<meta charset=gb2312>"</script>人工智能新闻');
  assert.match(decodePageText(page, "text/html"), /人工智能新闻/u);
  assert.match(decodePageText(Buffer.from('<meta name="description" content="charset=invalid">人工智能新闻'), "text/html"), /人工智能新闻/u);
  assert.match(decodePageText(Buffer.from('<meta charset="gb2312">人工智能新闻'), "text/plain"), /人工智能新闻/u);
});

test("reports an unsupported declared encoding instead of presenting garbled text", () => {
  assert.throws(() => decodePageText(Buffer.from("news"), "text/html; charset=not-a-real-encoding"), /Unsupported page text encoding/u);
});
