import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, expect, it, vi } from 'vitest'
import AccessRequestDraftCard from '@/components/chat/AccessRequestDraftCard.vue'
import AccessRequestForm from '../AccessRequestForm.vue'
import { accessCatalog, requestCapabilities, submitAccessRequest } from '@/api/access'

vi.mock('@/api/access', async (original) => ({ ...await original<typeof import('@/api/access')>(), accessCatalog: vi.fn(), requestCapabilities: vi.fn(), submitAccessRequest: vi.fn() }))
beforeEach(() => { sessionStorage.clear(); vi.mocked(accessCatalog).mockResolvedValue([]); vi.mocked(requestCapabilities).mockResolvedValue({ canApply: true, canConfigureCatalog: false, defaultDurationDays: 7, maxDurationDays: 30, requestCapabilities: ['diagnose', 'operate', 'exec'] }) })

it('草稿卡不自动打开或提交，仅预填允许的目标字段', async () => {
  const wrapper = mount(AccessRequestDraftCard, { attachTo: document.body, props: { toolKey: 'local-draft', result: { kind: 'access_request_draft', draft: { application: 'payments', reason: 'copied logs', capabilities: ['exec'], clusterId: 'private-target', durationDays: 30 } } } })
  await flushPromises()
  expect(requestCapabilities).not.toHaveBeenCalled()
  expect(submitAccessRequest).not.toHaveBeenCalled()
  const button = wrapper.findAll('button').find(b => b.text() === '编辑并确认申请')!
  await button.trigger('click'); await flushPromises()
  const form = wrapper.findComponent(AccessRequestForm)
  expect((form.get('input#request-application').element as HTMLInputElement).value).toBe('payments')
  expect((form.get('textarea#request-reason').element as HTMLTextAreaElement).value).toBe('')
  const exec = form.findAll('label.el-checkbox').find(n => n.text() === '容器内诊断')!
  expect((exec.get('input').element as HTMLInputElement).checked).toBe(false)
  expect(submitAccessRequest).not.toHaveBeenCalled()
  expect(sessionStorage.getItem('aegisops_access_draft:local-draft')).toBeTruthy()
  expect(JSON.stringify({ ...sessionStorage })).not.toContain('copied logs')
  wrapper.unmount()
})
