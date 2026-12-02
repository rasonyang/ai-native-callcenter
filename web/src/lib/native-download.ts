import { ApiError, type ApiErrorBody } from '@/lib/api'

/**
 * Hands a GET url to the browser's own download, so a large answer (the
 * recordings archive) streams to disk and never sits in the page's memory,
 * which `requestFile` and `response.blob()` would make it.
 *
 * The page cannot see a navigation's status, and a refusal would otherwise
 * replace the app with a JSON page. So the url loads in a hidden same-origin
 * iframe (the session cookie rides along): a download answer ("Content-
 * Disposition: attachment") never becomes the iframe's document, whereas any
 * refusal (400, 401, 403, 500) is a JSON or HTML document that does. When the
 * iframe loads a document with content, that is the refusal: it is read back
 * and handed to `onRefusal` as the ApiError the rest of the app uses.
 *
 * Not seen: a failure after the first byte (the browser shows an incomplete
 * download itself) and the download's progress. A refusal that is not an
 * error envelope (a proxy's HTML page) arrives as a generic INTERNAL error;
 * a document carries its body, not its status, so the status is inferred
 * from the envelope's code.
 *
 * Why not a pre-flight GET: a 200 pre-flight would start the archive, and the
 * server audits every started export once.
 */
let frame: HTMLIFrameElement | null = null

export function startNativeDownload(url: string, onRefusal: (error: ApiError) => void): void {
  // One at a time: the next export replaces the earlier frame.
  frame?.remove()
  const iframe = document.createElement('iframe')
  iframe.hidden = true
  iframe.setAttribute('aria-hidden', 'true')
  iframe.tabIndex = -1
  iframe.addEventListener('load', () => {
    if (frame !== iframe) return
    const text = readBody(iframe)
    // about:blank, before the url has loaded, has an empty body: not a refusal.
    if (text) onRefusal(refusalIn(text))
  })
  iframe.src = url
  frame = iframe
  document.body.appendChild(iframe)
}

function readBody(iframe: HTMLIFrameElement): string {
  try {
    return iframe.contentDocument?.body?.textContent?.trim() ?? ''
  } catch {
    // Not same-origin (a redirect to a sign-in host): nothing readable, but a
    // document did replace the download, so it is a failure all the same.
    return 'unreadable'
  }
}

function refusalIn(text: string): ApiError {
  try {
    const body = (JSON.parse(text) as { error?: ApiErrorBody } | null)?.error
    if (body) return new ApiError(statusOf(body.code), body)
  } catch {
    // Not JSON: a proxy's page.
  }
  return new ApiError(500, { code: 'INTERNAL', message: 'The download was refused.' })
}

function statusOf(code: ApiErrorBody['code']): number {
  switch (code) {
    case 'INVALID_CREDENTIALS':
    case 'SESSION_EXPIRED':
      return 401
    case 'FORBIDDEN':
    case 'INSUFFICIENT_SCOPE':
      return 403
    case 'VALIDATION_FAILED':
      return 400
    default:
      return 500
  }
}
