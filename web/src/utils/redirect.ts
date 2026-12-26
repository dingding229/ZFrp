/** 仅允许站内相对路径，拒绝 //、/\ 开头及带协议的地址。 */
export function sanitizeRedirect(raw: unknown): string {
  if (typeof raw !== 'string') return '/'
  const trimmed = raw.trim()
  if (!trimmed.startsWith('/') || trimmed.startsWith('//') || trimmed.startsWith('/\\')) {
    return '/'
  }
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed)) {
    return '/'
  }
  try {
    const parsed = new URL(trimmed, 'https://zfrp.invalid')
    if (parsed.origin !== 'https://zfrp.invalid') return '/'
    const normalized = `${parsed.pathname}${parsed.search}${parsed.hash}`
    if (!normalized.startsWith('/') || normalized.startsWith('//') || normalized.startsWith('/\\')) {
      return '/'
    }
    return normalized
  } catch {
    return '/'
  }
}
