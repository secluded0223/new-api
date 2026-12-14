export function isCreativeWorkspaceURL(value: string): boolean {
  if (!/^https?:\/\//i.test(value) || /[\\\r\n\t]/.test(value)) return false
  try {
    const url = new URL(value)
    return (
      (url.protocol === 'http:' || url.protocol === 'https:') &&
      !!url.hostname &&
      !url.username &&
      !url.password
    )
  } catch {
    return false
  }
}

export function getCreativeWorkspaceURL(value: unknown): string {
  if (typeof value === 'string' && isCreativeWorkspaceURL(value.trim())) {
    return value.trim()
  }
  // An unset or invalid target yields an empty string so navigation can omit
  // the entry entirely. Falling back to the developer default would send every
  // visitor of a public deployment to their own machine's 127.0.0.1.
  return ''
}
