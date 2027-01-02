const LOCAL_ORIGIN = 'http://local.invalid';
const CONTROL_CHARACTERS = /[\u0000-\u001f\u007f]/;

export function safeNext(raw: string | null | undefined): string {
  if (
    !raw ||
    CONTROL_CHARACTERS.test(raw) ||
    raw.includes('\\') ||
    !raw.startsWith('/') ||
    raw.startsWith('//')
  ) {
    return '/';
  }

  let url: URL;
  try {
    url = new URL(raw, LOCAL_ORIGIN);
  } catch {
    return '/';
  }

  if (url.origin !== LOCAL_ORIGIN || !url.pathname.startsWith('/') || url.pathname.startsWith('//') || /%2f|%5c/i.test(url.pathname)) {
    return '/';
  }

  let decodedPath = url.pathname;
  for (let attempt = 0; attempt < 3; attempt += 1) {
    try {
      const nextDecodedPath = decodeURIComponent(decodedPath);
      if (nextDecodedPath === decodedPath) break;
      decodedPath = nextDecodedPath;
    } catch {
      return '/';
    }
  }

  if (
    CONTROL_CHARACTERS.test(decodedPath) ||
    decodedPath.includes('\\') ||
    decodedPath.startsWith('//') ||
    decodedPath === '/login' ||
    decodedPath.startsWith('/login/')
  ) {
    return '/';
  }

  return url.pathname + url.search + url.hash;
}
