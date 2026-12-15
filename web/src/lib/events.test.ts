import { afterEach, describe, expect, it, vi } from 'vitest'

import { connectEvents } from './events'

class ProbeEventSource {
  static instances: ProbeEventSource[] = []
  readyState = 0
  closed = false
  private listeners = new Map<string, ((event: MessageEvent) => void)[]>()

  constructor() {
    ProbeEventSource.instances.push(this)
  }

  addEventListener(type: string, listener: (event: MessageEvent) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener])
  }

  close() {
    this.closed = true
    this.readyState = 2
  }

  emit(type: string) {
    for (const listener of this.listeners.get(type) ?? []) listener(new MessageEvent(type))
  }
}

afterEach(() => {
  ProbeEventSource.instances = []
  vi.unstubAllGlobals()
})

describe('the event stream client', () => {
  it('reports a refused reconnect only when EventSource is CLOSED', () => {
    vi.stubGlobal('EventSource', ProbeEventSource)
    const onError = vi.fn()
    const onClosed = vi.fn()
    const close = connectEvents({ onError, onClosed })
    const source = ProbeEventSource.instances[0]

    // A dropped stream: CONNECTING, and the browser will retry by itself.
    source.readyState = 0
    source.emit('error')
    expect(onError).toHaveBeenCalledTimes(1)
    expect(onClosed).not.toHaveBeenCalled()

    // The reconnect is refused (401/403): CLOSED, and no more retries.
    source.readyState = 2
    source.emit('error')
    expect(onError).toHaveBeenCalledTimes(2)
    expect(onClosed).toHaveBeenCalledTimes(1)

    close()
    expect(source.closed).toBe(true)
  })
})
