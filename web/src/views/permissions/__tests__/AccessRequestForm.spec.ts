import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import AccessRequestForm from '../AccessRequestForm.vue'
import { accessCatalog, submitAccessRequest } from '@/api/access'
import type { RequestCapabilities } from '@/api/access'

vi.mock('@/api/access', async (original) => ({
  ...(await original<typeof import('@/api/access')>()),
  accessCatalog: vi.fn(),
  submitAccessRequest: vi.fn(),
  actOnRequest: vi.fn(),
}))
const policy: RequestCapabilities = {
  canApply: true,
  canConfigureCatalog: false,
  defaultDurationDays: 7,
  maxDurationDays: 30,
  requestCapabilities: ['diagnose', 'operate', 'exec'],
}
beforeEach(() => {
  vi.mocked(accessCatalog).mockResolvedValue([])
})

describe('申请表单', () => {
  it('没有目录时可填写业务信息，预览不会提交', async () => {
    const wrapper = mount(AccessRequestForm, { props: { policy, namespaces: ['orders'] } })
    await flushPromises()
    expect(wrapper.text()).toContain('暂无匹配条目')
    expect(wrapper.find('datalist').text()).toBe('')
    expect(wrapper.find('datalist option').attributes('value')).toBe('orders')
    await wrapper.get('input#request-application').setValue('payments')
    await wrapper.get('textarea#request-reason').setValue('排查应用异常')
    await wrapper.get('form').trigger('submit')
    expect(wrapper.text()).toContain('确认申请')
    expect(wrapper.text()).toContain('Secret')
    expect(submitAccessRequest).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('exec 联动运维，取消运维同步取消 exec', async () => {
    const wrapper = mount(AccessRequestForm, { props: { policy } })
    await flushPromises()
    const labels = () => wrapper.findAll('label.el-checkbox')
    const exec = labels().find((n) => n.text() === '容器内诊断')!
    await exec.get('input').setValue(true)
    const operate = labels().find((n) => n.text() === '创建与运维')!
    expect((operate.get('input').element as HTMLInputElement).checked).toBe(true)
    await operate.get('input').setValue(false)
    expect((exec.get('input').element as HTMLInputElement).checked).toBe(false)
    wrapper.unmount()
  })

  it('长期申请不填写限时天数并按 longTerm 提交', async () => {
    vi.mocked(submitAccessRequest).mockResolvedValue({} as never)
    const wrapper = mount(AccessRequestForm, { props: { policy } })
    await flushPromises()
    await wrapper.get('input#request-application').setValue('payments')
    await wrapper.get('textarea#request-reason').setValue('长期维护')
    const longTerm = wrapper
      .findAll('label.el-radio')
      .find((node) => node.text() === '长期使用')!
    await longTerm.get('input').setValue(true)
    expect(wrapper.find('input#request-days').exists()).toBe(false)
    await wrapper.get('form').trigger('submit')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const body = vi.mocked(submitAccessRequest).mock.calls[0][0]
    expect(body.longTerm).toBe(true)
    expect(body.durationDays).toBe(0)
    wrapper.unmount()
  })

  it('非安全上下文缺少 randomUUID 时仍可提交，按钮不会一直加载', async () => {
    vi.mocked(submitAccessRequest).mockResolvedValue({} as never)
    const original = crypto.randomUUID
    Object.defineProperty(crypto, 'randomUUID', { value: undefined, configurable: true })
    try {
      const wrapper = mount(AccessRequestForm, { props: { policy } })
      await flushPromises()
      await wrapper.get('input#request-application').setValue('payments')
      await wrapper.get('textarea#request-reason').setValue('诊断')
      await wrapper.get('form').trigger('submit')
      await wrapper.get('form').trigger('submit')
      await flushPromises()
      expect(submitAccessRequest).toHaveBeenCalledTimes(1)
      expect(vi.mocked(submitAccessRequest).mock.calls[0][1]).toMatch(
        /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
      )
      expect(wrapper.emitted('pending')?.at(-1)).toEqual([false])
      expect(wrapper.text()).not.toContain('重试原申请')
      wrapper.unmount()
    } finally {
      Object.defineProperty(crypto, 'randomUUID', { value: original, configurable: true })
    }
  })

  it('提交结果未知时重试相同键和内容', async () => {
    vi.mocked(submitAccessRequest).mockRejectedValue(new Error('网络中断'))
    const wrapper = mount(AccessRequestForm, { props: { policy } })
    await flushPromises()
    await wrapper.get('input#request-application').setValue('payments')
    await wrapper.get('textarea#request-reason').setValue('诊断')
    await wrapper.get('form').trigger('submit')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('重试原申请')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const calls = vi.mocked(submitAccessRequest).mock.calls
    expect(calls).toHaveLength(2)
    expect(calls[0]).toEqual(calls[1])
    expect(wrapper.emitted('pending')?.at(-1)).toEqual([true])
    wrapper.unmount()
  })
})
