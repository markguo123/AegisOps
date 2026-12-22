import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, expect, it, vi } from 'vitest'
import AccessCatalogPanel from '@/views/cluster/AccessCatalogPanel.vue'
import { catalogConfiguration, requestCapabilities, saveCatalog } from '@/api/access'

vi.mock('@/api/access', async (original) => ({ ...await original<typeof import('@/api/access')>(), catalogConfiguration: vi.fn(), requestCapabilities: vi.fn(), saveCatalog: vi.fn() }))
beforeEach(() => { vi.mocked(requestCapabilities).mockResolvedValue({ canApply: false, canConfigureCatalog: true, defaultDurationDays: 7, maxDurationDays: 30, requestCapabilities: ['diagnose', 'operate', 'exec'] }); vi.mocked(catalogConfiguration).mockResolvedValue({ entryId: '', version: 0, enabled: false, name: '', environment: '', purpose: '', instructions: '' }); vi.mocked(saveCatalog).mockResolvedValue({ entryId: 'opaque', version: 1, enabled: true, name: '公开名称', environment: '', purpose: '', instructions: '' }) })

it('目录默认不公开，显式勾选后按已读取版本保存', async () => {
  const wrapper = mount(AccessCatalogPanel, { props: { clusterId: 'target' } }); await flushPromises()
  expect((wrapper.get('input[type="checkbox"]').element as HTMLInputElement).checked).toBe(false)
  expect(saveCatalog).not.toHaveBeenCalled()
  await wrapper.get('input#catalog-name').setValue('公开名称'); await wrapper.get('input[type="checkbox"]').setValue(true); await wrapper.get('form').trigger('submit'); await flushPromises()
  expect(saveCatalog).toHaveBeenCalledWith('target', { name: '公开名称', enabled: true, environment: '', purpose: '', instructions: '' }, 0)
  expect(wrapper.text()).toContain('目录配置已保存')
  wrapper.unmount()
})
