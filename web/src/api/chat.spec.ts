import { afterEach, describe, expect, it, vi } from 'vitest'
import { fetchChatStream } from './chat'

const encoder = new TextEncoder()

function stream(chunks: Uint8Array[]) {
  return new Response(new ReadableStream({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(chunk)
      controller.close()
    },
  }))
}

describe('chat SSE transport', () => {
  afterEach(() => vi.unstubAllGlobals())

  it.each(['\n', '\r\n', '\r'])('dispatches once at every byte split with %j', async (eol) => {
    const bytes = encoder.encode(['id: 1', 'data: {"text":"诊断"}', '', ''].join(eol))
    for (let split = 1; split < bytes.length; split++) {
      vi.stubGlobal('fetch', vi.fn(async () => stream([bytes.slice(0, split), bytes.slice(split)])))
      const onFrame = vi.fn()
      await fetchChatStream('session', { signal: new AbortController().signal, onFrame })
      expect(onFrame.mock.calls).toEqual([[{ kind: 'unknown', payload: { text: '诊断' } }]])
    }
  })

  it('preserves activity and resume cursor and discards an incomplete frame', async () => {
    const sent = vi.fn(async () => stream([
      encoder.encode(': keep-alive\n\n'),
      encoder.encode('id: 8\ndata: {\ndata: "event_type":"turn.status","seq":8}\n\n'),
      encoder.encode('id: 9\ndata: {"seq":9}\n'),
    ]))
    vi.stubGlobal('fetch', sent)
    const onFrame = vi.fn()
    const onActivity = vi.fn()
    const { signal } = new AbortController()
    await fetchChatStream('session', { signal, after: 7, onFrame, onActivity })
    expect(sent).toHaveBeenCalledExactlyOnceWith('/api/v1/sessions/session/stream?protocol=2&after=7', {
      signal, headers: { Accept: 'text/event-stream' },
    })
    expect(onActivity).toHaveBeenCalledTimes(3)
    expect(onFrame.mock.calls).toEqual([[{ kind: 'event', event: { event_type: 'turn.status', seq: 8 } }]])
  })
})
