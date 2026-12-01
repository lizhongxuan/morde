import { afterEach, describe, expect, it, vi } from 'vitest';
import { aioRequest, AioError, isTransientNetworkError, runShell } from './aio';

afterEach(() => vi.unstubAllGlobals());

describe('aioRequest', () => {
  it('reports an invalid response with its HTTP status', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('', { status: 502 })));

    await expect(aioRequest('/v1/file/list')).rejects.toThrow('AIO 返回了无效响应（HTTP 502）');
  });

  it.each([
    ['string success flag', { success: 'false', message: 'invalid success field' }, 'invalid success field'],
    ['missing success flag', { message: 'missing success field' }, 'missing success field'],
    ['null envelope', null, '请求失败（HTTP 200）'],
  ])('rejects an envelope with a %s', async (_name, envelope, message) => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(JSON.stringify(envelope))));

    await expect(aioRequest('/v1/file/write')).rejects.toThrow(message);
  });
});

describe('transient network error classification', () => {
  it('routes fetch failures, 5xx responses, and successful-response parse failures as transient', () => {
    expect(isTransientNetworkError(new TypeError('Failed to fetch'))).toBe(true);
    expect(isTransientNetworkError(new AioError('server unavailable', 503))).toBe(true);
    expect(isTransientNetworkError(new AioError('invalid JSON', 200, false, true))).toBe(true);
    expect(isTransientNetworkError(new SyntaxError('Unexpected token'))).toBe(true);
  });

  it('keeps 4xx access/conflict errors and protocol validation errors on their existing path', () => {
    expect(isTransientNetworkError(new AioError('forbidden', 403))).toBe(false);
    expect(isTransientNetworkError(new AioError('conflict', 409))).toBe(false);
    expect(isTransientNetworkError(new AioError('invalid file metadata'))).toBe(false);
    expect(isTransientNetworkError(new Error('manifest path is invalid'))).toBe(false);
  });
});

describe('runShell', () => {
  it.each([
    [{ status: 'running' }, '命令未完成（状态 running）'],
    [{ status: 'hard_timeout', output: '命令超时' }, '命令超时'],
    [{ status: 'completed', exit_code: 1 }, '命令执行失败（退出码 1）'],
    [{ status: 'completed' }, '命令执行失败（退出码 未知）'],
  ])('rejects incomplete or failed commands', async (result, message) => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(JSON.stringify({ success: true, data: result }))));
    await expect(runShell('printf test', '/workspace')).rejects.toThrow(message);
  });

  it('sends the requested command and directory when the command completes successfully', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({ success: true, data: { status: 'completed', exit_code: 0 } })));
    vi.stubGlobal('fetch', fetchMock);
    await expect(runShell('printf test', '/workspace')).resolves.toBeUndefined();
    expect(fetchMock).toHaveBeenCalledWith('/v1/shell/exec', expect.objectContaining({
      body: JSON.stringify({ command: 'printf test', exec_dir: '/workspace', timeout: 30 }),
    }));
  });
});
