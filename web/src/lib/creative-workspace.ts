export const DEFAULT_CREATIVE_WORKSPACE_URL = 'http://127.0.0.1:5182'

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
  return DEFAULT_CREATIVE_WORKSPACE_URL
}
