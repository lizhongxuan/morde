import { describe, expect, it } from 'vitest';
import { safeTaskSearchURL, taskSearchQuery, taskSearchResults } from './task-search-results';

describe('recorded search results', () => {
  it('retains distinct sources and suppresses duplicate URLs', () => {
    const preview = [
      'Search metadata', '', 'Title: 发布说明', 'Description: 正文摘要', 'URL: https://example.test/news?a=1', '',
      'Title: 重复标题', 'Description: 内容', 'URL: https://example.test/news?a=1', '',
      'Title: 发布说明', 'Description: 另一篇', 'URL: https://other.example.test/news',
    ].join('\n');
    expect(taskSearchResults(preview, false)).toEqual([
      { title: '发布说明', description: '正文摘要', url: 'https://example.test/news?a=1', host: 'example.test' },
      { title: '发布说明', description: '另一篇', url: 'https://other.example.test/news', host: 'other.example.test' },
    ]);
  });

  it('preserves an empty recorded description without inventing content', () => {
    expect(taskSearchResults('Title: 没有摘要\nDescription:\nURL: https://example.test/', false)).toEqual([
      { title: '没有摘要', description: null, url: 'https://example.test/', host: 'example.test' },
    ]);
  });

  it('does not turn a truncated URL into a misleading clickable link', () => {
    const preview = 'Title: 第一篇\nDescription: 正文\nURL: https://example.test/first\n\nTitle: 第二篇\nDescription: 正文\nURL: https://example.test/par';
    expect(taskSearchResults(preview, true).map(result => result.title)).toEqual(['第一篇']);
    expect(taskSearchResults(preview, false)).toHaveLength(2);
  });

  it('retains the title but does not link unsafe or sensitive destinations', () => {
    for (const value of ['javascript:alert(1)', 'http://example.test/', 'https://user:pass@example.test/',
      'https://127.0.0.1/private', 'https://example.local/', 'https://example.test/?%74oken=private']) {
      expect(safeTaskSearchURL(value)).toBeNull();
      expect(taskSearchResults(`Title: 来源\nDescription: 摘要\nURL: ${value}`, false)[0]?.url).toBeNull();
    }
  });

  it('extracts the displayed query while preserving punctuation in it', () => {
    expect(taskSearchQuery('Search query: Test. (time range: week).')).toBe('Test.');
    expect(taskSearchQuery('News search: Test..')).toBe('Test.');
    expect(taskSearchQuery('Web search request; query was omitted because it could not be safely displayed.')).toBeNull();
  });
});
