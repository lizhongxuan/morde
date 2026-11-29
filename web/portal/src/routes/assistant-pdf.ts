import pdfWorkerURL from 'pdfjs-dist/build/pdf.worker.min.mjs?url';
import tesseractCoreURL from 'tesseract.js-core/tesseract-core-lstm.wasm.js?url';
import { createWorker, OEM } from 'tesseract.js';

const maxAssistantPDFBytes = 16 * 1024 * 1024;
const maxAssistantPDFPages = 100;
const maxAssistantPDFTextBytes = 48 * 1024;
const maxAssistantPDFArtifactBytes = 63 * 1024;
const assistantPDFArtifactHeader = 'MORDE_PDF_PAGES_V1\n';
const maxAssistantPDFOCRPages = 5;
const maxAssistantPDFOCRPixels = 2_000_000;
// PDF.js treats zero as "skip every embedded image". Scans need their
// embedded images, but decoding them still needs a finite source-pixel cap.
const maxAssistantPDFSourceImagePixels = 16_000_000;
const maxAssistantPDFOCRTotalPixels = maxAssistantPDFOCRPages * maxAssistantPDFOCRPixels;
// Page numbers are bounded to 100; reserve room for the coverage note even
// when all remaining text bytes have been consumed.
const pdfCoverageReserveBytes = 1024;
const maxAssistantPDFOCRSide = 2400;
const maxAssistantPDFOCRScale = 1.5;
const truncatedPDFTextMarker = '\n[PDF 文字已截断：达到读取上限。]';
const truncatedPDFTextMarkerBytes = new TextEncoder().encode(truncatedPDFTextMarker).length;

type PDFRenderTask = { promise: Promise<unknown>; cancel(): void };

function utf8ByteLength(character: string): number {
  const codePoint = character.codePointAt(0) ?? 0;
  if (codePoint <= 0x7f) return 1;
  if (codePoint <= 0x7ff) return 2;
  return codePoint <= 0xffff ? 3 : 4;
}

function createBoundedText() {
  const parts: string[] = [];
  let outputBytes = 0;
  let truncated = false;
  return {
    append(value: string): boolean {
      for (const character of value) {
        const bytes = utf8ByteLength(character);
        if (outputBytes + bytes + truncatedPDFTextMarkerBytes > maxAssistantPDFTextBytes - pdfCoverageReserveBytes) {
          truncated = true;
          return false;
        }
        parts.push(character);
        outputBytes += bytes;
      }
      return true;
    },
    position: () => parts.length,
    contentSince: (position: number) => parts.slice(position).join('').trim(),
    finish(): string {
      const text = parts.join('').trim();
      if (!truncated) return text;
      let bounded = '';
      let bytes = 0;
      for (const character of text) {
        const size = utf8ByteLength(character);
        if (bytes + size + truncatedPDFTextMarkerBytes > maxAssistantPDFTextBytes) break;
        bounded += character;
        bytes += size;
      }
      return `${bounded}${truncatedPDFTextMarker}`;
    },
  };
}

function abortError(): DOMException {
  return new DOMException('PDF 文字提取已取消。', 'AbortError');
}

function throwIfAborted(signal?: AbortSignal): void {
  if (signal?.aborted) throw abortError();
}

function waitForAbortable<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  if (signal.aborted) return Promise.reject(abortError());
  return new Promise((resolve, reject) => {
    const cleanup = () => signal.removeEventListener('abort', onAbort);
    const onAbort = () => { cleanup(); reject(abortError()); };
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then((value) => { cleanup(); resolve(value); }, (error: unknown) => { cleanup(); reject(error); });
  });
}

function localAssetURL(path: string): string {
  const url = new URL(path, globalThis.location.href);
  if (url.origin !== globalThis.location.origin) throw new Error('OCR 资源必须从当前 Morde 服务加载。');
  return url.href;
}

function applicationAssetURL(path: string): string {
  const base = new URL(import.meta.env.BASE_URL, globalThis.location.href);
  return localAssetURL(new URL(path, base).href);
}

async function createLocalOCRWorker(signal?: AbortSignal) {
  throwIfAborted(signal);
  const langPath = applicationAssetURL('ocr/');
  return createWorker('chi_sim', OEM.LSTM_ONLY, {
    workerPath: applicationAssetURL('ocr/tesseract-worker.js'),
    corePath: localAssetURL(tesseractCoreURL),
    langPath,
    workerBlobURL: false,
    cacheMethod: 'none',
    gzip: true,
  });
}

export type AssistantPDFExtractOptions = { pages?: readonly number[] };
type AssistantPDFPageRecord = { page: number; source: 'text' | 'ocr'; complete: boolean; text: string };
type AssistantPDFExtraction = { text: string; totalPages: number; pages: AssistantPDFPageRecord[]; digest?: string };

function selectedPDFPages(total: number, options?: AssistantPDFExtractOptions): number[] {
  if (options?.pages === undefined) return Array.from({ length: total }, (_, index) => index + 1);
  if (!Array.isArray(options.pages) || options.pages.length < 1 || options.pages.length > maxAssistantPDFPages ||
      options.pages.some((page) => !Number.isSafeInteger(page) || page < 1 || page > total)) {
    throw new Error(`请选择 1 到 ${total} 之间的有效 PDF 页码。`);
  }
  return [...new Set(options.pages)].sort((left, right) => left - right);
}

function pageRanges(pages: readonly number[]): string {
  const ranges: string[] = [];
  for (let index = 0; index < pages.length; index += 1) {
    const first = pages[index]!;
    let last = first;
    while (pages[index + 1] === last + 1) last = pages[++index]!;
    ranges.push(first === last ? String(first) : `${first}–${last}`);
  }
  return ranges.join('、');
}

export async function extractAssistantPDFText(
  file: File, signal?: AbortSignal, options?: AssistantPDFExtractOptions,
): Promise<string> {
  return (await extractAssistantPDF(file, signal, options, false)).text;
}

export async function extractAssistantPDFArtifact(
  file: File, signal?: AbortSignal, options?: AssistantPDFExtractOptions,
): Promise<string> {
  const { totalPages, pages, digest } = await extractAssistantPDF(file, signal, options, true);
  const records: AssistantPDFPageRecord[] = [];
  const encode = () => assistantPDFArtifactHeader + JSON.stringify({ source_sha256: digest, total_pages: totalPages, pages: records });
  const textEncoder = new TextEncoder();
  for (const record of pages) {
    records.push(record);
    if (textEncoder.encode(encode()).length <= maxAssistantPDFArtifactBytes) continue;
    // JSON escaping may expand the already-bounded PDF text. Keep a
    // smaller explicitly incomplete prefix rather than rejecting it all.
    const characters = Array.from(record.text);
    let low = 0;
    let high = characters.length;
    while (low < high) {
      const middle = Math.ceil((low + high) / 2);
      records[records.length - 1] = { ...record, complete: false, text: characters.slice(0, middle).join('') };
      if (textEncoder.encode(encode()).length <= maxAssistantPDFArtifactBytes) low = middle;
      else high = middle - 1;
    }
    const prefix = characters.slice(0, low).join('').trim();
    if (prefix) records[records.length - 1] = { ...record, complete: false, text: prefix };
    else records.pop();
    break;
  }
  if (!records.length) throw new Error('PDF 中没有可提取或可识别的文字。');
  return encode();
}

async function extractAssistantPDF(
  file: File, signal: AbortSignal | undefined, options: AssistantPDFExtractOptions | undefined, createArtifact: boolean,
): Promise<AssistantPDFExtraction> {
  if (file.size < 1) throw new Error('PDF 文件为空。');
  if (file.size > maxAssistantPDFBytes) throw new Error('PDF 文件不能超过 16 MiB。');
  throwIfAborted(signal);

  const pdfjs = await import('pdfjs-dist');
  throwIfAborted(signal);
  const bytes = await waitForAbortable(file.arrayBuffer(), signal);
  const digest = createArtifact
    ? Array.from(new Uint8Array(await waitForAbortable(globalThis.crypto.subtle.digest('SHA-256', bytes), signal)),
      (byte) => byte.toString(16).padStart(2, '0')).join('')
    : undefined;
  throwIfAborted(signal);
  pdfjs.GlobalWorkerOptions.workerSrc = pdfWorkerURL;
  const loadingTask = pdfjs.getDocument({
    data: new Uint8Array(bytes),
    disableFontFace: true,
    maxImageSize: maxAssistantPDFSourceImagePixels,
    stopAtErrors: true,
    useWasm: false,
  });

  let renderTask: PDFRenderTask | undefined;
  let ocrWorker: Awaited<ReturnType<typeof createLocalOCRWorker>> | undefined;
  let pendingOCRWorker: ReturnType<typeof createLocalOCRWorker> | undefined;
  let destroyPromise: Promise<void> | undefined;
  let terminatePromise: Promise<void> | undefined;
  const destroyPDF = () => destroyPromise ??= loadingTask.destroy();
  const terminateOCR = () => ocrWorker ? terminatePromise ??= ocrWorker.terminate().then(() => undefined) : Promise.resolve();
  const cancelWork = () => {
    renderTask?.cancel();
    void destroyPDF().catch(() => undefined);
    void terminateOCR().catch(() => undefined);
  };
  signal?.addEventListener('abort', cancelWork, { once: true });

  try {
    const document = await waitForAbortable(loadingTask.promise, signal);
    if (document.numPages > maxAssistantPDFPages) {
      throw new Error(`PDF 页数不能超过 ${maxAssistantPDFPages} 页。`);
    }

    const selected = selectedPDFPages(document.numPages, options);
    const extracted = createBoundedText();
    const pages: AssistantPDFPageRecord[] = [];
    const fullTextPages: number[] = [];
    const ocrTextPages: number[] = [];
    const incompletePages: number[] = [];
    let usedOCRPages = 0;
    let usedOCRPixels = 0;
    let outputFull = false;
    for (const pageNumber of selected) {
      if (outputFull) {
        incompletePages.push(pageNumber);
        continue;
      }
      throwIfAborted(signal);
      let page: Awaited<ReturnType<typeof document.getPage>> | undefined;
      try {
        page = await waitForAbortable(document.getPage(pageNumber), signal);
        const textContent = await waitForAbortable(page.getTextContent({ includeMarkedContent: false }), signal);
        const items = textContent.items.filter((value): value is Extract<typeof value, { str: string }> =>
          typeof value === 'object' && value !== null && 'str' in value && typeof value.str === 'string');
        if (items.some((item) => item.str.trim() !== '')) {
          outputFull = !extracted.append(`\n[第 ${pageNumber} 页]\n`);
          const pageStart = extracted.position();
          for (const item of items) {
            if (outputFull || !extracted.append(item.str) || (item.hasEOL && !extracted.append('\n'))) {
              outputFull = true;
              break;
            }
          }
          outputFull = outputFull || !extracted.append('\n');
          const text = extracted.contentSince(pageStart);
          if (createArtifact && text) pages.push({ page: pageNumber, source: 'text', complete: !outputFull, text });
          (outputFull || !text ? incompletePages : fullTextPages).push(pageNumber);
          continue;
        }

        if (usedOCRPages >= maxAssistantPDFOCRPages || usedOCRPixels >= maxAssistantPDFOCRTotalPixels) {
          incompletePages.push(pageNumber);
          continue;
        }
        const naturalViewport = page.getViewport({ scale: 1 });
        const naturalPixels = naturalViewport.width * naturalViewport.height;
        if (!Number.isFinite(naturalPixels) || naturalPixels <= 0) throw new Error('扫描件页面尺寸无效。');
        const remainingPixels = Math.min(maxAssistantPDFOCRPixels, maxAssistantPDFOCRTotalPixels - usedOCRPixels);
        const scale = Math.min(maxAssistantPDFOCRScale, Math.sqrt(remainingPixels / naturalPixels),
          maxAssistantPDFOCRSide / Math.max(naturalViewport.width, naturalViewport.height));
        if (!Number.isFinite(scale) || scale < 0.05) throw new Error('扫描件页面尺寸过大，无法安全进行 OCR。');
        const viewport = page.getViewport({ scale });
        const width = Math.max(1, Math.floor(viewport.width));
        const height = Math.max(1, Math.floor(viewport.height));
        const pixels = width * height;
        if (!Number.isSafeInteger(pixels) || pixels > remainingPixels) throw new Error('扫描件页面超过 OCR 像素上限。');

        usedOCRPages += 1;
        usedOCRPixels += pixels;
        pendingOCRWorker ??= createLocalOCRWorker(signal).then((worker) => {
          ocrWorker = worker;
          if (signal?.aborted) void terminateOCR().catch(() => undefined);
          return worker;
        });
        const worker = await waitForAbortable(pendingOCRWorker, signal);
        const canvas = globalThis.document.createElement('canvas');
        try {
          canvas.width = width;
          canvas.height = height;
          const context = canvas.getContext('2d', { willReadFrequently: true });
          if (!context) throw new Error('浏览器无法创建 PDF 页面画布。');
          renderTask = page.render({ canvas, canvasContext: context, viewport });
          await waitForAbortable(renderTask.promise, signal);
          renderTask = undefined;
          const result = await waitForAbortable(worker.recognize(canvas), signal);
          if (result.data.text.trim()) {
            outputFull = !extracted.append(`\n[第 ${pageNumber} 页]\n`);
            const pageStart = extracted.position();
            outputFull = outputFull || !extracted.append(result.data.text) || !extracted.append('\n');
            const text = extracted.contentSince(pageStart);
            if (createArtifact && text) pages.push({ page: pageNumber, source: 'ocr', complete: !outputFull, text });
            (outputFull || !text ? incompletePages : ocrTextPages).push(pageNumber);
          } else {
            incompletePages.push(pageNumber);
          }
        } finally {
          renderTask?.cancel();
          renderTask = undefined;
          canvas.width = 0;
          canvas.height = 0;
        }
      } catch (error) {
        if (signal?.aborted || (error instanceof DOMException && error.name === 'AbortError')) throw error;
        // A blank, malformed or unreadable page must not hide already
        // extracted pages. Report it as incomplete rather than as evidence.
        incompletePages.push(pageNumber);
      } finally {
        page?.cleanup();
      }
    }

    const text = extracted.finish();
    if (!text) throw new Error('PDF 中没有可提取或可识别的文字。');
    if (options?.pages !== undefined || incompletePages.length > 0 || ocrTextPages.length > 0) {
      const coverage = [
        `共 ${document.numPages} 页`,
        options?.pages !== undefined ? `本次选择第 ${pageRanges(selected)} 页` : '',
        fullTextPages.length ? `提取文字：${pageRanges(fullTextPages)}` : '',
        ocrTextPages.length ? `OCR：${pageRanges(ocrTextPages)}` : '',
        incompletePages.length ? `未完整读取：${pageRanges(incompletePages)}` : '',
      ].filter(Boolean).join('；');
      return { text: `${text}\n[PDF 读取范围：${coverage}。]`, totalPages: document.numPages, pages, digest };
    }
    return { text, totalPages: document.numPages, pages, digest };
  } finally {
    signal?.removeEventListener('abort', cancelWork);
    renderTask?.cancel();
    try {
      await terminateOCR();
    } finally {
      await destroyPDF();
    }
  }
}
