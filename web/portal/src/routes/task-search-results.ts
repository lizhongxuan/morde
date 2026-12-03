export type TaskSearchResult = { title: string; description: string | null; url: string | null; host: string | null };

// Search results are untrusted; only expose ordinary public HTTPS destinations.
export function safeTaskSearchURL(value: string): string | null {
  if (!value || value.length > 2_048 || /\s/u.test(value) || Array.from(value).some(character => {
    const code = character.charCodeAt(0);
    return code < 0x20 || code === 0x7f;
  })) return null;
  try {
    const url = new URL(value);
    const host = url.hostname.toLowerCase().replace(/\.$/u, '');
    if (url.protocol !== 'https:' || url.username || url.password || !host.includes('.') ||
      /^[\d.]+$/u.test(host) || host.includes(':') || /(?:^|\.)(?:localhost|local|internal)$/u.test(host)) return null;
    const sensitive = /^(?:access[_-]?token|refresh[_-]?token|token|secret|password|passwd|api[_-]?key|authorization|auth|credential|session(?:[_-]?id)?|code)$/iu;
    if ([...url.searchParams.keys()].some(key => sensitive.test(key)) || sensitive.test(url.hash.slice(1).split(/[=&]/u)[0] ?? '')) return null;
    return url.href;
  } catch {
    return null;
  }
}

export function taskSearchQuery(input: string | null): string | null {
  if (!input) return null;
  const match = /^(Search query|News search|Publisher source search): (.+)$/u.exec(input);
  if (!match) return null;
  const original = match[2]!;
  let query = original.replace(/ \(time range: (?:day|week|month|year)\)\.$/u, '');
  if (query === original && match[1] !== 'Search query' && query.endsWith('.')) query = query.slice(0, -1);
  return query.trim() || null;
}

export function taskSearchResults(preview: string, truncated: boolean): TaskSearchResult[] {
  const lines = preview.split(/\r?\n/u);
  const results: TaskSearchResult[] = [];
  const seen = new Set<string>();
  for (let index = 0; index < lines.length; index++) {
    if (!lines[index]?.startsWith('Title: ')) continue;
    const title = lines[index]!.slice(7).trim();
    const description = /^Description:(?:\s(.*))?$/u.exec(lines[index + 1] ?? '');
    if (!description) continue;
    const urlLine = index + 2;
    if (!title || !lines[urlLine]?.startsWith('URL: ') || (truncated && urlLine === lines.length - 1)) continue;
    const rawURL = lines[urlLine]!.slice(5).trim();
    const url = safeTaskSearchURL(rawURL);
    const key = url ?? rawURL;
    if (!rawURL || seen.has(key)) continue;
    seen.add(key);
    results.push({ title, description: description[1]?.trim() || null, url, host: url ? new URL(url).hostname : null });
    index = urlLine;
  }
  return results;
}
