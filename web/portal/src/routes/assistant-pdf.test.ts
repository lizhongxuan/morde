// @vitest-environment node
import { fileURLToPath } from 'node:url';
import { readFile } from 'node:fs/promises';
import { deflateSync } from 'node:zlib';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { extractAssistantPDFArtifact, extractAssistantPDFText } from './assistant-pdf';

const pdfMock = vi.hoisted(() => ({
  globalWorkerOptions: { workerSrc: '' },
  getDocument: vi.fn(),
}));

const tesseractMock = vi.hoisted(() => ({
  createWorker: vi.fn(),
}));

vi.mock('pdfjs-dist', () => ({
  GlobalWorkerOptions: pdfMock.globalWorkerOptions,
  getDocument: pdfMock.getDocument,
}));

vi.mock('tesseract.js', () => ({
  createWorker: tesseractMock.createWorker,
  OEM: { LSTM_ONLY: 1 },
}));

type MockPage = {
  getTextContent: ReturnType<typeof vi.fn>;
  getViewport: ReturnType<typeof vi.fn>;
  render: ReturnType<typeof vi.fn>;
  cleanup: ReturnType<typeof vi.fn>;
};

function configurePDF(pages: Array<Array<{ str: string; hasEOL?: boolean }>>, size = { width: 300, height: 144 }) {
  const pageProxies: MockPage[] = pages.map((items) => ({
    getTextContent: vi.fn(async () => ({ items })),
    getViewport: vi.fn(({ scale }: { scale: number }) => ({ width: size.width * scale, height: size.height * scale })),
    render: vi.fn(() => ({ promise: Promise.resolve(), cancel: vi.fn() })),
    cleanup: vi.fn(),
  }));
  const getPage = vi.fn(async (pageNumber: number) => pageProxies[pageNumber - 1]!);
  const destroy = vi.fn(async () => undefined);
  pdfMock.getDocument.mockReturnValue({
    promise: Promise.resolve({ numPages: pages.length, getPage, destroy }),
    destroy,
  });
  return { destroy, getPage, pageProxies };
}

function configureOCR(texts: string[] = ['扫描件识别结果']) {
  const canvasSizes: Array<{ width: number; height: number }> = [];
  const worker = {
    recognize: vi.fn(async (canvas: { width: number; height: number }) => {
      canvasSizes.push({ width: canvas.width, height: canvas.height });
      return { data: { text: texts[Math.min(canvasSizes.length - 1, texts.length - 1)] ?? '' } };
    }),
    terminate: vi.fn(async () => undefined),
  };
  tesseractMock.createWorker.mockResolvedValue(worker);
  const canvas = { width: 0, height: 0, getContext: vi.fn(() => ({})) };
  const fetch = vi.fn();
  vi.stubGlobal('location', new URL('http://127.0.0.1:5173/assistant'));
  vi.stubGlobal('document', { createElement: vi.fn(() => canvas) });
  vi.stubGlobal('fetch', fetch);
  return { worker, canvas, canvasSizes, fetch };
}

// Build an actual eight-page PDF: all pages except page 7 contain text
// operators; page 7 contains only a raster image (no hidden text layer).
function createMixedPDFFixture(image: { bytes: Buffer; width: number; height: number }): ArrayBuffer {
  const count = 8;
  const pageIDs = Array.from({ length: count }, (_, index) => 4 + index * 2);
  const imageID = 4 + count * 2;
  const stream = (dictionary: string, bytes: Buffer) =>
    Buffer.concat([Buffer.from(`<< ${dictionary} /Length ${bytes.byteLength} >>\nstream\n`), bytes, Buffer.from('\nendstream')]);
  const objects = [
    Buffer.from('<< /Type /Catalog /Pages 2 0 R >>'),
    Buffer.from(`<< /Type /Pages /Count ${count} /Kids [${pageIDs.map((id) => `${id} 0 R`).join(' ')}] >>`),
    Buffer.from('<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>'),
  ];
  const displayWidth = 520;
  const displayHeight = Math.round(displayWidth * image.height / image.width);
  for (const [index, id] of pageIDs.entries()) {
    const isScan = index === 6;
    const resources = isScan ? `/XObject << /Scan ${imageID} 0 R >>` : '/Font << /F1 3 0 R >>';
    objects.push(Buffer.from(`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 ${displayHeight + 80}] /Resources << ${resources} >> /Contents ${id + 1} 0 R >>`));
    const command = isScan ? `q ${displayWidth} 0 0 ${displayHeight} 40 40 cm /Scan Do Q` :
      `BT /F1 36 Tf 40 ${displayHeight + 10} Td (Digital page ${index + 1}) Tj ET`;
    objects.push(stream('', Buffer.from(command)));
  }
  objects.push(stream(`/Type /XObject /Subtype /Image /Width ${image.width} /Height ${image.height} /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode`,
    deflateSync(image.bytes)));
  const parts = [Buffer.from('%PDF-1.4\n')];
  const offsets: number[] = [];
  let size = parts[0]!.byteLength;
  for (const [index, object] of objects.entries()) {
    offsets.push(size);
    const part = Buffer.concat([Buffer.from(`${index + 1} 0 obj\n`), object, Buffer.from('\nendobj\n')]);
    parts.push(part);
    size += part.byteLength;
  }
  parts.push(Buffer.from(`xref\n0 ${offsets.length + 1}\n0000000000 65535 f \n${offsets.map((offset) => `${String(offset).padStart(10, '0')} 00000 n \n`).join('')}trailer\n<< /Size ${offsets.length + 1} /Root 1 0 R >>\nstartxref\n${size}\n%%EOF\n`));
  return Uint8Array.from(Buffer.concat(parts)).buffer;
}

describe('extractAssistantPDFText', () => {
  beforeEach(() => {
    pdfMock.getDocument.mockReset();
    tesseractMock.createWorker.mockReset();
  });

  afterEach(() => vi.unstubAllGlobals());

  it('extracts page text and skips OCR when PDF.js finds text', async () => {
    const { destroy, getPage } = configurePDF([
      [{ str: 'Morde 工作说明', hasEOL: true }, { str: '本地提取' }],
      [{ str: '第二页' }],
    ]);
    const file = new File(['synthetic PDF bytes'], 'brief.pdf', { type: 'application/pdf' });

    const text = await extractAssistantPDFText(file);

    expect(text).toContain('[第 1 页]\nMorde 工作说明\n本地提取');
    expect(text).toContain('[第 2 页]\n第二页');
    expect(pdfMock.getDocument).toHaveBeenCalledWith(expect.objectContaining({
      data: expect.any(Uint8Array), maxImageSize: 16_000_000, stopAtErrors: true, useWasm: false,
    }));
    expect(pdfMock.globalWorkerOptions.workerSrc).toContain('pdf.worker.min.mjs');
    expect(getPage).toHaveBeenCalledTimes(2);
    expect(destroy).toHaveBeenCalledOnce();
    expect(tesseractMock.createWorker).not.toHaveBeenCalled();
  });

  it('runs local OCR for scanned pages and terminates the worker', async () => {
    const { destroy, pageProxies } = configurePDF([[]]);
    const { worker, canvas, fetch } = configureOCR();

    const text = await extractAssistantPDFText(new File(['synthetic PDF bytes'], 'scan.pdf'));

    expect(text).toContain('[第 1 页]\n扫描件识别结果');
    expect(fetch).not.toHaveBeenCalled();
    expect(tesseractMock.createWorker).toHaveBeenCalledWith(
      'chi_sim',
      1,
      expect.objectContaining({
        workerPath: 'http://127.0.0.1:5173/ocr/tesseract-worker.js',
        corePath: expect.stringMatching(/^http:\/\/127\.0\.0\.1:5173\//),
        langPath: 'http://127.0.0.1:5173/ocr/',
        workerBlobURL: false,
        cacheMethod: 'none',
      }),
    );
    expect(worker.recognize).toHaveBeenCalledWith(canvas);
    expect(worker.terminate).toHaveBeenCalledOnce();
    expect(pageProxies[0]?.cleanup).toHaveBeenCalledTimes(1);
    expect(destroy).toHaveBeenCalledOnce();
  });

  it('enforces OCR page and pixel caps', async () => {
    const { pageProxies } = configurePDF(Array.from({ length: 7 }, () => []), { width: 5000, height: 3000 });
    const { canvasSizes } = configureOCR(Array(5).fill('识别文字'));

    const text = await extractAssistantPDFText(new File(['synthetic PDF bytes'], 'large-scan.pdf'));

    expect(text).toContain('[PDF 读取范围：共 7 页；OCR：1–5；未完整读取：6–7。]');
    expect(canvasSizes).toHaveLength(5);
    expect(canvasSizes.every(({ width, height }) => width * height <= 2_000_000 && Math.max(width, height) <= 2400)).toBe(true);
    pageProxies.slice(5).forEach((page) => expect(page.render).not.toHaveBeenCalled());
  });

  it('OCRs scanned page seven even when the cover and other pages have selectable text', async () => {
    const pages = Array.from({ length: 8 }, (_, index) => index === 6 ? [] : [{ str: `数字文字 ${index + 1}` }]);
    const { getPage, pageProxies } = configurePDF(pages);
    const { worker } = configureOCR(['第七页表格：预算 350 元']);
    const file = new File(['synthetic mixed PDF bytes'], 'mixed.pdf');

    const text = await extractAssistantPDFText(file);

    expect(text).toContain('[第 1 页]\n数字文字 1');
    expect(text).toContain('[第 7 页]\n第七页表格：预算 350 元');
    expect(text).toContain('[第 8 页]\n数字文字 8');
    expect(text).toContain('[PDF 读取范围：共 8 页；提取文字：1–6、8；OCR：7。]');
    expect(getPage).toHaveBeenCalledTimes(8);
    expect(worker.recognize).toHaveBeenCalledTimes(1);
    expect(pageProxies[6]!.render).toHaveBeenCalledTimes(1);
    for (const page of pageProxies.filter((_, index) => index !== 6)) expect(page.render).not.toHaveBeenCalled();
  });

  it('only opens selected pages, even if they follow the default scan budget', async () => {
    const { getPage } = configurePDF(Array.from({ length: 8 }, () => []));
    configureOCR(['第七页表格']);
    const file = new File(['synthetic scan bytes'], 'scan.pdf');

    const text = await extractAssistantPDFText(file, undefined, { pages: [7, 7] });

    expect(getPage.mock.calls).toEqual([[7]]);
    expect(text).toContain('[第 7 页]\n第七页表格');
    expect(text).toContain('[PDF 读取范围：共 8 页；本次选择第 7 页；OCR：7。]');
    await expect(extractAssistantPDFText(file, undefined, { pages: [] })).rejects.toThrow('有效 PDF 页码');
    await expect(extractAssistantPDFText(file, undefined, { pages: [9] })).rejects.toThrow('有效 PDF 页码');
    await expect(extractAssistantPDFText(file, undefined, { pages: [2.5] })).rejects.toThrow('有效 PDF 页码');
    expect(getPage.mock.calls).toEqual([[7]]);
  });

  it('serializes only available exact pages and does not let escaped text exceed the upload cap', async () => {
    configurePDF(Array.from({ length: 8 }, (_, index) => index === 6 ? [{ str: '"'.repeat(40_000) }] : []));
    const file = new File(['private original bytes'], 'quoted.pdf');
    const encoded = await extractAssistantPDFArtifact(file, undefined, { pages: [7] });
    expect(encoded).toMatch(/^MORDE_PDF_PAGES_V1\n/);
    expect(new TextEncoder().encode(encoded).length).toBeLessThanOrEqual(63 * 1024);
    expect(encoded).not.toContain('private original bytes');
    expect(JSON.parse(encoded.slice(encoded.indexOf('\n') + 1))).toEqual({
      source_sha256: expect.stringMatching(/^[a-f0-9]{64}$/),
      total_pages: 8,
      pages: [{ page: 7, source: 'text', complete: false, text: expect.stringMatching(/^"+$/) }],
    });
  });

  it('preserves digital text when a scan cannot be read, without implying full coverage', async () => {
    const { pageProxies } = configurePDF([[{ str: '数字封面' }], [], [{ str: '末页' }]]);
    const { worker } = configureOCR();
    worker.recognize.mockRejectedValue(new Error('OCR failed'));

    const text = await extractAssistantPDFText(new File(['synthetic mixed PDF bytes'], 'partly-readable.pdf'));

    expect(text).toContain('[第 1 页]\n数字封面');
    expect(text).toContain('[第 3 页]\n末页');
    expect(text).toContain('[PDF 读取范围：共 3 页；提取文字：1、3；未完整读取：2。]');
    expect(text).not.toContain('[第 2 页]');
    expect(pageProxies[1]!.cleanup).toHaveBeenCalledTimes(1);
    expect(worker.terminate).toHaveBeenCalledTimes(1);
  });

  it('caps OCR-derived UTF-8 text at 48 KiB', async () => {
    configurePDF([[]]);
    configureOCR(['中'.repeat(30_000)]);

    const text = await extractAssistantPDFText(new File(['synthetic PDF bytes'], 'long-scan.pdf'));

    expect(text).toContain('[PDF 文字已截断：达到读取上限。]');
    expect(text).toContain('未完整读取：1');
    expect(new TextEncoder().encode(text).byteLength).toBeLessThanOrEqual(48 * 1024);
  });

  it('aborts OCR and releases the worker and PDF resources on cancellation', async () => {
    const { destroy } = configurePDF([[]]);
    const { worker } = configureOCR();
    worker.recognize.mockImplementation(() => new Promise(() => undefined));
    const controller = new AbortController();
    const extraction = extractAssistantPDFText(new File(['synthetic PDF bytes'], 'cancel.pdf'), controller.signal);

    await vi.waitFor(() => expect(worker.recognize).toHaveBeenCalledOnce());
    controller.abort();
    await expect(extraction).rejects.toMatchObject({ name: 'AbortError' });

    expect(worker.terminate).toHaveBeenCalledOnce();
    expect(destroy).toHaveBeenCalledOnce();
  });

  it('recognizes a local synthetic scan with the installed Tesseract engine and model', async () => {
    const tesseract = await vi.importActual<typeof import('tesseract.js')>('tesseract.js');
    const langPath = fileURLToPath(new URL('../../public/ocr/', import.meta.url));
    const worker = await tesseract.createWorker('chi_sim', tesseract.OEM.LSTM_ONLY, {
      langPath, cacheMethod: 'none', gzip: true,
    });
    try {
      const png = await readFile(new URL('./fixtures/assistant-pdf-ocr.png', import.meta.url));
      const result = await worker.recognize(png);
      expect(result.data.text.replace(/\s/g, '').toUpperCase()).toContain('MORDE');
    } finally {
      await worker.terminate();
    }
  }, 60_000);

  it('renders and OCRs real embedded raster data on page seven of a mixed PDF', async () => {
    const [pdfjs, tesseract, canvasModule] = await Promise.all([
      import('pdfjs-dist/legacy/build/pdf.mjs'),
      vi.importActual<typeof import('tesseract.js')>('tesseract.js'),
      import('@napi-rs/canvas'),
    ]);
    const png = await readFile(new URL('./fixtures/assistant-pdf-ocr.png', import.meta.url));
    const original = await canvasModule.loadImage(png);
    const input = canvasModule.createCanvas(original.width, original.height);
    const context = input.getContext('2d');
    context.fillStyle = '#FFFFFF';
    context.fillRect(0, 0, input.width, input.height);
    context.drawImage(original, 0, 0);
    const rgba = context.getImageData(0, 0, input.width, input.height).data;
    const bytes = Buffer.alloc(input.width * input.height);
    for (let i = 0; i < bytes.length; i += 1) bytes[i] = rgba[i * 4]!;
    const file = new File([createMixedPDFFixture({ bytes, width: input.width, height: input.height })], 'mixed-real.pdf');
    const langPath = fileURLToPath(new URL('../../public/ocr/', import.meta.url));
    const worker = await tesseract.createWorker('chi_sim', tesseract.OEM.LSTM_ONLY, {
      langPath, cacheMethod: 'none', gzip: true,
    });
    try {
      pdfMock.getDocument.mockImplementation((options: Parameters<typeof pdfjs.getDocument>[0]) => pdfjs.getDocument(options));
      vi.stubGlobal('location', new URL('http://127.0.0.1:5173/assistant'));
      vi.stubGlobal('document', { createElement: () => canvasModule.createCanvas(1, 1) });
      tesseractMock.createWorker.mockResolvedValue({
        recognize: (canvas: typeof input) => worker.recognize(canvas.toBuffer('image/png')),
        terminate: async () => undefined,
      });

      const all = await extractAssistantPDFText(file);
      expect(all).toContain('[第 1 页]\nDigital page 1');
      expect(all).toMatch(/\[第 7 页\]\s*MORDE/i);
      expect(all).toContain('提取文字：1–6、8；OCR：7');

      const selected = await extractAssistantPDFArtifact(file, undefined, { pages: [7] });
      expect(selected).not.toContain('Digital page');
      expect(JSON.parse(selected.slice(selected.indexOf('\n') + 1))).toEqual({
        source_sha256: expect.stringMatching(/^[a-f0-9]{64}$/),
        total_pages: 8,
        pages: [{ page: 7, source: 'ocr', complete: true, text: expect.stringMatching(/MORDE/i) }],
      });
    } finally {
      await worker.terminate();
    }
  }, 60_000);

  it('rejects empty, oversized, excessive-page PDFs and caps extracted text', async () => {
    await expect(extractAssistantPDFText(new File([], 'empty.pdf'))).rejects.toThrow('PDF 文件为空');
    await expect(extractAssistantPDFText(new File([new Uint8Array(16 * 1024 * 1024 + 1)], 'large.pdf')))
      .rejects.toThrow('不能超过 16 MiB');
    expect(pdfMock.getDocument).not.toHaveBeenCalled();

    const excessive = configurePDF(Array.from({ length: 101 }, () => []));
    await expect(extractAssistantPDFText(new File(['pdf'], 'many-pages.pdf'))).rejects.toThrow('不能超过 100 页');
    expect(excessive.getPage).not.toHaveBeenCalled();
    expect(excessive.destroy).toHaveBeenCalledOnce();

    configurePDF([[{ str: '中'.repeat(20_000) }]]);
    const text = await extractAssistantPDFText(new File(['pdf'], 'long.pdf'));
    expect(text).toContain('[PDF 文字已截断：达到读取上限。]');
    expect(text).toContain('未完整读取：1');
    expect(new TextEncoder().encode(text).byteLength).toBeLessThanOrEqual(48 * 1024);
  });
});
