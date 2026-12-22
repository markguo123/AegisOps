import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, expect, it, vi } from 'vitest'
import AccessReviewView from '../AccessReviewView.vue'
import {
  decideRequest,
  requestCapabilities,
  reviewQueue,
  reviewRequest,
  type AdminAccessRequest,
} from '@/api/access'

vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ role: 'admin' }) }))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock('@/api/clusters', () => ({ listClusters: vi.fn().mockResolvedValue([]) }))
vi.mock('@/api/access', async (original) => ({
  ...(await original<typeof import('@/api/access')>()),
  requestCapabilities: vi.fn(),
  reviewQueue: vi.fn(),
  reviewRequest: vi.fn(),
  reviewHistory: vi.fn(),
  decideRequest: vi.fn(),
}))

function pendingRow(): AdminAccessRequest {
  return {
    applicantId: 'u-applicant',
    clusterId: 'cluster-1',
    coveredActions: [],
    missingActions: ['read', 'logs'],
    maxDurationDays: 30,
    canApproveLongTerm: true,
    grantState: 'none',
    request: {
      id: 'req-1',
      applicant: {
        userId: 'u-applicant',
        username: 'alice',
        displayName: '爱丽丝',
        source: 'local',
        at: '2026-12-22T00:00:00Z',
      },
      input: {
        entryId: '',
        catalogVersion: 0,
        clusterName: '研究院验收云',
        namespace: 'test-complex',
        application: '',
        environment: '',
        team: '',
        capabilities: ['diagnose'],
        durationDays: 0,
        longTerm: true,
        reason: 'test',
      },
      target: { name: '研究院验收云', namespace: 'test-complex' },
      actions: ['read', 'logs'],
      status: 'pending_review',
      version: 1,
      createdAt: '2026-12-22T00:00:00Z',
      updatedAt: '2026-12-22T00:00:00Z',
      timeline: [],
    },
  }
}

beforeEach(() => {
  vi.mocked(requestCapabilities).mockResolvedValue({
    canApply: false,
    canConfigureCatalog: true,
    defaultDurationDays: 7,
    maxDurationDays: 30,
    requestCapabilities: ['diagnose', 'operate', 'exec'],
  })
  vi.mocked(reviewQueue).mockResolvedValue([pendingRow()])
  vi.mocked(reviewRequest).mockResolvedValue(pendingRow())
  vi.mocked(decideRequest).mockResolvedValue({ ...pendingRow(), grantState: 'active' })
})

it('随机数接口不可用时仍可提交处理决定', async () => {
  const original = crypto.randomUUID
  Object.defineProperty(crypto, 'randomUUID', { value: undefined, configurable: true })
  try {
    const wrapper = mount(AccessReviewView, { global: { stubs: { teleport: true } } })
    await flushPromises()
    await wrapper.get('article button').trigger('click')
    await flushPromises()
    await wrapper.get('textarea#decision-note').setValue('同意')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(decideRequest).toHaveBeenCalledTimes(1)
    expect(vi.mocked(decideRequest).mock.calls[0][1]).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    )
    expect(wrapper.text()).not.toContain('处理结果尚未确认')
    wrapper.unmount()
  } finally {
    Object.defineProperty(crypto, 'randomUUID', { value: original, configurable: true })
  }
})
