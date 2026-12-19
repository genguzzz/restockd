// Login state. Visitors without the admin password can still open the public pages (restock statistics
// and availability), which use the sanitized /api/public/* endpoints.
import { ref } from 'vue'

/** null until the first probe; then whether the admin session cookie is valid */
export const authed = ref<boolean | null>(null)

let probing: Promise<boolean> | null = null

/** Checks the session once (raw fetch: a 401 here must not trigger the global redirect to login). */
export function probeAuth(): Promise<boolean> {
  if (authed.value !== null) return Promise.resolve(authed.value)
  probing ??= fetch('/api/me', { credentials: 'include', headers: { Accept: 'application/json' } })
    .then((response) => response.ok)
    .catch(() => false)
    .then((ok) => {
      authed.value = ok
      probing = null
      return ok
    })
  return probing
}

export function setAuthed(value: boolean): void {
  authed.value = value
}
