import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { TOKEN_KEY, USER_KEY } from '@/api/request'
import ChatView from '@/views/chat/ChatView.vue'

/**
 * 通用首发：未发送草稿不创建会话；首次发送把同一个 draftId 同时用于
 * create 与 send-message，双击不产生第二个会话或第二轮。
 */

interface Call {
  url: string
  method: string
  body: unknown
  headers?: HeadersInit
}

let calls: Call[] = []
let createFailures = 0

function installFetch(): void {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
      const url = String(input)
      const method = init.method ?? 'GET'
      const body = init.body ? JSON.parse(String(init.body)) : null
      calls.push({ url, method, body, headers: init.headers })
      if (url === '/api/v1/sessions' && method === 'GET') {
        return new Response('[]', { status: 200 })
      }
      if (url === '/api/v1/auth/access') {
        return new Response(JSON.stringify({ data: [] }), { status: 200 })
      }
      if (url === '/api/v1/sessions/models') {
        return new Response('[]', { status: 200 })
      }
      if (url === '/api/v1/sessions' && method === 'POST') {
        if (createFailures > 0) {
          createFailures -= 1
          throw new Error('network lost after request')
        }
        return new Response(
          JSON.stringify({ id: 'g1', mode: 'general', name: '新会话', state: 'active', messages: [] }),
          { status: 200 },
        )
      }
      if (url.endsWith('/send-message')) {
        return new Response(
          JSON.stringify({ sessionId: 'g1', turnId: 't1', protocolVersion: 2 }),
          { status: 202 },
        )
      }
      return new Response('{}', { status: 200 })
    }),
  )
}

function header(call: Call, name: string): string | null {
  return new Headers(call.headers).get(name)
}

async function mountDraft() {
  const wrapper = mount(ChatView, { attachTo: document.body })
  await vi.waitFor(() => expect(wrapper.find('textarea').attributes('disabled')).toBeUndefined())
  return wrapper
}

async function send(wrapper: Awaited<ReturnType<typeof mountDraft>>, text: string) {
  await wrapper.find('textarea').setValue(text)
  const button = wrapper.findAll('button').find((item) => item.text() === '发送')
  expect(button).toBeTruthy()
  await button!.trigger('click')
}

enableAutoUnmount(afterEach)

describe('通用对话首发草稿', () => {
  beforeEach(() => {
    calls = []
    createFailures = 0
    localStorage.clear()
    sessionStorage.clear()
    localStorage.setItem(TOKEN_KEY, 'tok-1')
    localStorage.setItem(USER_KEY, JSON.stringify({ userId: 'u1', username: 'user', role: 'user' }))
    setActivePinia(createPinia())
  })

  it('零授权直接输入，创建与首条发送共用同一个 Idempotency-Key', async () => {
    installFetch()
    const wrapper = await mountDraft()
    expect(wrapper.text()).toContain('通用对话')
    expect(wrapper.text()).toContain('未连接集群')

    await send(wrapper, '写一个 Deployment 和 Service')
    await vi.waitFor(() => expect(calls.some((c) => c.url.endsWith('/send-message'))).toBe(true))

    const creates = calls.filter((c) => c.url === '/api/v1/sessions' && c.method === 'POST')
    const sends = calls.filter((c) => c.url.endsWith('/send-message'))
    expect(creates).toHaveLength(1)
    expect(creates[0].body).toEqual({ mode: 'general' })
    expect(sends).toHaveLength(1)
    const key = header(creates[0], 'Idempotency-Key')
    expect(key).toBeTruthy()
    expect(header(sends[0], 'Idempotency-Key')).toBe(key)
    // 空草稿不进入历史：服务端列表仍为空，本地草稿摘要是唯一的当前会话。
    expect(wrapper.findAll('.session-item')).toHaveLength(0)
  })

  it('双击只创建一次会话并只发送一条首轮', async () => {
    installFetch()
    const wrapper = await mountDraft()
    await wrapper.find('textarea').setValue('检查配置')
    const button = wrapper.findAll('button').find((item) => item.text() === '发送')!
    await Promise.all([button.trigger('click'), button.trigger('click')])
    await vi.waitFor(() => expect(calls.some((c) => c.url.endsWith('/send-message'))).toBe(true))

    expect(calls.filter((c) => c.url === '/api/v1/sessions' && c.method === 'POST')).toHaveLength(1)
    expect(calls.filter((c) => c.url.endsWith('/send-message'))).toHaveLength(1)
  })

  it('创建响应丢失后重试仍复用原 draftId，不生成第二把键', async () => {
    createFailures = 1
    installFetch()
    const wrapper = await mountDraft()
    await send(wrapper, '解释 Service 选择器')
    await vi.waitFor(() =>
      expect(calls.filter((c) => c.url === '/api/v1/sessions' && c.method === 'POST')).toHaveLength(1),
    )
    // 失败后输入与草稿保留，可直接重试。
    await vi.waitFor(() => expect(wrapper.find('textarea').element.value).toBe('解释 Service 选择器'))
    await send(wrapper, '解释 Service 选择器')
    await vi.waitFor(() => expect(calls.some((c) => c.url.endsWith('/send-message'))).toBe(true))

    const creates = calls.filter((c) => c.url === '/api/v1/sessions' && c.method === 'POST')
    expect(creates).toHaveLength(2)
    expect(header(creates[0], 'Idempotency-Key')).toBe(header(creates[1], 'Idempotency-Key'))
    expect(header(calls.find((c) => c.url.endsWith('/send-message'))!, 'Idempotency-Key')).toBe(
      header(creates[0], 'Idempotency-Key'),
    )
  })
})